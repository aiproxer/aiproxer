package app

import (
	"context"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

// EntropyMaterial carries optional domain-separation inputs for resume fingerprints.
// Uniqueness of session ids and resume tokens does not depend on these fields.
type EntropyMaterial struct {
	PrincipalID        string
	AgentDigest        string
	FirstMessageDigest string
}

// Generator issues proxy-owned session ids and resume bearer tokens.
type Generator interface {
	NewSessionID(ctx context.Context, material EntropyMaterial) (domain.SessionID, error)
	NewResumeToken(ctx context.Context, material EntropyMaterial) (domain.ResumeToken, domain.TokenFingerprint, error)
}

// Store persists secure-session rows, indexes, transcripts, usage, audit, and readiness checks.
// Adapters implement this port; the interface stays consumer-owned in package app.
type Store interface {
	Create(ctx context.Context, rec domain.CreateRecord) (domain.Record, error)
	LoadByID(ctx context.Context, id domain.SessionID) (domain.Record, error)
	LoadByResumeFingerprint(ctx context.Context, fp domain.TokenFingerprint) (domain.Record, error)
	LoadByALegID(ctx context.Context, aLegID string) (domain.Record, error)
	TouchActivity(ctx context.Context, id domain.SessionID, at time.Time, source domain.ActivitySource) error
	AppendAttemptTrace(ctx context.Context, trace domain.AttemptTrace) error
	UpdateAttemptOutcome(ctx context.Context, outcome domain.AttemptOutcome) error
	// AppendTranscript appends a row, allocating the next seq under the same lock/transaction as
	// the insert: the memory adapter honors an explicit item.Seq above the current maximum and
	// allocates otherwise (zero, stale, or duplicate); durable adapters always allocate in-tx.
	// The memory adapter fails allocation at math.MaxInt64 with [domain.ErrSeqOverflow]
	// instead of wrapping; durable adapters surface the in-tx overflow as an error.
	// Callers need not preview via NextTranscriptSeq.
	AppendTranscript(ctx context.Context, item domain.TranscriptItem) error
	// NextTranscriptSeq returns the next monotonic sequence number for a new transcript row for the session.
	// It is a preview read only; AppendTranscript allocates atomically. At math.MaxInt64 the
	// memory adapter returns [domain.ErrSeqOverflow] rather than wrapping.
	NextTranscriptSeq(ctx context.Context, id domain.SessionID) (int64, error)
	AddUsage(ctx context.Context, delta domain.UsageDelta) error
	// NextAuditSeq returns the next monotonic sequence number for a new audit entry for the session.
	// It is a preview read only; AppendAudit allocates atomically. At math.MaxInt64 the
	// memory adapter returns [domain.ErrSeqOverflow], as does allocation inside AppendAudit.
	NextAuditSeq(ctx context.Context, id domain.SessionID) (int64, error)
	// AppendAudit appends a row with the same seq allocation contract as AppendTranscript:
	// memory honors an explicit item.Seq above the current maximum and allocates otherwise;
	// durable adapters always allocate in-tx. Callers need not preview via NextAuditSeq.
	AppendAudit(ctx context.Context, item domain.AuditItem) error
	Audit(ctx context.Context, id domain.SessionID, opts domain.ReadOptions) ([]domain.AuditItem, error)
	Summary(ctx context.Context, query domain.SummaryQuery) ([]domain.Summary, error)
	Transcript(ctx context.Context, id domain.SessionID, opts domain.ReadOptions) ([]domain.TranscriptItem, error)
	// ListAttemptEvidence returns chronological B-leg attempts for operator diagnostics (bounded by opts.Limit, default 100).
	ListAttemptEvidence(ctx context.Context, id domain.SessionID, opts domain.ReadOptions) ([]domain.AttemptEvidence, error)
	CheckReadiness(ctx context.Context, policy domain.PolicyMetadata) error
	// Quarantine performs an atomic, idempotent transition to SessionStatusQuarantined.
	// Durable implementations update status and append a minimal session audit row in one transaction.
	// A second identical quarantine must succeed without duplicating terminal state.
	Quarantine(ctx context.Context, in domain.QuarantineInput) error
}

// TurnRetentionStore keeps the authoritative row usable for the lifetime of an admitted turn.
// A returned release must be safe to call more than once.
type TurnRetentionStore interface {
	CreateForTurn(context.Context, domain.CreateRecord) (domain.Record, func(), error)
	RetainTurn(context.Context, domain.SessionID) (func(), error)
}

// GateRecording is the secure-session recorder port used by the runtime after gate success and
// for post-hook canonical stream events (transcript, usage, activity, audit).
type GateRecording interface {
	RecordClientTurnAfterGate(ctx context.Context, in ClientTurnRecordInput) error
	RecordPostHookStreamEvent(ctx context.Context, in StreamEventRecordInput) error
}

// SessionUsageRollup is an optional extension implemented by stores that expose per-session token
// totals for operator diagnostics. Callers type-assert from [Store] when present.
type SessionUsageRollup interface {
	UsageTokenTotals(ctx context.Context, id domain.SessionID) (inputTokens, outputTokens int64, err error)
}
