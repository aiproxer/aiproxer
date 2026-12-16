package spill

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"testing"
)

func TestRetainedGroup_WriteSealReadAndCharge(t *testing.T) {
	ledger := NewLedger()
	payload := bytes.Repeat([]byte("cache-owned-extent-"), SlabSize/7+3)
	charge, ok := RetainedGroupCharge(int64(len(payload)))
	if !ok {
		t.Fatal("retained charge refused a valid size")
	}
	slabBytes := slabsFor(int64(len(payload))) * SlabSize
	if charge <= slabBytes {
		t.Fatalf("charge=%d want slab bytes %d plus group overhead", charge, slabBytes)
	}
	g, err := NewRetainedGroup(ledger, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	if g.Len() != int64(len(payload)) || g.Bytes() != charge {
		t.Fatalf("group len=%d bytes=%d charge=%d", g.Len(), g.Bytes(), charge)
	}
	if used, _, _ := ledger.Stats(); used != slabBytes {
		t.Fatalf("ledger used=%d want slab-rounded %d", used, slabBytes)
	}
	// Writes land in two chunks, the second crossing a slab boundary.
	half := len(payload) / 2
	if _, err := g.WriteAt(payload[:half], 0); err != nil {
		t.Fatal(err)
	}
	if _, err := g.WriteAt(payload[half:], int64(half)); err != nil {
		t.Fatal(err)
	}
	if _, err := g.WriteAt([]byte("x"), int64(len(payload))); err == nil {
		t.Fatal("write beyond the group length succeeded")
	}
	if err := g.Seal(); err != nil {
		t.Fatal(err)
	}
	if err := g.Seal(); err != nil {
		t.Fatalf("second seal: %v", err)
	}
	if _, err := g.WriteAt(payload[:1], 0); !errors.Is(err, ErrRetainedSealed) {
		t.Fatalf("write after seal: %v", err)
	}
	buf := make([]byte, len(payload))
	if _, err := g.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, payload) {
		t.Fatal("ReadAt differed from the sealed payload")
	}
	var spanned bytes.Buffer
	spans := 0
	if err := g.WithSpan(0, int64(len(payload)), func(span []byte) error {
		spans++
		_, err := spanned.Write(span)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if spans < 2 || !bytes.Equal(spanned.Bytes(), payload) {
		t.Fatalf("spanned read: %d spans, equal=%v", spans, bytes.Equal(spanned.Bytes(), payload))
	}
	rc, err := g.OpenRange(t.Context(), 0, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("OpenRange replay: equal=%v err=%v", bytes.Equal(got, payload), err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("ledger used=%d after close", used)
	}
	if err := g.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("second close double-released slabs: used=%d", used)
	}
	if _, err := g.ReadAt(buf, 0); !errors.Is(err, ErrRetainedClosed) {
		t.Fatalf("read after close: %v", err)
	}
	if _, err := g.OpenRange(t.Context(), 0, 1); !errors.Is(err, ErrRetainedClosed) {
		t.Fatalf("open after close: %v", err)
	}
}

func TestRetainedGroup_DeclinedRunChargesNothing(t *testing.T) {
	ledger := &Ledger{limit: SlabSize}
	g, err := NewRetainedGroup(ledger, SlabSize)
	if err != nil {
		t.Fatal(err)
	}
	refused, err := NewRetainedGroup(ledger, SlabSize)
	if refused != nil || !errors.Is(err, ErrRetainedRefused) {
		t.Fatalf("exhausted ledger: group=%v err=%v", refused, err)
	}
	if used, _, _ := ledger.Stats(); used != SlabSize {
		t.Fatalf("declined run changed the charge: used=%d", used)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("first group close left used=%d", used)
	}
	if _, err := NewRetainedGroup(nil, 1); err == nil {
		t.Fatal("nil ledger admitted a group")
	}
	if _, err := NewRetainedGroup(ledger, -1); err == nil {
		t.Fatal("negative size admitted a group")
	}
	if _, ok := RetainedGroupCharge(-1); ok {
		t.Fatal("negative size produced a charge")
	}
	if _, ok := RetainedGroupCharge(math.MaxInt64); ok {
		t.Fatal("overflowing size produced a charge")
	}
}

func TestRetainedGroup_PinnedReaderDefersSlabRelease(t *testing.T) {
	ledger := NewLedger()
	payload := bytes.Repeat([]byte("pinned"), SlabSize/3)
	g, err := NewRetainedGroup(ledger, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.WriteAt(payload, 0); err != nil {
		t.Fatal(err)
	}
	if err := g.Seal(); err != nil {
		t.Fatal(err)
	}
	rc, err := g.OpenRange(t.Context(), 0, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if used, _, _ := ledger.Stats(); used == 0 {
		t.Fatal("terminal close released slabs under a pinned reader")
	}
	got, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("pinned reader after group close: equal=%v err=%v", bytes.Equal(got, payload), err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("last reader drain left used=%d", used)
	}
	if err := g.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("double close changed used=%d", used)
	}
}

func TestRetainedGroup_BorrowedSpanPinsSlabsAcrossClose(t *testing.T) {
	ledger := NewLedger()
	payload := bytes.Repeat([]byte("pinned-span"), SlabSize/5)
	g, err := NewRetainedGroup(ledger, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.WriteAt(payload, 0); err != nil {
		t.Fatal(err)
	}
	if err := g.Seal(); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	unblock := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		first := true
		done <- g.WithSpan(0, int64(len(payload)), func([]byte) error {
			if first {
				first = false
				close(entered)
				<-unblock
			}
			return nil
		})
	}()
	<-entered
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if used, _, _ := ledger.Stats(); used == 0 {
		t.Fatal("close released slabs while a borrowed span was pinned")
	}
	close(unblock)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("last pinned span left used=%d", used)
	}
}

func TestRetainedGroup_WritableSpanPinsSlabsAcrossClose(t *testing.T) {
	ledger := NewLedger()
	g, err := NewRetainedGroup(ledger, SlabSize)
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	unblock := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- g.WithWritableSpan(0, SlabSize, func(span []byte) error {
			close(entered)
			<-unblock
			span[0] = 'x'
			return nil
		})
	}()
	<-entered
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if used, _, _ := ledger.Stats(); used == 0 {
		t.Fatal("close released slabs while a writable span was pinned")
	}
	close(unblock)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("last writable span left used=%d", used)
	}
}

