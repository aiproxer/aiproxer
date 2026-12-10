package runtimebundle

import (
	"context"
	"fmt"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

func configurePrefixReuseProcess(ps *ProcessServices, p config.PrefixReuseConfig) error {
	if err := p.Validate(); err != nil {
		return err
	}
	ps.prefixReusePolicy = p
	if !p.Enabled() {
		return nil
	}
	budget, err := prefixreuse.NewBudgetWithRetained(p.MemoryBudgetBytes, p.RetainedBudgetBytes, p.MaxEntries)
	if err != nil {
		return err
	}
	ps.prefixReuseBudget = budget
	if p.RetainedBudgetBytes > 0 {
		ledgerLimit := max(p.RetainedBudgetBytes, spill.SlabSize)
		ledger, err := spill.NewLedgerWithOptions(spill.Options{BudgetBytes: ledgerLimit})
		if err != nil {
			return fmt.Errorf("runtimebundle: server.prefix_reuse.retained_budget_bytes: %w", err)
		}
		ps.prefixRetainedLedger = ledger
	}
	if ps.Metrics != nil {
		ps.Metrics.RegisterPrefixReuse(budget)
	}
	return nil
}

func compilePrefixReuse(ps *ProcessServices, e *runtime.Executor, ledger *ResourceLedger) (httpcontract.PrefixReuse, error) {
	p := ps.prefixReusePolicy
	if !p.Enabled() {
		return httpcontract.PrefixReuse{}, nil
	}
	if e == nil || ledger == nil || ps.prefixReuseBudget == nil {
		return httpcontract.PrefixReuse{}, fmt.Errorf("runtimebundle: missing prefix reuse owner")
	}
	ttl, err := p.TTL()
	if err != nil {
		return httpcontract.PrefixReuse{}, err
	}
	// This stamp names the compiled executor incarnation, including rejected candidates.
	// Every callback also requires the actual live dispatch binding to that executor.
	generation := ps.prefixReuseGeneration.Add(1)
	if generation == 0 {
		return httpcontract.PrefixReuse{}, fmt.Errorf("runtimebundle: prefix reuse generation overflow")
	}
	active := func(ctx context.Context) bool {
		binding, ok := runtimehost.BindingFromContext(ctx)
		return ok && binding.IsActiveExecutor(e)
	}
	cfg := prefixreuse.Config{Generation: generation, Bytes: p.MemoryBudgetBytes, Entries: p.MaxEntries, IdleTTL: ttl, Now: e.WallClock(), Logger: ps.Logger, RetainedLedger: ps.prefixRetainedLedger}
	if ps.Metrics != nil && ps.Metrics.PrefixReuseProbe != nil {
		cfg.ObserveProbe = func(d time.Duration) { ps.Metrics.PrefixReuseProbe.Observe(d.Seconds()) }
	}
	store, bind, err := e.NewPrefixReuseStore(ps.prefixReuseBudget, cfg, active)
	if prefixreuse.BudgetRefused(err) {
		ps.Logger.Warn("prefix reuse unavailable for generation", "reason", "store_metadata_budget")
		return httpcontract.PrefixReuse{}, nil
	}
	if err != nil {
		return httpcontract.PrefixReuse{}, err
	}
	if store == nil {
		ps.prefixReuseBudget.RecordDecision(prefixreuse.StoreUnsupported)
		return httpcontract.PrefixReuse{}, nil
	}
	ledger.AddClose("prefix-reuse", PhaseQuiesce, func() error { store.Close(); return nil })
	ledger.AddAction("prefix-reuse-start", PhasePublish, func(ctx context.Context) error { store.Start(ctx); return nil }, nil)
	return httpcontract.PrefixReuse{Store: store, Bind: bind, PostDecodeOnly: !e.PrefixReuseWireEligible()}, nil
}

func prefixReuseRetirement(cleanup func(string), store *prefixreuse.Store) func(string) {
	if store == nil {
		return cleanup
	}
	return func(id string) {
		store.RetireALeg(id)
		if cleanup != nil {
			cleanup(id)
		}
	}
}

func (b *GenerationBundle) PrefixReuseStats() prefixreuse.Stats {
	if b == nil || b.prefixReuse == nil {
		return prefixreuse.Stats{}
	}
	return b.prefixReuse.Stats()
}
