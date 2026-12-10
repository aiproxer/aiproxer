package runtimebundle

import (
	"bytes"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/spill"
)

func TestNewProcessSpillLedger_AppliesConfiguredPolicy(t *testing.T) {
	t.Parallel()
	const threshold = 4 << 10
	ledger, err := newProcessSpillLedger(config.ServerConfig{Spill: config.SpillConfig{
		ThresholdBytes: threshold,
		BudgetBytes:    2 * spill.SlabSize,
	}})
	if err != nil || ledger == nil {
		t.Fatalf("ledger=%v err=%v", ledger, err)
	}
	s := spill.NewSession(ledger, nil)
	t.Cleanup(s.Close)

	below := bytes.Repeat([]byte("b"), threshold-1)
	if src, err := s.Store(bytes.NewReader(below), int64(len(below))); src != nil || err != nil {
		t.Fatalf("below configured threshold: src=%v err=%v", src, err)
	}
	at := bytes.Repeat([]byte("a"), threshold)
	if src, err := s.Store(bytes.NewReader(at), threshold); err != nil || src == nil {
		t.Fatalf("at configured threshold: src=%v err=%v", src, err)
	}
}

func TestNewProcessSpillLedger_RejectsBudgetBelowOneSlab(t *testing.T) {
	t.Parallel()
	ledger, err := newProcessSpillLedger(config.ServerConfig{Spill: config.SpillConfig{BudgetBytes: spill.SlabSize - 1}})
	if err == nil || ledger != nil {
		t.Fatalf("sub-slab budget produced ledger=%v err=%v", ledger, err)
	}
}
