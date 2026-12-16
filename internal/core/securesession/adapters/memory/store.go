package memory

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

var (
	_ app.Store              = (*Store)(nil)
	_ app.SessionUsageRollup = (*Store)(nil)
	_ app.TurnRetentionStore = (*Store)(nil)
)

const (
	// DefaultMaxSessions bounds retained non-durable sessions. The least recently
	// used idle session is evicted when a new session would exceed the limit.
	DefaultMaxSessions = domain.DefaultMemoryMaxSessions
	// DefaultMaxItemsPerSession bounds retained transcript, audit and attempt rows
	// across one session. Quarantine has a dedicated extra audit slot.
	DefaultMaxItemsPerSession = domain.DefaultMemoryMaxItemsPerSession
	// DefaultMaxEvidenceBytes bounds ordinary evidence across all sessions.
	DefaultMaxEvidenceBytes = domain.DefaultMemoryMaxEvidenceBytes
	// RetentionSessionEvicted identifies an LRU session eviction observation.
	RetentionSessionEvicted = "session_evicted"
	// RetentionItemRejected identifies an evidence write rejected by a retention cap.
	RetentionItemRejected = "item_rejected"
)

// Store is a race-safe in-memory implementation of [app.Store].
type Store struct {
	mu sync.RWMutex

	// Pending creates reserve their keys and one slot each during approval.
	pendingIDs          map[domain.SessionID]struct{}
	pendingFingerprints map[string]struct{}
	pendingALegs        map[string]struct{}
	admissionChanged    chan struct{}

	byID            map[domain.SessionID]*sessionRow
	byFingerprint   map[string]domain.SessionID
	byALeg          map[string]domain.SessionID
	readinessError  error
	simulateDurable bool

	idleSessions          idleSessionIndex
	maxSessions           int
	maxItemsPerSession    int
	maxEvidenceBytes      int64
	retainedEvidenceBytes int64
	onRetentionEvent      func(kind string)
}

type attemptPair struct {
	trace      domain.AttemptTrace
	outcome    domain.AttemptOutcome
	hasOutcome bool
	accounting domain.AttemptAccounting
}

type sessionRow struct {
	rec           domain.Record
	activeTurns   int
	idleIndex     int
	evidenceBytes int64
	transcript    []domain.TranscriptItem
	audit         []domain.AuditItem
	// transcriptMaxSeq and auditMaxSeq hold the largest seq ever appended to
	// transcript and audit. Both sequences are append-only, so the running
	// maximum is the same value a full scan would find, and the per-append
	// sequence read stays O(1) instead of rescanning the whole session
	// (one audit row is appended per client-facing stream event).
	transcriptMaxSeq int64
	auditMaxSeq      int64

	usageIn  int64
	usageOut int64
	turnIDs  map[domain.TurnID]struct{}
	attemptN int
	attempts []attemptPair
}

// Options configures the in-memory store (testing and non-durable runtime).
type Options struct {
	// ReadinessError, when non-nil, makes CheckReadiness return it (after policy checks).
	ReadinessError error
	// SimulateDurable treats the store as durable-ready for mandatory audit/durable policy gates.
	SimulateDurable bool
	// MaxSessions caps retained sessions. Zero uses [DefaultMaxSessions]; negative
	// values also use the default. At capacity, creates evict the least recently used
	// idle session or fail if every session has a retained turn.
	MaxSessions int
	// MaxItemsPerSession caps the combined transcript, audit and attempt rows retained
	// for one session. Zero uses [DefaultMaxItemsPerSession]; negative values also use
	// the default. Quarantine has a dedicated extra audit slot.
	MaxItemsPerSession int
	// MaxEvidenceBytes caps ordinary retained evidence across all sessions.
	// Nonpositive values use [DefaultMaxEvidenceBytes].
	MaxEvidenceBytes int64
	// OnRetentionEvent, when non-nil, observes LRU session eviction and evidence
	// rejection using the bounded RetentionSessionEvicted and RetentionItemRejected
	// values. It may run concurrently with other notifications.
	OnRetentionEvent func(kind string)
}

