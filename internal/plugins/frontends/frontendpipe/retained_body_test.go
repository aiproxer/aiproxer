package frontendpipe

import (
	"bytes"
	"errors"
	"net/http"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
)

func TestRetainedBodyGrowthChargesOverlap(t *testing.T) {
	limiter := decodeqos.New(1, 12)
	body := retainedBody{limiter: limiter}
	t.Cleanup(body.close)

	old, err := body.grow(t.Context(), nil, 5, 5)
	if err != nil {
		t.Fatal(err)
	}
	old = append(old, "abcde"...)
	_, err = body.grow(t.Context(), old, 8, 8)
	var denied retainedAdmissionError
	if !errors.As(err, &denied) || denied.decision.Status != http.StatusTooManyRequests {
		t.Fatalf("old 5 plus new 8 must not fit in 12: %v", err)
	}
	fresh, err := body.grow(t.Context(), old, 7, 8)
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
