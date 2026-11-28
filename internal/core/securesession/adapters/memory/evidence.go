package memory

import (
	"slices"
	"strings"
	"unsafe"

	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

const (
	// Allow for spare slice capacity and the transcript's turn index.
	transcriptRowBytes = 3*int64(unsafe.Sizeof(domain.TranscriptItem{})) + 64
	auditRowBytes      = 3 * int64(unsafe.Sizeof(domain.AuditItem{}))
	attemptRowBytes    = 3 * int64(unsafe.Sizeof(attemptPair{}))
)

func (s *Store) chargeEvidenceLocked(row *sessionRow, delta int64) bool {
	if delta > s.maxEvidenceBytes-s.retainedEvidenceBytes {
		return false
	}
	row.evidenceBytes += delta
	s.retainedEvidenceBytes += delta
	return true
}

// Clone accepted string fields so their backing storage matches the charged lengths.
type evidenceStrings []*string

func (fields evidenceStrings) bytes() int64 {
	var size int64
	for _, field := range fields {
		size += int64(len(*field))
	}
	return size
}

func (fields evidenceStrings) clone() {
	for _, field := range fields {
		*field = strings.Clone(*field)
	}
}

func traceStrings(trace *domain.AttemptTrace) evidenceStrings {
	return evidenceStrings{
		(*string)(&trace.SessionID), (*string)(&trace.TurnID), &trace.ALegID, &trace.BLegID,
		&trace.RequestedModel, &trace.RequestedAlias, &trace.ResolvedBackend, &trace.ResolvedModel,
		&trace.RouteSource, &trace.RouteReason, &trace.Settings.ReasoningEffort,
		&trace.Settings.Verbosity, &trace.Settings.BackendOptionsDigest,
	}
}

func outcomeStrings(outcome *domain.AttemptOutcome) evidenceStrings {
	return evidenceStrings{
		(*string)(&outcome.SessionID), (*string)(&outcome.TurnID), &outcome.BLegID,
		(*string)(&outcome.SurfaceState), &outcome.ProviderStatus, &outcome.ErrorCode,
		&outcome.TimeoutClass, &outcome.DebugReason,
	}
}

func accountingStrings(accounting *domain.AttemptAccounting) evidenceStrings {
	return evidenceStrings{&accounting.BLegID, &accounting.Currency, &accounting.CostSource, &accounting.RawUsageJSON}
}

func settingsBytes(settings domain.AttemptSettings) int64 {
	// Include backing storage for the optional scalars and the tool names.
	size := int64(unsafe.Sizeof(float64(0)) + unsafe.Sizeof(int(0)))
	size += int64(len(settings.ToolSummary)) * int64(unsafe.Sizeof(""))
	for _, name := range settings.ToolSummary {
		size += int64(len(name))
	}
	return size
}

func copyAttemptSettings(settings domain.AttemptSettings) domain.AttemptSettings {
	settings.ToolSummary = slices.Clone(settings.ToolSummary)
	if settings.Temperature != nil {
		settings.Temperature = new(*settings.Temperature)
	}
	if settings.MaxTokens != nil {
		settings.MaxTokens = new(*settings.MaxTokens)
	}
	return settings
}

func copyRecord(rec domain.Record) domain.Record {
	rec.LatestAttemptTrace.Settings = copyAttemptSettings(rec.LatestAttemptTrace.Settings)
	return rec
}

func (s *Store) mergeAccountingLocked(row *sessionRow, attempt *attemptPair, delta domain.AttemptAccounting) bool {
	latest := domain.MergeAttemptAccounting(row.rec.LatestAttemptAccounting, delta)
	growth := accountingStrings(&latest).bytes() - accountingStrings(&row.rec.LatestAttemptAccounting).bytes()
	if attempt != nil {
		merged := domain.MergeAttemptAccounting(attempt.accounting, delta)
		growth += accountingStrings(&merged).bytes() - accountingStrings(&attempt.accounting).bytes()
	}
	if !s.chargeEvidenceLocked(row, growth) {
		return false
	}
	accountingStrings(&delta).clone()
	row.rec.LatestAttemptAccounting = domain.MergeAttemptAccounting(row.rec.LatestAttemptAccounting, delta)
	if attempt != nil {
		attempt.accounting = domain.MergeAttemptAccounting(attempt.accounting, delta)
	}
	return true
}
