package config

import (
	"fmt"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/spill"
)

// PrefixReuseConfig is startup-fixed bounded retention. Either zero heap
// limit disables it. RetainedBudgetBytes is the cache-owned in-process
// sub-ceiling charged against the same process pool; zero keeps
// memory-only (heap) retention and never enables the store by itself.
type PrefixReuseConfig struct {
	MemoryBudgetBytes   int64  `yaml:"memory_budget_bytes"`
	RetainedBudgetBytes int64  `yaml:"retained_budget_bytes"`
	MaxEntries          int    `yaml:"max_entries"`
	IdleTTL             string `yaml:"idle_ttl"`
}

func (p PrefixReuseConfig) Enabled() bool { return p.MemoryBudgetBytes > 0 && p.MaxEntries > 0 }

const (
	defaultPrefixReuseMemoryBudgetBytes   = 512 << 20
	defaultPrefixReuseRetainedBudgetBytes = 128 << 20
)

// defaultRetainedBudgetBytes derives the retained sub-ceiling when a config
// omits retained_budget_bytes: a quarter of the process pool, capped at
// 128 MiB (the measured value at the default 512 MiB pool). A pool too small
// to admit one slab-backed group keeps heap retention instead of refusing
// every staging.
func defaultRetainedBudgetBytes(memoryBudgetBytes int64) int64 {
	if memoryBudgetBytes <= 0 {
		return 0
	}
	retained := min(memoryBudgetBytes/4, defaultPrefixReuseRetainedBudgetBytes)
	if minCharge, ok := spill.RetainedGroupCharge(1); ok && retained < minCharge {
		return 0
	}
	return retained
}

func (p PrefixReuseConfig) Validate() error {
	if p.MemoryBudgetBytes < 0 || p.RetainedBudgetBytes < 0 || p.MaxEntries < 0 {
		return fmt.Errorf("server.prefix_reuse: memory_budget_bytes, retained_budget_bytes and max_entries must be >= 0")
	}
	ttl, err := p.TTL()
	if err != nil {
		return err
	}
	if p.Enabled() && ttl < time.Second {
		return fmt.Errorf("server.prefix_reuse.idle_ttl: must be >= 1s when enabled")
	}
	return nil
}

func (p PrefixReuseConfig) TTL() (time.Duration, error) {
	if p.IdleTTL == "" {
		return 0, nil
	}
	ttl, err := time.ParseDuration(p.IdleTTL)
	if err != nil || ttl < 0 {
		return 0, fmt.Errorf("server.prefix_reuse.idle_ttl: invalid duration")
	}
	return ttl, nil
}