// New returns an empty, bounded in-memory secure-session store.
func New(opts Options) *Store {
	maxSessions, maxItems := domain.EffectiveMemoryRetentionLimits(opts.MaxSessions, opts.MaxItemsPerSession)
	return &Store{
		pendingIDs:          make(map[domain.SessionID]struct{}),
		pendingFingerprints: make(map[string]struct{}),
		pendingALegs:        make(map[string]struct{}),
		byID:                make(map[domain.SessionID]*sessionRow),
		byFingerprint:       make(map[string]domain.SessionID),
		byALeg:              make(map[string]domain.SessionID),
		readinessError:      opts.ReadinessError,
		simulateDurable:     opts.SimulateDurable,
		maxSessions:         maxSessions,
		maxItemsPerSession:  maxItems,
		maxEvidenceBytes:    domain.EffectiveMemoryEvidenceLimit(opts.MaxEvidenceBytes),
		onRetentionEvent:    opts.OnRetentionEvent,
	}
}

func fpKey(fp domain.TokenFingerprint) string {
	return string(fp[:])
}

func (s *Store) evictLeastRecentlyUsedLocked() bool {
	oldest := s.oldestIdleSessionLocked()
	if oldest == nil {
		return false
	}
	oldestID := oldest.rec.SessionID
	s.idleSessions.remove(oldest)
	s.retainedEvidenceBytes -= oldest.evidenceBytes
	delete(s.byID, oldestID)
	key := fpKey(oldest.rec.ResumeFingerprint)
	if current, ok := s.byFingerprint[key]; ok && current == oldestID {
		delete(s.byFingerprint, key)
	}
	if oldest.rec.ALegID != "" {
		if current, ok := s.byALeg[oldest.rec.ALegID]; ok && current == oldestID {
			delete(s.byALeg, oldest.rec.ALegID)
		}
	}
	return true
}

func (s *Store) itemCapReachedLocked(row *sessionRow) bool {
	items := len(row.transcript) + len(row.audit) + len(row.attempts)
	if row.rec.Status.IsQuarantined() {
		items-- // The one atomic quarantine audit row uses its dedicated slot.
	}
	return items >= s.maxItemsPerSession
}

func (s *Store) observeRetention(kind string) {
	if s.onRetentionEvent != nil {
		// The observer owns only telemetry and may itself be the diagnostic sink.
		_ = safety.Call(safety.BoundaryWorker, "secure_session_memory_retention_observer", func() error {
			s.onRetentionEvent(kind)
			return nil
		})
	}
}

func (s *Store) finishEvidenceAppend(err *error) {
	s.mu.Unlock()
	// Match by identity: every other consumer of ErrEvidenceRetentionLimit uses
	// errors.Is, and the sentinel wraps ErrStorageUnavailable, so it survives
	// wrapping. A value comparison would silently stop the rejected-evidence
	// telemetry as soon as the append error is wrapped or joined.
	if errors.Is(*err, domain.ErrEvidenceRetentionLimit) {
		s.observeRetention(RetentionItemRejected)
	}
}

// Create implements [app.Store].
func (s *Store) Create(ctx context.Context, rec domain.CreateRecord) (domain.Record, error) {
	created, _, err := s.CreateWithApproval(ctx, rec, false, nil)
	return created, err
}

func (s *Store) CreateForTurn(ctx context.Context, rec domain.CreateRecord) (domain.Record, func(), error) {
	return s.CreateWithApproval(ctx, rec, true, nil)
}

