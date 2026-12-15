package frontendpipe

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
)

func TestRetainedBody_OptionalHistoryCannotLoseMandatoryPermit(t *testing.T) {
	for _, scenario := range []string{"contended-upgrade", "upgrade", "insufficient-history"} {
		t.Run(scenario, func(t *testing.T) {
			limiter := decodeqos.New(1, 100)
			body := retainedBody{limiter: limiter}
			t.Cleanup(body.close)
			old, err := body.grow(t.Context(), nil, 10, 10, true)
			if err != nil {
				t.Fatal(err)
			}
			old = append(old, "original"...)
			history := newHistoryCapture(t.Context(), &body, []string{"messages", "model"})
			t.Cleanup(history.close)
			closed := false
			releaseHistory := history.releaseOuter
			var rival func()
			history.releaseOuter = func() {
				closed = true
				releaseHistory()
				if scenario == "contended-upgrade" {
					var ok bool
					rivalBytes, release, admitted, err := limiter.TryRetainUpTo(t.Context(), 1, 80)
					rival, ok = release, admitted
					if err != nil || !ok || rivalBytes == 0 {
						t.Fatalf("rival admission: bytes=%d ok=%t err=%v", rivalBytes, ok, err)
					}
				}
			}
			preferred := 60
			if scenario == "insufficient-history" {
				preferred = 100
			}
			next, err := body.grow(t.Context(), old, 20, preferred, true, history)
			if rival != nil {
				rival()
			}
			if err != nil || string(next) != "original" || cap(next) < 20 {
				t.Fatalf("optional history lost admitted request: bytes=%q cap=%d err=%v", next, cap(next), err)
			}
			if scenario == "upgrade" && cap(next) != preferred {
				t.Fatalf("released history did not enable preferred capacity: %d", cap(next))
			}
			if scenario == "insufficient-history" && closed {
				t.Fatal("sacrificed history that could not enable preferred capacity")
			}
			history.close()
			body.close()
			release, ok, err := limiter.TryRetain(t.Context(), 100)
			if err != nil || !ok {
				t.Fatalf("growth leaked charge: ok=%t err=%v", ok, err)
			}
			release()
		})
	}
}

func TestRetainedBodyGrowthChargesOverlap(t *testing.T) {
	limiter := decodeqos.New(1, 12)
	body := retainedBody{limiter: limiter}
	t.Cleanup(body.close)

	old, err := body.grow(t.Context(), nil, 5, 5, true)
	if err != nil {
		t.Fatal(err)
	}
	old = append(old, "abcde"...)
	_, err = body.grow(t.Context(), old, 8, 8, true)
	var denied retainedAdmissionError
	if !errors.As(err, &denied) || denied.decision.Status != http.StatusTooManyRequests {
		t.Fatalf("old 5 plus new 8 must not fit in 12: %v", err)
	}
	fresh, err := body.grow(t.Context(), old, 7, 8, true)
	if err != nil || cap(fresh) != 7 || string(fresh) != "abcde" {
		t.Fatalf("exact replacement at overlap limit: body=%q cap=%d err=%v", fresh, cap(fresh), err)
	}
	release, ok, err := limiter.TryAcquire(t.Context(), 5)
	if err != nil || !ok {
		t.Fatalf("old backing and count not released: ok=%t err=%v", ok, err)
	}
	release()
	body.close()
	body.close()
	release, ok, err = limiter.TryAcquire(t.Context(), 12)
	if err != nil || !ok {
		t.Fatalf("final backing not released: ok=%t err=%v", ok, err)
	}
	release()
}

func TestRetainedReadClampsGeometricGrowth(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 5<<10)
	retained := retainedBody{limiter: decodeqos.New(1, 32<<10)}
	t.Cleanup(retained.close)
	got, err := retained.read(t.Context(), bytes.NewReader(body), 7<<10, 0)
	if err != nil || !bytes.Equal(got, body) || cap(got) != 7<<10 {
		t.Fatalf("read len=%d cap=%d err=%v, want len=%d cap=%d", len(got), cap(got), err, len(body), 7<<10)
	}
}

