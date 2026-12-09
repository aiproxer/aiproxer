package jsonshape

import (
	"context"

	shared "github.com/aiproxer/aiproxer/internal/jsonshape"
)

type (
	Limits               = shared.Limits
	Result               = shared.Result
	Kind                 = shared.Kind
	MalformedReason      = shared.MalformedReason
	Error                = shared.Error
	EventType            = shared.EventType
	Span                 = shared.Span
	Event                = shared.Event
	EventHandler         = shared.EventHandler
	EventHandlerFunc     = shared.EventHandlerFunc
	TopLevelSpanTracker  = shared.TopLevelSpanTracker
	Option               = shared.Option
	StringContext        = shared.StringContext
	StringWriterResolver = shared.StringWriterResolver
	Scanner              = shared.Scanner
)

const (
	KindTooLarge               = shared.KindTooLarge
	KindMalformed              = shared.KindMalformed
	KindTooDeep                = shared.KindTooDeep
	KindTooManyTokens          = shared.KindTooManyTokens
	KindTooManyItems           = shared.KindTooManyItems
	KindStringTooLong          = shared.KindStringTooLong
	KindKeyTooLong             = shared.KindKeyTooLong
	KindNumberTooLong          = shared.KindNumberTooLong
	KindDuplicateName          = shared.KindDuplicateName
	KindInvalidUTF8            = shared.KindInvalidUTF8
	KindCanceled               = shared.KindCanceled
	MalformedEmpty             = shared.MalformedEmpty
	MalformedSyntax            = shared.MalformedSyntax
	MalformedMultipleValues    = shared.MalformedMultipleValues
	MalformedUnexpectedClosing = shared.MalformedUnexpectedClosing
	MalformedIncomplete        = shared.MalformedIncomplete
	MalformedTrailingData      = shared.MalformedTrailingData
	MalformedObjectValue       = shared.MalformedObjectValue
	EventNone                  = shared.EventNone
	EventObjectStart           = shared.EventObjectStart
	EventObjectEnd             = shared.EventObjectEnd
	EventArrayStart            = shared.EventArrayStart
	EventArrayEnd              = shared.EventArrayEnd
	EventKey                   = shared.EventKey
	EventString                = shared.EventString
	EventNumber                = shared.EventNumber
	EventTrue                  = shared.EventTrue
	EventFalse                 = shared.EventFalse
	EventNull                  = shared.EventNull
)

var (
	Classify                 = shared.Classify
	canceledError            = shared.CanceledError
	NormalizeWithDefaults    = shared.NormalizeWithDefaults
	WithEventHandler         = shared.WithEventHandler
	WithDepthLimit           = shared.WithDepthLimit
	WithKeyEvents            = shared.WithKeyEvents
	WithKeyBytes             = shared.WithKeyBytes
	WithTopLevelKeySpans     = shared.WithTopLevelKeySpans
	WithStringWriterResolver = shared.WithStringWriterResolver
	WithTrackedTopLevelSpans = shared.WithTrackedTopLevelSpans
	WithFoldedTopLevelKey    = shared.WithFoldedTopLevelKey
	NewTopLevelSpanTracker   = shared.NewTopLevelSpanTracker
	NewRawValueScanner       = shared.NewRawValueScanner
	UnescapedASCIIPrefix     = shared.UnescapedASCIIPrefix[[]byte]
)

// preflightScanChunk is the buffered HTTP scan chunk: bounded UTF-8-aligned
// feed steps keep giant string handling flat for every preflight caller.
const preflightScanChunk = 32 << 10

// NormalizeLimits applies the request-envelope defaults.
func NormalizeLimits(limits Limits) Limits {
	return shared.NormalizeWithDefaults(limits, RequestEnvelopeLimits())
}

// NewScanner constructs a scanner with request-envelope defaults.
func NewScanner(ctx context.Context, limits Limits, opts ...Option) *Scanner {
	return shared.NewScanner(ctx, NormalizeLimits(limits), opts...)
}

// NewPreflightScanner applies the buffered HTTP counting policy to a stream.
func NewPreflightScanner(ctx context.Context, limits Limits, opts ...Option) *Scanner {
	return shared.NewPreflightScanner(ctx, NormalizeLimits(limits), opts...)
}

// ScanPreflight validates a buffered HTTP body with the incremental scanner.
func ScanPreflight(ctx context.Context, data []byte, limits Limits) (Result, error) {
	_, result, err := ScanPreflightWithOptions(ctx, data, limits)
	return result, err
}

// ScanPreflightWithOptions validates a buffered body and returns its scanner for
// callers that need additional facts from the completed pass.
func ScanPreflightWithOptions(ctx context.Context, data []byte, limits Limits, opts ...Option) (*Scanner, Result, error) {
	scan := NewPreflightScanner(ctx, limits, opts...)
	result, err := scan.ScanBuffered(data, preflightScanChunk, true)
	return scan, result, err
}

// ScanPreflightTracked validates a buffered HTTP body like [ScanPreflight] and
// reports the exact span the same scan recorded for one top-level key. An empty
// key tracks no span. Callers reuse this scan instead of decoding the body a
// second time for a single root member.
func ScanPreflightTracked(ctx context.Context, data []byte, limits Limits, key string) (Result, Span, bool, error) {
	var opts []Option
	if key != "" {
		opts = append(opts, WithTrackedTopLevelSpans(key))
	}
	scan, result, err := ScanPreflightWithOptions(ctx, data, limits, opts...)
	if err != nil {
		return result, Span{}, false, err
	}
	span, ok := scan.TopLevelSpan(key)
	return result, span, ok, nil
}
