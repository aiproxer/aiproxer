package config

import (
	"fmt"
	"time"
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