func TestCanonicalCaptureKnownBlockPreGrowsStagingBuffer(t *testing.T) {
	// #2554: with a known remaining length covering a full block, the first
	// staging buffer grows straight to the short-tail limit (soft preference)
	// instead of doubling 4 KiB at a time; a closing chunk never pre-grows.
	ledger := spill.NewLedger()
	session := spill.NewSession(ledger, nil)
	t.Cleanup(session.Close)
	chunk := make([]byte, retainedBodyChunk)

	retained := &retainedBody{limiter: decodeqos.New(1, 32<<20)}
	t.Cleanup(retained.close)
	c := &canonicalCapture{blockSize: spill.Threshold}
	if err := c.append(t.Context(), session, retained, 32<<20, spill.Threshold, chunk, true, false); err != nil {
		t.Fatal(err)
	}
	if want := int(spill.Threshold) - retainedBodyChunk; cap(c.tail) != want || len(c.tail) != retainedBodyChunk {
		t.Fatalf("cap=%d len=%d, want cap=%d len=%d", cap(c.tail), len(c.tail), want, retainedBodyChunk)
	}

	contended := &retainedBody{limiter: decodeqos.New(1, 8192)}
	t.Cleanup(contended.close)
	c = &canonicalCapture{blockSize: spill.Threshold}
	if err := c.append(t.Context(), session, contended, 32<<20, spill.Threshold, chunk, true, false); err != nil {
		t.Fatal(err)
	}
	if cap(c.tail) != 8192 {
		t.Fatalf("contended cap=%d, want soft-preference cap 8192", cap(c.tail))
	}

	closing := &retainedBody{limiter: decodeqos.New(1, 32<<20)}
	t.Cleanup(closing.close)
	c = &canonicalCapture{blockSize: spill.Threshold}
	if err := c.append(t.Context(), session, closing, 32<<20, spill.Threshold, chunk, true, true); err != nil {
		t.Fatal(err)
	}
	if cap(c.tail) != retainedBodyChunk {
		t.Fatalf("closing cap=%d, want %d (no pre-grow on last chunk)", cap(c.tail), retainedBodyChunk)
	}
}

func TestCanonicalCaptureShrinkStaging(t *testing.T) {
	for _, budget := range []int64{16, 19} {
		t.Run(fmt.Sprint(budget), func(t *testing.T) {
			limiter := decodeqos.New(1, budget)
			retained := retainedBody{limiter: limiter}
			t.Cleanup(retained.close)
			tail, err := retained.grow(t.Context(), nil, 16, 16, true)
			if err != nil {
				t.Fatal(err)
			}
			c := canonicalCapture{tail: append(tail, "abc"...), blocks: []*spill.Extent{nil}}
			c.shrinkStaging(t.Context(), &retained)
			wantCap := 16
			if budget == 19 {
				wantCap = 3
			}
			if cap(c.tail) != wantCap || string(c.tail) != "abc" {
				t.Fatalf("tail=%q cap=%d, want abc with capacity %d", c.tail, cap(c.tail), wantCap)
			}
			release, ok, err := limiter.TryRetain(t.Context(), budget-int64(wantCap)+1)
			if ok {
				release()
			}
			if ok || err != nil {
				t.Fatalf("tail capacity not charged: ok=%t err=%v", ok, err)
			}
		})
	}
}

func TestCanonicalCaptureStagingGrowthChargesOverlap(t *testing.T) {
	ctx := t.Context()
	const block = spill.Threshold
	retained := retainedBody{limiter: decodeqos.New(1, 2*block)}
	t.Cleanup(retained.close)
	tail, err := retained.grow(ctx, nil, block, block, true)
	if err != nil {
		t.Fatal(err)
	}
	c := canonicalCapture{blockSize: 2 * block, tail: tail[:block]}
	ledger := spill.NewLedger()
	session := spill.NewSession(ledger, nil)
	t.Cleanup(session.Close)
	stored, err := c.storeBlock(session, &retained, len(c.tail), nil)
	if err != nil || !stored {
		t.Fatalf("store block: stored=%t err=%v", stored, err)
	}
	if err := c.append(ctx, session, &retained, 2*block, 0, make([]byte, block), false, false); err != nil {
		t.Fatal(err)
	}
	err = c.append(ctx, session, &retained, 2*block, 0, []byte("x"), false, true)
	var denied retainedAdmissionError
	if !errors.As(err, &denied) || denied.decision.Status != http.StatusTooManyRequests {
		t.Fatalf("staging plus replacement must not fit: %v", err)
	}
}