// CreateWithApproval validates admission before invoking approve. The row and
// any eviction become visible together only after approval succeeds.
func (s *Store) CreateWithApproval(ctx context.Context, rec domain.CreateRecord, retain bool, approve func(domain.Record) error) (domain.Record, func(), error) {
	key := fpKey(rec.ResumeFingerprint)
	if err := s.reserveCreate(ctx, rec, key); err != nil {
		return domain.Record{}, nil, err
	}
	published, evicted := false, false
	defer func() {
		if !published {
			s.mu.Lock()
			s.releaseCreateLocked(rec, key)
			s.mu.Unlock()
		}
		if evicted {
			s.observeRetention(RetentionSessionEvicted)
		}
	}()
	row := &sessionRow{
		rec: domain.Record{
			SessionID:          rec.SessionID,
			ResumeFingerprint:  rec.ResumeFingerprint,
			Owner:              rec.Owner,
			Workspace:          rec.Workspace,
			ClientHints:        rec.ClientHints,
			Policy:             rec.Policy,
			ALegID:             rec.ALegID,
			Status:             domain.SessionStatusActive,
			ResumeEligible:     rec.ResumeEligible,
			LastActivityAt:     rec.CreatedAt,
			LastActivitySource: domain.ActivitySystem,
			CreatedAt:          rec.CreatedAt,
		},
		transcript: []domain.TranscriptItem{},
		audit:      []domain.AuditItem{},
		turnIDs:    make(map[domain.TurnID]struct{}),
	}
	if approve != nil {
		if err := approve(row.rec); err != nil {
			return domain.Record{}, nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.byID) == s.maxSessions {
		if !s.evictLeastRecentlyUsedLocked() {
			return domain.Record{}, nil, domain.ErrStorageUnavailable
		}
		evicted = true
	}
	s.byID[rec.SessionID] = row
	s.byFingerprint[key] = rec.SessionID
	if rec.ALegID != "" {
		s.byALeg[rec.ALegID] = rec.SessionID
	}
	var release func()
	if retain {
		release = s.retainLocked(row)
	} else {
		s.idleSessions.add(row)
	}
	s.releaseCreateLocked(rec, key)
	published = true
	return row.rec, release, nil
}

func (s *Store) reserveCreate(ctx context.Context, rec domain.CreateRecord, key string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		reserved, err := s.tryReserveCreateLocked(rec, key)
		if reserved || err != nil {
			s.mu.Unlock()
			return err
		}
		changed := s.admissionChangeLocked()
		s.mu.Unlock()
		if err := waitForAdmissionChange(ctx, changed); err != nil {
			return err
		}
	}
}

func (s *Store) tryReserveCreateLocked(rec domain.CreateRecord, key string) (bool, error) {
	if _, dup := s.byID[rec.SessionID]; dup {
		return false, domain.ErrDuplicateSessionID
	}
	if _, dup := s.byFingerprint[key]; dup {
		return false, domain.ErrDuplicateFingerprint
	}
	if _, dup := s.byALeg[rec.ALegID]; dup {
		return false, domain.ErrDuplicateSessionID
	}
	_, pendingID := s.pendingIDs[rec.SessionID]
	_, pendingFingerprint := s.pendingFingerprints[key]
	_, pendingALeg := s.pendingALegs[rec.ALegID]
	if pendingID || pendingFingerprint || pendingALeg {
		return false, nil
	}
	if !s.hasUnreservedSessionSlotLocked() {
		if len(s.pendingIDs) == 0 {
			return false, domain.ErrStorageUnavailable
		}
		return false, nil
	}
	s.pendingIDs[rec.SessionID] = struct{}{}
	s.pendingFingerprints[key] = struct{}{}
	if rec.ALegID != "" {
		s.pendingALegs[rec.ALegID] = struct{}{}
	}
	return true, nil
}

func (s *Store) hasUnreservedSessionSlotLocked() bool {
	pinned := len(s.byID) - s.idleSessions.len()
	return pinned+len(s.pendingIDs) < s.maxSessions
}

func (s *Store) releaseCreateLocked(rec domain.CreateRecord, key string) {
	delete(s.pendingIDs, rec.SessionID)
	delete(s.pendingFingerprints, key)
	delete(s.pendingALegs, rec.ALegID)
	s.signalAdmissionChangeLocked()
}

func (s *Store) admissionChangeLocked() <-chan struct{} {
	if s.admissionChanged == nil {
		s.admissionChanged = make(chan struct{})
	}
	return s.admissionChanged
}

func (s *Store) signalAdmissionChangeLocked() {
	if s.admissionChanged != nil {
		close(s.admissionChanged)
		s.admissionChanged = nil
	}
}

