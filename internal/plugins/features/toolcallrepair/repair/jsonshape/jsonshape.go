// Package jsonshape exposes the shared JSON shape vocabulary and the two
// tool-call repair limit profiles consumed by repair's single-pass walker.
package jsonshape

import shared "github.com/aiproxer/aiproxer/internal/jsonshape"

type (
	Limits          = shared.Limits
	Result          = shared.Result
	Kind            = shared.Kind
	MalformedReason = shared.MalformedReason
	Error           = shared.Error
)

const (
	KindTooLarge      = shared.KindTooLarge
	KindMalformed     = shared.KindMalformed
	KindTooDeep       = shared.KindTooDeep
	KindTooManyTokens = shared.KindTooManyTokens
	KindTooManyItems  = shared.KindTooManyItems
	KindStringTooLong = shared.KindStringTooLong
	KindKeyTooLong    = shared.KindKeyTooLong
	KindNumberTooLong = shared.KindNumberTooLong
	KindDuplicateName = shared.KindDuplicateName
	KindInvalidUTF8   = shared.KindInvalidUTF8
	KindCanceled      = shared.KindCanceled

	MalformedEmpty             = shared.MalformedEmpty
	MalformedSyntax            = shared.MalformedSyntax
	MalformedMultipleValues    = shared.MalformedMultipleValues
	MalformedUnexpectedClosing = shared.MalformedUnexpectedClosing
	MalformedIncomplete        = shared.MalformedIncomplete
	MalformedTrailingData      = shared.MalformedTrailingData
	MalformedObjectValue       = shared.MalformedObjectValue
)

// Classify returns the guard kind for typed guard errors.
func Classify(err error) Kind {
	return shared.Classify(err)
}

// CanceledError builds a KindCanceled guard error wrapping err.
func CanceledError(err error) *Error {
	return shared.CanceledError(err)
}

const (
	defaultToolSchemaMaxBytes       int64 = 256 << 10
	defaultToolSchemaMaxDepth             = 32
	defaultToolSchemaMaxNodes             = 4096
	defaultToolSchemaMaxTokens            = min(8*defaultToolSchemaMaxNodes, int(defaultToolSchemaMaxBytes))
	defaultToolSchemaMaxArrayElems        = 4096
	defaultToolSchemaMaxObjectKeys        = 1024
	defaultToolSchemaMaxStringBytes       = 256 << 10
	defaultToolSchemaMaxKeyBytes          = 16 << 10
	defaultToolSchemaMaxNumberBytes       = 64

	defaultToolArgsMaxBytes       int64 = 64 << 10
	defaultToolArgsMaxDepth             = 64
	defaultToolArgsMaxTokens            = 16_384
	defaultToolArgsMaxArrayElems        = 4096
	defaultToolArgsMaxObjectKeys        = 1024
	defaultToolArgsMaxStringBytes       = 64 << 10
	defaultToolArgsMaxKeyBytes          = 16 << 10
	defaultToolArgsMaxNumberBytes       = 64
)

// ToolSchemaLimits matches tool-call-repair schema defaults (256 KiB / depth 32 /
// 4096 semantic nodes / 1024 members) and rejects duplicate member names.
func ToolSchemaLimits() Limits {
	return Limits{
		MaxBytes:             defaultToolSchemaMaxBytes,
		MaxDepth:             defaultToolSchemaMaxDepth,
		MaxTokens:            defaultToolSchemaMaxTokens,
		MaxArrayElems:        defaultToolSchemaMaxArrayElems,
		MaxObjectKeys:        defaultToolSchemaMaxObjectKeys,
		MaxStringBytes:       defaultToolSchemaMaxStringBytes,
		MaxKeyBytes:          defaultToolSchemaMaxKeyBytes,
		MaxNumberBytes:       defaultToolSchemaMaxNumberBytes,
		RejectDuplicateNames: true,
	}
}

// ToolArgumentsLimits matches the 64 KiB tool-arguments byte default with depth 64,
// bounded fan-out/number length, and RejectDuplicateNames=true.
func ToolArgumentsLimits() Limits {
	return Limits{
		MaxBytes:             defaultToolArgsMaxBytes,
		MaxDepth:             defaultToolArgsMaxDepth,
		MaxTokens:            defaultToolArgsMaxTokens,
		MaxArrayElems:        defaultToolArgsMaxArrayElems,
		MaxObjectKeys:        defaultToolArgsMaxObjectKeys,
		MaxStringBytes:       defaultToolArgsMaxStringBytes,
		MaxKeyBytes:          defaultToolArgsMaxKeyBytes,
		MaxNumberBytes:       defaultToolArgsMaxNumberBytes,
		RejectDuplicateNames: true,
	}
}

// NormalizeWithDefaults fills zero or negative numeric fields from defaults.
// RejectDuplicateNames is preserved from limits.
func NormalizeWithDefaults(limits, defaults Limits) Limits {
	return shared.NormalizeWithDefaults(limits, defaults)
}
