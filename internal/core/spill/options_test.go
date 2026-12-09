package spill

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestNewLedgerWithOptions_DefaultBudget(t *testing.T) {
	t.Parallel()
	ledger, err := NewLedgerWithOptions(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !ledger.reserve(DefaultBudget) {
		t.Fatalf("default budget did not admit %d bytes", int64(DefaultBudget))
	}
	if ledger.reserve(1) {
		t.Fatal("default budget admitted more than its documented ceiling")
	}
}

func TestNewLedgerWithOptions_RejectsInvalidOptions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{name: "negative_budget", opts: Options{BudgetBytes: -1}},
		{name: "negative_threshold", opts: Options{ThresholdBytes: -1}},
		{name: "budget_below_one_slab", opts: Options{BudgetBytes: SlabSize - 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if ledger, err := NewLedgerWithOptions(tc.opts); err == nil || ledger != nil {
				t.Fatalf("invalid options produced ledger=%v err=%v", ledger, err)
			}
		})
	}
}

func TestNewLedgerWithOptions_ConfiguredBudgetFallsBackInline(t *testing.T) {
	t.Parallel()
	const threshold = 4 << 10
	ledger, err := NewLedgerWithOptions(Options{BudgetBytes: 2 * SlabSize, ThresholdBytes: threshold})
	if err != nil {
		t.Fatal(err)
	}
	s := NewSession(ledger, nil)
	t.Cleanup(s.Close)
	var logs bytes.Buffer
	s.logger = slog.New(slog.NewTextHandler(&logs, nil))
	payload := bytes.Repeat([]byte("x"), SlabSize)
	for range 2 {
		if src, err := s.Store(bytes.NewReader(payload), int64(len(payload))); err != nil || src == nil {
			t.Fatalf("budgeted store: src=%v err=%v", src, err)
		}
	}
	overBudget := bytes.NewReader(payload)
	if src, err := s.Store(overBudget, int64(len(payload))); src != nil || err != nil || overBudget.Len() != len(payload) {
		t.Fatalf("exhausted budget must leave input inline and unread: src=%v err=%v remaining=%d", src, err, overBudget.Len())
	}
	if count := strings.Count(logs.String(), "reason=spill_budget_exhausted"); count != 1 {
		t.Fatalf("wanted one budget fallback diagnostic, got %d: %s", count, &logs)
	}
	s.Close()
	if ledger.used != 0 {
		t.Fatalf("close retained %d spill bytes", ledger.used)
	}
}

func TestSession_ConfiguredThresholdControlsEligibility(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		threshold int64
	}{
		{name: "lower_than_builtin", threshold: 8 << 10},
		{name: "higher_than_builtin", threshold: 128 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger, err := NewLedgerWithOptions(Options{
				BudgetBytes:    8 * SlabSize,
				ThresholdBytes: tc.threshold,
			})
			if err != nil {
				t.Fatal(err)
			}
			s := NewSession(ledger, nil)
			t.Cleanup(s.Close)

			below := bytes.Repeat([]byte("b"), int(tc.threshold-1))
			reader := bytes.NewReader(below)
			if src, err := s.Store(reader, tc.threshold-1); src != nil || err != nil || reader.Len() != len(below) {
				t.Fatalf("below configured threshold must stay inline and unread: src=%v err=%v remaining=%d", src, err, reader.Len())
			}
			if ledger.used != 0 {
				t.Fatalf("below threshold reserved %d bytes", ledger.used)
			}

			at := bytes.Repeat([]byte("a"), int(tc.threshold))
			if src, err := s.Store(bytes.NewReader(at), tc.threshold); err != nil || src == nil {
				t.Fatalf("at configured threshold: src=%v err=%v", src, err)
			}
			above := bytes.Repeat([]byte("c"), int(tc.threshold+1))
			if src, err := s.Store(bytes.NewReader(above), tc.threshold+1); err != nil || src == nil {
				t.Fatalf("above configured threshold: src=%v err=%v", src, err)
			}
			want := slabsFor(2*tc.threshold + 1)
			if got := ledger.used / SlabSize; got != want {
				t.Fatalf("configured threshold shared %d slabs, want %d", got, want)
			}
		})
	}
}

func TestSession_ConfiguredThresholdGatesCaptureAndBorrow(t *testing.T) {
	t.Parallel()
	const threshold = 8 << 10
	ledger, err := NewLedgerWithOptions(Options{
		BudgetBytes:    2 * SlabSize,
		ThresholdBytes: threshold,
	})
	if err != nil {
		t.Fatal(err)
	}
	s := NewSession(ledger, nil)
	t.Cleanup(s.Close)

	short := bytes.Repeat([]byte("s"), int(threshold-1))
	if src, err := s.StoreCapture(bytes.NewReader(short), int64(len(short))); src != nil || err != nil {
		t.Fatalf("short capture without qualifying capture: src=%v err=%v", src, err)
	}
	if ledger.used != 0 {
		t.Fatalf("short capture reserved %d bytes", ledger.used)
	}
	full := bytes.Repeat([]byte("f"), int(threshold))
	if src, err := s.StoreCapture(bytes.NewReader(full), int64(len(full))); err != nil || src == nil {
		t.Fatalf("capture at configured threshold: src=%v err=%v", src, err)
	}
	tail := []byte("tail")
	if src, err := s.StoreCapture(bytes.NewReader(tail), int64(len(tail))); err != nil || src == nil {
		t.Fatalf("continuation after qualifying capture: src=%v err=%v", src, err)
	}
	if src, err := s.BorrowCaptureRange(t.Context(), 0, threshold-1, nil); err != nil || src != nil {
		t.Fatalf("borrow below configured threshold: src=%v err=%v", src, err)
	}
	if src, err := s.BorrowCaptureRange(t.Context(), 0, threshold, nil); err != nil || src == nil {
		t.Fatalf("borrow at configured threshold: src=%v err=%v", src, err)
	}
}