func waitForAdmissionChange(ctx context.Context, changed <-chan struct{}) error {
	select {
	case <-changed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RetainTurn pins an existing row for one turn, independently of concurrent resumes.
func (s *Store) RetainTurn(ctx context.Context, id domain.SessionID) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		row, ok := s.byID[id]
		if !ok {
			s.mu.Unlock()
			return nil, domain.ErrSessionNotFound
		}
		// Pending creates can use free slots or evict idle sessions. A first
		// pin must leave enough capacity for every approved create to commit.
		if row.activeTurns > 0 || s.hasUnreservedSessionSlotLocked() {
			if row.activeTurns == 0 {
				s.idleSessions.remove(row)
			}
			release := s.retainLocked(row)
			s.mu.Unlock()
			return release, nil
		}
		changed := s.admissionChangeLocked()
		s.mu.Unlock()
		if err := waitForAdmissionChange(ctx, changed); err != nil {
			return nil, err
		}
	}
}

func (s *Store) retainLocked(row *sessionRow) func() {
	row.activeTurns++
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		row.activeTurns--
		if row.activeTurns == 0 {
			s.idleSessions.add(row)
			s.signalAdmissionChangeLocked()
		}
	})
}

func (s *Store) LoadByID(ctx context.Context, id domain.SessionID) (domain.Record, error) {
	_ = ctx
	s.mu.RLock()
	defer s.mu.RUnlock()
	row, ok := s.byID[id]
	if !ok {
		return domain.Record{}, domain.ErrSessionNotFound
	}
	return copyRecord(row.rec), nil
}

func (s *Store) LoadByResumeFingerprint(ctx context.Context, fp domain.TokenFingerprint) (domain.Record, error) {
	_ = ctx
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.byFingerprint[fpKey(fp)]
	if !ok {
		return domain.Record{}, domain.ErrSessionNotFound
	}
	row, ok := s.byID[id]
	if !ok {
		return domain.Record{}, domain.ErrSessionNotFound
	}
	return copyRecord(row.rec), nil
}

func (s *Store) LoadByALegID(ctx context.Context, aLegID string) (domain.Record, error) {
	_ = ctx
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.byALeg[aLegID]
	if !ok {
		return domain.Record{}, domain.ErrSessionNotFound
	}
	row, ok := s.byID[id]
	if !ok {
		return domain.Record{}, domain.ErrSessionNotFound
	}
	return copyRecord(row.rec), nil
}

func (s *Store) TouchActivity(ctx context.Context, id domain.SessionID, at time.Time, source domain.ActivitySource) error {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.byID[id]
	if !ok {
		return domain.ErrSessionNotFound
	}
	// Monotonic merge: ignore strictly older touches (concurrent out-of-order activity).
	if at.Before(row.rec.LastActivityAt) {
		return nil
	}
	if row.activeTurns == 0 {
		s.idleSessions.touch(row, at)
	} else {
		row.rec.LastActivityAt = at
	}
	row.rec.LastActivitySource = source
	return nil
}

func (s *Store) AppendAttemptTrace(ctx context.Context, trace domain.AttemptTrace) (err error) {
	_ = ctx
	s.mu.Lock()
	defer s.finishEvidenceAppend(&err)
	row, ok := s.byID[trace.SessionID]
	if !ok {
		return domain.ErrSessionNotFound
	}
	fields := traceStrings(&trace)
	if s.itemCapReachedLocked(row) || !s.chargeEvidenceLocked(row, attemptRowBytes+fields.bytes()+settingsBytes(trace.Settings)) {
		return domain.ErrEvidenceRetentionLimit
	}
	fields.clone()
	trace.Settings = copyAttemptSettings(trace.Settings)
	for i, tool := range trace.Settings.ToolSummary {
		trace.Settings.ToolSummary[i] = strings.Clone(tool)
	}
	row.attemptN++
	row.rec.LatestAttemptTrace = trace
	row.attempts = append(row.attempts, attemptPair{trace: trace})
	return nil
}

