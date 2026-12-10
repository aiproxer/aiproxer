package blobread

import "context"

// WatermarkSlotFormat is the derived-slot format identity for continuity
// watermark midstates. Core runtime binds slots under this format without
// importing the concrete continuity feature package; the feature package
// aliases it as its own format constant. It lives in this leaf package so
// both runtime and feature plugins may import it without depending on
// internal/core.
const WatermarkSlotFormat = "compactioncontinuity/watermark/v1"

// WatermarkMemoLookup supplies staged watermark midstate bytes by exact
// frame. It is the neutral carrier seam between the request memo owner
// (core runtime) and the continuity consumer (feature plugin), neither of
// which may import the other.
type WatermarkMemoLookup interface {
	// WatermarkState returns the serialized SHA-256 state after the hashed
	// frame for the item at index, its prefix sum at that boundary, and
	// whether a usable staged midstate exists.
	WatermarkState(ctx context.Context, index int, frame []byte) (state []byte, sum [32]byte, ok bool)
}

type watermarkMemoContextKey struct{}

// WithWatermarkMemoLookup returns a child context carrying the
// request-scoped watermark lookup. A nil parent is treated as
// [context.TODO]. The lookup is acquired lazily by its owner under current
// authoritative scope; attaching it never authorizes reuse by itself.
func WithWatermarkMemoLookup(ctx context.Context, lookup WatermarkMemoLookup) context.Context {
	if ctx == nil {
		ctx = context.TODO()
	}
	return context.WithValue(ctx, watermarkMemoContextKey{}, lookup)
}

// WatermarkMemoLookupFromContext returns the lookup attached with
// [WithWatermarkMemoLookup], if any. A nil ctx is tolerated.
func WatermarkMemoLookupFromContext(ctx context.Context) (WatermarkMemoLookup, bool) {
	if ctx == nil {
		return nil, false
	}
	lookup, ok := ctx.Value(watermarkMemoContextKey{}).(WatermarkMemoLookup)
	return lookup, ok && lookup != nil
}

// CollectedWatermarkItem is one collected watermark slot in plain form:
// the exact hashed frame plus, when derivable, the serialized hash state
// and its prefix sum. It carries no prefixreuse types so feature plugins
// can hand collected values to the runtime without depending on core.
type CollectedWatermarkItem struct {
	Frame        []byte
	State        []byte
	Sum          [32]byte
	HasWatermark bool
}

// WatermarkCollectorRegistry is the registration half of the watermark
// harvest: consumers register a closure at their actual invocation point
// and the registry owner harvests it at publish time.
type WatermarkCollectorRegistry interface {
	RegisterWatermarkCollector(func() []CollectedWatermarkItem)
}

type watermarkCollectorContextKey struct{}

// WithWatermarkCollectorRegistry returns a child context carrying the
// request-scoped watermark collector registry, if any.
func WithWatermarkCollectorRegistry(ctx context.Context, registry WatermarkCollectorRegistry) context.Context {
	if ctx == nil || registry == nil {
		return ctx
	}
	return context.WithValue(ctx, watermarkCollectorContextKey{}, registry)
}

// RegisterWatermarkCollector registers fn with the collector registry
// bound to ctx and reports whether a registry was present. Registration
// itself computes nothing; fn harvests values already derived this turn.
func RegisterWatermarkCollector(ctx context.Context, fn func() []CollectedWatermarkItem) bool {
	if ctx == nil || fn == nil {
		return false
	}
	registry, ok := ctx.Value(watermarkCollectorContextKey{}).(WatermarkCollectorRegistry)
	if !ok || registry == nil {
		return false
	}
	registry.RegisterWatermarkCollector(fn)
	return true
}
