package prefixreuse

import "context"

// DerivedItemsSource supplies the derived values collected during the
// current turn at actual consumer invocation points. The runtime binds its
// per-request collector registry under this interface at Bind time; the
// frontend reads it at publish time to attach the values to the one decoded
// candidate. Implementations must return values actually computed this
// turn, never speculatively seeded entries. DerivedItemSets returns one
// slice per collector registration; within a slice, position is the
// consumer's own index (atom trajectory position, metering leaf ordinal,
// normalized compaction item, or walked watermark item) and every item
// carries that consumer's format.
type DerivedItemsSource interface {
	DerivedItemSets() [][]DerivedItem
}

// DerivedCollectorRegistry is the registration half of a
// DerivedItemsSource: consumers that create their own memo instances (for
// example the continuity watermark memo) register a harvest closure so the
// turn's staged values cover every actual invocation.
type DerivedCollectorRegistry interface {
	RegisterDerivedCollector(func() []DerivedItem)
}

type derivedSourceKey struct{}

// WithDerivedItemsSource returns a child context carrying src for code that
// stages or publishes the turn's candidate. A nil src leaves ctx unchanged.
func WithDerivedItemsSource(ctx context.Context, src DerivedItemsSource) context.Context {
	if ctx == nil || src == nil {
		return ctx
	}
	return context.WithValue(ctx, derivedSourceKey{}, src)
}

// DerivedItemsFromContext returns the source bound to ctx, if any.
func DerivedItemsFromContext(ctx context.Context) (DerivedItemsSource, bool) {
	if ctx == nil {
		return nil, false
	}
	src, ok := ctx.Value(derivedSourceKey{}).(DerivedItemsSource)
	return src, ok && src != nil
}

// RegisterDerivedCollector registers fn with the collector registry bound
// to ctx and reports whether a registry was present. Registration alone
// computes nothing; fn harvests values a consumer already derived.
func RegisterDerivedCollector(ctx context.Context, fn func() []DerivedItem) bool {
	src, ok := DerivedItemsFromContext(ctx)
	if !ok || fn == nil {
		return false
	}
	registry, ok := src.(DerivedCollectorRegistry)
	if !ok {
		return false
	}
	registry.RegisterDerivedCollector(fn)
	return true
}