func (s *Store) UpdateAttemptOutcome(ctx context.Context, outcome domain.AttemptOutcome) (err error) {
	_ = ctx
	s.mu.Lock()
	defer s.finishEvidenceAppend(&err)
	row, ok := s.byID[outcome.SessionID]
	if !ok {
		return domain.ErrSessionNotFound
	}
	matched := false
	for i := range slices.Backward(row.attempts) {
		ap := &row.attempts[i]
		if ap.trace.TurnID != outcome.TurnID || ap.trace.BLegID != outcome.BLegID {
			continue
		}
		matched = true
		if ap.hasOutcome {
			continue
		}
		fields := outcomeStrings(&outcome)
		if !s.chargeEvidenceLocked(row, fields.bytes()) {
			return domain.ErrEvidenceRetentionLimit
		}
		fields.clone()
		ap.outcome = outcome
		ap.hasOutcome = true
		row.rec.LatestAttemptOutcome = outcome
		return nil
	}
	if !matched && s.itemCapReachedLocked(row) {
		return domain.ErrEvidenceRetentionLimit
	}
	return domain.ErrSessionNotFound
}

func (s *Store) AppendTranscript(ctx context.Context, item domain.TranscriptItem) (err error) {
	_ = ctx
	s.mu.Lock()
	defer s.finishEvidenceAppend(&err)
	row, ok := s.byID[item.SessionID]
	if !ok {
		return domain.ErrSessionNotFound
	}
	if !row.rec.Policy.TranscriptEnabled {
		return domain.ErrTranscriptDisabled
	}
	// Allocation at MaxInt64 must fail before charging, never wrap to MinInt64.
	if item.Seq <= row.transcriptMaxSeq && row.transcriptMaxSeq == math.MaxInt64 {
		return domain.ErrSeqOverflow
	}
	fields := evidenceStrings{(*string)(&item.SessionID), (*string)(&item.TurnID), &item.EventKind, &item.PayloadRef}
	if s.itemCapReachedLocked(row) || !s.chargeEvidenceLocked(row, transcriptRowBytes+fields.bytes()) {
		return domain.ErrEvidenceRetentionLimit
	}
	// Allocate in-lock when the caller did not supply a fresh seq (zero, stale,
	// or duplicate), matching the durable adapters' in-transaction allocation.
	// An explicit seq above the current maximum is honored verbatim.
	if item.Seq <= row.transcriptMaxSeq {
		item.Seq = row.transcriptMaxSeq + 1
	}
	fields.clone()
	row.transcript = append(row.transcript, item)
	row.transcriptMaxSeq = max(row.transcriptMaxSeq, item.Seq)
	row.turnIDs[item.TurnID] = struct{}{}
	return nil
}

func (s *Store) NextTranscriptSeq(ctx context.Context, id domain.SessionID) (int64, error) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.byID[id]
	if !ok {
		return 0, domain.ErrSessionNotFound
	}
	if row.transcriptMaxSeq == math.MaxInt64 {
		return 0, domain.ErrSeqOverflow
	}
	return row.transcriptMaxSeq + 1, nil
}

func (s *Store) AddUsage(ctx context.Context, delta domain.UsageDelta) (err error) {
	_ = ctx
	s.mu.Lock()
	defer s.finishEvidenceAppend(&err)
	row, ok := s.byID[delta.SessionID]
	if !ok {
		return domain.ErrSessionNotFound
	}
	if delta.BLegID != "" {
		deltaAccounting := domain.AttemptAccounting{
			BLegID:                   delta.BLegID,
			InputTokens:              delta.InputTokens,
			OutputTokens:             delta.OutputTokens,
			CacheReadTokens:          delta.CacheReadTokens,
			CacheWriteTokens:         delta.CacheWriteTokens,
			NonCachedInputTokens:     delta.NonCachedInputTokens,
			ReasoningTokens:          delta.ReasoningTokens,
			NonReasoningOutputTokens: delta.NonReasoningOutputTokens,
			TotalTokens:              delta.TotalTokens,
			CostNanoUnits:            delta.CostNanoUnits,
			CostMinorUnits:           delta.CostMinorUnits,
			Currency:                 delta.Currency,
			CostSource:               delta.CostSource,
			RawUsageJSON:             delta.RawUsageJSON,
			BillingUnavailable:       delta.BillingUnavailable,
			RequestStartedAt:         delta.RequestStartedAt,
			FirstRemoteEventAt:       delta.FirstRemoteEventAt,
			FirstMeaningfulTokenAt:   delta.FirstMeaningfulTokenAt,
			RemoteCompletedAt:        delta.RemoteCompletedAt,
			ProxyCompletedAt:         delta.ProxyCompletedAt,
			TTFTMillis:               delta.TTFTMillis,
			RemoteDurationMillis:     delta.RemoteDurationMillis,
			CompletionDurationMillis: delta.CompletionDurationMillis,
			CompletionTPSMilli:       delta.CompletionTPSMilli,
		}
		var attempt *attemptPair
		for i := range slices.Backward(row.attempts) {
			ap := &row.attempts[i]
			if ap.trace.TurnID == delta.TurnID && ap.trace.BLegID == delta.BLegID {
				attempt = ap
				break
			}
		}
		if !s.mergeAccountingLocked(row, attempt, deltaAccounting) {
			return domain.ErrEvidenceRetentionLimit
		}
	}
	row.usageIn += delta.InputTokens
	row.usageOut += delta.OutputTokens
	return nil
}

