package domain

const (
	DefaultMemoryMaxSessions        = 10_000
	DefaultMemoryMaxItemsPerSession = 10_000
	DefaultMemoryMaxEvidenceBytes   = 64 << 20
)

// EffectiveMemoryRetentionLimits applies the memory-store defaults.
func EffectiveMemoryRetentionLimits(sessions, items int) (int, int) {
	if sessions <= 0 {
		sessions = DefaultMemoryMaxSessions
	}
	if items <= 0 {
		items = DefaultMemoryMaxItemsPerSession
	}
	return sessions, items
}

// EffectiveMemoryEvidenceLimit applies the memory-store aggregate evidence default.
func EffectiveMemoryEvidenceLimit(bytes int64) int64 {
	if bytes <= 0 {
		return DefaultMemoryMaxEvidenceBytes
	}
	return bytes
}
