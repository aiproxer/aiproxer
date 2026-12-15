package config

// applyDefaultServerLimits normalizes zero decode-admission fields to documented finite defaults.
// MaxConcurrentDecodes is left as-is: its zero value selects the core-proportional
// default in EffectiveMaxConcurrentDecodes, and stamping a constant here would
// shadow that formula on every validated config. MaxDecodeWaiters/MaxDecodeWait
// are likewise resolved by their Effective accessors (nil/empty select defaults,
// explicit zero waiters selects strict fail-fast admission).
// MaxPendingWireEvents is left as-is (0 = unlimited).
func applyDefaultServerLimits(cfg *Config) {
	if cfg == nil {
		return
	}
	if cfg.Server.MaxInflightDecodeBytes == 0 {
		cfg.Server.MaxInflightDecodeBytes = DefaultMaxInflightDecodeBytes
	}
}