func (s *Store) NextAuditSeq(ctx context.Context, id domain.SessionID) (int64, error) {
	_ = ctx
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.byID[id]
	if !ok {
		return 0, domain.ErrSessionNotFound
	}
	return nextAuditSeqLocked(row)
}

// nextAuditSeqLocked returns the next audit sequence number for row.
// Caller must hold s.mu.
func nextAuditSeqLocked(row *sessionRow) (int64, error) {
	if row.auditMaxSeq == math.MaxInt64 {
		return 0, domain.ErrSeqOverflow
	}
	return row.auditMaxSeq + 1, nil
}

func (s *Store) AppendAudit(ctx context.Context, item domain.AuditItem) (err error) {
	_ = ctx
	s.mu.Lock()
	defer s.finishEvidenceAppend(&err)
	row, ok := s.byID[item.SessionID]
	if !ok {
		return domain.ErrSessionNotFound
	}
	// Allocation at MaxInt64 must fail before charging, never wrap to MinInt64.
	if item.Seq <= row.auditMaxSeq && row.auditMaxSeq == math.MaxInt64 {
		return domain.ErrSeqOverflow
	}
	fields := evidenceStrings{(*string)(&item.SessionID), (*string)(&item.TurnID), &item.Action, &item.Result}
	if s.itemCapReachedLocked(row) || !s.chargeEvidenceLocked(row, auditRowBytes+fields.bytes()) {
		return domain.ErrEvidenceRetentionLimit
	}
	if item.Seq <= row.auditMaxSeq {
		item.Seq = row.auditMaxSeq + 1
	}
	fields.clone()
	row.audit = append(row.audit, item)
	row.auditMaxSeq = max(row.auditMaxSeq, item.Seq)
	return nil
}

func (s *Store) Audit(ctx context.Context, id domain.SessionID, opts domain.ReadOptions) ([]domain.AuditItem, error) {
	_ = ctx
	s.mu.RLock()
	defer s.mu.RUnlock()
	row, ok := s.byID[id]
	if !ok {
		return nil, domain.ErrSessionNotFound
	}
	out := filterAuditAfterSeq(row.audit, opts.AfterSeq, opts.Limit)
	if out == nil {
		return []domain.AuditItem{}, nil
	}
	return out, nil
}

func (s *Store) Transcript(ctx context.Context, id domain.SessionID, opts domain.ReadOptions) ([]domain.TranscriptItem, error) {
	_ = ctx
	s.mu.RLock()
	defer s.mu.RUnlock()
	row, ok := s.byID[id]
	if !ok {
		return nil, domain.ErrSessionNotFound
	}
	if !row.rec.Policy.TranscriptEnabled {
		return []domain.TranscriptItem{}, nil
	}
	out := filterTranscriptAfterSeq(row.transcript, opts.AfterSeq, opts.Limit)
	if out == nil {
		return []domain.TranscriptItem{}, nil
	}
	return out, nil
}

func (s *Store) ListAttemptEvidence(ctx context.Context, id domain.SessionID, opts domain.ReadOptions) ([]domain.AttemptEvidence, error) {
	_ = ctx
	s.mu.RLock()
	defer s.mu.RUnlock()
	row, ok := s.byID[id]
	if !ok {
		return nil, domain.ErrSessionNotFound
	}
	limit := opts.Limit
	if limit <= 0 || limit > 5000 {
		limit = 100
	}
	src := row.attempts
	if len(src) > limit {
		src = src[len(src)-limit:]
	}
	out := make([]domain.AttemptEvidence, 0, len(src))
	for _, ap := range src {
		ev := domain.AttemptEvidence{Trace: ap.trace, Accounting: ap.accounting}
		ev.Trace.Settings = copyAttemptSettings(ev.Trace.Settings)
		if ap.hasOutcome {
			ev.Outcome = ap.outcome
		}
		out = append(out, ev)
	}
	return out, nil
}