func TestRetainedGroup_UnsealedDiscardAndRangeValidation(t *testing.T) {
	ledger := NewLedger()
	g, err := NewRetainedGroup(ledger, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.WriteAt([]byte("partial"), 0); err != nil {
		t.Fatal(err)
	}
	// Incomplete staging abandons the group: one close unwinds its slabs.
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if used, _, _ := ledger.Stats(); used != 0 {
		t.Fatalf("discarded staging left used=%d", used)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	g2, err := NewRetainedGroup(ledger, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g2.OpenRange(ctx, 0, 1); err == nil {
		t.Fatal("cancelled open succeeded")
	}
	if _, err := g2.OpenRange(t.Context(), 90, 20); err == nil {
		t.Fatal("out-of-range open succeeded")
	}
	if err := g2.WithSpan(90, 20, func([]byte) error { return nil }); err == nil {
		t.Fatal("out-of-range span succeeded")
	}
	if err := g2.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRetainedGroup_NeverTouchesTheFilesystem(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TEMP", dir)
	t.Setenv("TMP", dir)

	ledger := NewLedger()
	payload := bytes.Repeat([]byte("in-process"), SlabSize/5)
	g, err := NewRetainedGroup(ledger, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.WriteAt(payload, 0); err != nil {
		t.Fatal(err)
	}
	if err := g.Seal(); err != nil {
		t.Fatal(err)
	}
	rc, err := g.OpenRange(t.Context(), 0, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, rc); err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("retained group created %d filesystem entries in TMPDIR", len(entries))
	}
}