func (s *Store) Summary(ctx context.Context, query domain.SummaryQuery) ([]domain.Summary, error) {
	_ = ctx
	s.mu.RLock()
	defer s.mu.RUnlock()
	matches := make([]domain.SessionID, 0, len(s.byID))
	for id, row := range s.byID {
		if query.OwnerID != "" && row.rec.Owner.ID != query.OwnerID {
			continue
		}
		if query.WorkspaceID != "" && row.rec.Workspace.ID != query.WorkspaceID {
			continue
		}
		matches = append(matches, id)
	}
	slices.SortFunc(matches, func(a, b domain.SessionID) int {
		ra, rb := s.byID[a].rec, s.byID[b].rec
		if !ra.LastActivityAt.Equal(rb.LastActivityAt) {
			if ra.LastActivityAt.Before(rb.LastActivityAt) {
				return 1
			}
			return -1
		}
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
		return 0
	})
	limit := query.Limit
	if limit <= 0 {
		limit = 100
	}
	if len(matches) > limit {
		matches = matches[:limit]
	}
	out := make([]domain.Summary, 0, len(matches))
	for _, id := range matches {
		row := s.byID[id]
		out = append(out, domain.Summary{
			SessionID:      id,
			OwnerID:        row.rec.Owner.ID,
			WorkspaceID:    row.rec.Workspace.ID,
			LastActivityAt: row.rec.LastActivityAt,
			TurnCount:      len(row.turnIDs),
			AttemptCount:   row.attemptN,

			Status:            row.rec.Status,
			ResumeEligible:    row.rec.ResumeEligible,
			ALegID:            row.rec.ALegID,
			PolicyVersion:     row.rec.Policy.PolicyVersion,
			TranscriptEnabled: row.rec.Policy.TranscriptEnabled,
			RedactionProfile:  row.rec.Policy.RedactionProfile,
			AuditMode:         row.rec.Policy.AuditMode,
			UsageInputTokens:  row.usageIn,
			UsageOutputTokens: row.usageOut,
		})
	}
	return out, nil
}

// UsageTokenTotals implements [github.com/aiproxer/aiproxer/internal/core/securesession/app.SessionUsageRollup].
func (s *Store) UsageTokenTotals(ctx context.Context, id domain.SessionID) (int64, int64, error) {
	_ = ctx
	s.mu.RLock()
	defer s.mu.RUnlock()
	row, ok := s.byID[id]
	if !ok {
		return 0, 0, domain.ErrSessionNotFound
	}
	return row.usageIn, row.usageOut, nil
}

func (s *Store) CheckReadiness(ctx context.Context, policy domain.PolicyMetadata) error {
	_ = ctx
	s.mu.RLock()
	re := s.readinessError
	sd := s.simulateDurable
	s.mu.RUnlock()
	if re != nil {
		return re
	}
	if policy.AuditMode == "mandatory" && !sd {
		return domain.ErrMandatoryAuditFailure
	}
	return nil
}

func filterTranscriptAfterSeq(items []domain.TranscriptItem, after int64, limit int) []domain.TranscriptItem {
	buf := make([]domain.TranscriptItem, 0, len(items))
	for _, it := range items {
		if it.Seq <= after {
			continue
		}
		buf = append(buf, it)
	}
	if limit > 0 && len(buf) > limit {
		buf = buf[:limit]
	}
	return buf
}

func filterAuditAfterSeq(items []domain.AuditItem, after int64, limit int) []domain.AuditItem {
	buf := make([]domain.AuditItem, 0, len(items))
	for _, it := range items {
		if it.Seq <= after {
			continue
		}
		buf = append(buf, it)
	}
	if limit > 0 && len(buf) > limit {
		buf = buf[:limit]
	}
	return buf
}
