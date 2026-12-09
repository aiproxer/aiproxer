// Package prefixreuse owns generation-local, independently allocated history
// bytes. Authorization remains in the host; keys are never lookup capabilities.
package prefixreuse

import (
	"context"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

type RequestID [16]byte

type ProbeInput struct{ Request RequestID }

// Scope is an exact host serialization of the complete authority scope, not a
// digest or a client key. Generation is bound separately by the store.
type Scope struct{ Key, ALegID string }

type ScopeProof struct {
	Request    RequestID
	Generation uint64
	Scope      Scope
	Deadline   time.Time
}

type CandidateBinding struct {
	Request             RequestID
	Generation, Version uint64
}

// TurnReceipt must bind the candidate to both current core confirmation and the
// frontend's successful consumed terminal outcome. Ingress acceptance is not one.
type TurnReceipt struct {
	Binding  CandidateBinding
	Scope    Scope
	Deadline time.Time
}

type (
	ScopeProbe    func(context.Context, ProbeInput) (ScopeProof, bool)
	TurnConfirmer func(context.Context, CandidateBinding) (TurnReceipt, bool)
	ScopeAlive    func(context.Context, Scope) bool
)

type Config struct {
	Generation uint64
	Bytes      int64
	Entries    int
	IdleTTL    time.Duration
	Logger     *slog.Logger
	// Now must be a pure, nonblocking clock read. Authority callbacks run outside locks.
	Now func() time.Time
	// ObserveProbe measures each bound authority callback, outside all store locks.
	ObserveProbe func(time.Duration)
}

type Stats struct {
	Bytes                                                         int64
	Entries                                                       int
	Hits, Misses, BudgetRefused, Evicted, Expired, Retired, Stale uint64
	VerifiedResumes, VerifiedItems                                uint64
}

type Store struct {
	mu                                            sync.Mutex
	budget                                        *Budget
	cfg                                           Config
	probe                                         ScopeProbe
	confirm                                       TurnConfirmer
	alive                                         ScopeAlive
	head, cursor                                  *entry
	nextVersion, retirement                       uint64
	active, retired, closed, joined, baseReleased bool
	stats                                         Stats
	cancel                                        context.CancelFunc
	workers                                       *errgroup.Group
}

type entry struct {
	prev, next                        *entry
	segs                              []*segment
	dataBytes                         int64
	historyPresent                    bool
	scope                             Scope
	version                           uint64
	used, deadline                    time.Time
	refs                              int
	staged, indexed, watermark, stale bool
}

type Candidate struct {
	mu      sync.Mutex
	store   *Store
	entry   *entry
	binding CandidateBinding
}

type Lease struct {
	mu       sync.Mutex
	store    *Store
	entry    *entry
	request  RequestID
	deadline time.Time
	matched  int
	viewSize int64
	viewSpan int
}

// NewStore is inert until Start at generation publication. All callbacks are
// host-bound: Probe must recheck current authority on every invocation; Confirm
// must consume one actual successful-turn receipt for the exact binding. Alive
// is the existing read-only missing/retired/quarantined-session predicate.
// Neither callbacks nor Scope may retain raw carriers or request resources.
func NewStore(b *Budget, cfg Config, probe ScopeProbe, confirm TurnConfirmer, alive ScopeAlive) (*Store, error) {
	if cfg.Bytes < 0 || cfg.Entries < 0 {
		return nil, errLimits
	}
	if cfg.Bytes == 0 || cfg.Entries == 0 {
		return nil, nil
	}
	if b == nil || cfg.Generation == 0 || cfg.IdleTTL < time.Second || probe == nil || confirm == nil || alive == nil {
		return nil, errLimits
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if storeBytes > cfg.Bytes || !b.reserve(storeBytes, 0, 0) {
		b.RecordDecision(BudgetDenied)
		return nil, errBudget
	}
	return &Store{budget: b, cfg: cfg, probe: probe, confirm: confirm, alive: alive, stats: Stats{Bytes: storeBytes}}, nil
}

func (s *Store) Acquire(ctx context.Context, in ProbeInput) (_ *Lease, hit bool) {
	defer func() {
		if !hit {
			s.RecordDecision(LookupMiss)
		}
	}()
	if ctx.Err() != nil {
		return nil, false
	}
	s.mu.Lock()
	if !s.active || s.closed {
		s.stats.Misses++
		s.mu.Unlock()
		return nil, false
	}
	probe, epoch := s.probe, s.retirement
	s.mu.Unlock()
	// No index, scope equality or retained bytes are inspected before this call.
	proof, ok := s.probeScope(ctx, in, probe)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || s.closed {
		s.stats.Misses++
		return nil, false
	}
	now := s.cfg.Now()
	if !ok || ctx.Err() != nil || epoch != s.retirement || in.Request == (RequestID{}) || proof.Request != in.Request || proof.Generation != s.cfg.Generation || !before(now, proof.Deadline) || !validScope(proof.Scope) {
		s.stats.Misses++
		return nil, false
	}
	for e := s.head; e != nil; e = e.next {
		if !e.indexed || e.scope != proof.Scope {
			continue
		}
		if !s.fresh(e, now) {
			e.indexed = false
			s.stats.Expired++
			s.RecordDecision(Expired)
			s.collect(now)
			break
		}
		// Pin before reserving reader metadata so eviction cannot select this entry.
		if e.refs == math.MaxInt {
			s.stats.BudgetRefused++
			s.RecordDecision(BudgetDenied)
			break
		}
		e.refs++
		if !s.reserve(leaseBytes, 0, now) {
			e.refs--
			s.collect(now)
			break
		}
		s.stats.Hits++
		s.RecordDecision(LookupHit)
		return &Lease{store: s, entry: e, request: in.Request, deadline: proof.Deadline}, true
	}
	s.stats.Misses++
	return nil, false
}

// StageHistory copies only the supplied history bytes, never its spare capacity
// or external backing. The caller retains independent current-request storage.
// Defer Discard immediately; Publish consumes the candidate on every outcome.
func (s *Store) StageHistory(ctx context.Context, in ProbeInput, history []byte) (*Candidate, bool) {
	if ctx.Err() != nil || in.Request == (RequestID{}) || len(history) == 0 {
		return nil, false
	}
	n := int64(len(history))
	c, ok := s.stage(ctx, in, stageSpec{own: true, rawBytes: n, dataBytes: n})
	if !ok {
		return nil, false
	}
	copy(c.entry.segs[0].raw, history)
	return c, true
}

// stageSpec is the retained segment shape of one staged entry: the verified
// segments it borrows and, optionally, one owned segment holding the suffix.
// own requires rawBytes/dataBytes; a borrowed-only entry rejects them.
type stageSpec struct {
	base                *VerifiedBase
	own                 bool
	present             bool
	rawBytes, dataBytes int64
}

// stage reserves the exact retained shape once, before any allocation or
// capture I/O, and links the entry with its final segment set: no later
// reservation can refuse after the suffix has already been copied.
func (s *Store) stage(ctx context.Context, in ProbeInput, spec stageSpec) (*Candidate, bool) {
	var baseSegs []*segment
	if spec.base != nil {
		if spec.base.store != s {
			return nil, false
		}
		baseSegs = spec.base.segs
	}
	slots := len(baseSegs)
	if spec.own {
		slots++
	}
	if slots == 0 || spec.rawBytes < 0 || spec.dataBytes < spec.rawBytes || !spec.own && (spec.rawBytes != 0 || spec.dataBytes != 0) {
		return nil, false
	}
	n, ok := checkedAdd(entryBytes+candidateBytes+int64(slots)*segmentPtrBytes, spec.dataBytes)
	if ok && spec.own {
		n, ok = checkedAdd(n, segmentBytes)
	}
	if !ok || spec.rawBytes > int64(math.MaxInt) || in.Request == (RequestID{}) {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || s.closed || ctx.Err() != nil || s.nextVersion == math.MaxUint64 {
		return nil, false
	}
	now := s.cfg.Now()
	if !s.reserve(n, 1, now) {
		return nil, false
	}
	s.nextVersion++
	e := &entry{version: s.nextVersion, used: now, refs: 1, staged: true, historyPresent: spec.present}
	e.segs = make([]*segment, 0, slots)
	if spec.base != nil {
		e.dataBytes = spec.base.dataBytes
		for _, seg := range baseSegs {
			seg.refs++
			e.segs = append(e.segs, seg)
		}
	}
	if spec.own {
		seg := &segment{raw: make([]byte, int(spec.rawBytes)), bytes: spec.dataBytes, refs: 1}
		if spec.base != nil {
			seg.base = spec.base.raw
		}
		e.segs = append(e.segs, seg)
		e.dataBytes += spec.dataBytes
	}
	s.insert(e)
	return &Candidate{store: s, entry: e, binding: CandidateBinding{Request: in.Request, Generation: s.cfg.Generation, Version: e.version}}, true
}

// Publish asks the host for actual-turn confirmation, not a caller-constructed
// authority key. No request context, receipt handle or authority callback result
// is retained: only independently copied scope strings and the deadline survive.
func (s *Store) Publish(ctx context.Context, c *Candidate) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	belongs := c.store == s && c.entry != nil
	binding := c.binding
	c.mu.Unlock()
	if !belongs {
		return false
	}
	defer c.Discard()
	s.mu.Lock()
	confirm, epoch, active := s.confirm, s.retirement, s.active && !s.closed
	s.mu.Unlock()
	if !active || ctx.Err() != nil {
		return false
	}
	receipt, ok := confirm(ctx, binding)
	c.mu.Lock()
	defer c.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.store != s || c.entry == nil || !s.active || s.closed {
		return false
	}
	e := c.entry
	now := s.cfg.Now()
	if !ok || ctx.Err() != nil || epoch != s.retirement || receipt.Binding != binding || !validScope(receipt.Scope) || !before(now, receipt.Deadline) || e.stale || !now.Before(e.used.Add(s.cfg.IdleTTL)) || s.newer(receipt.Scope, e.version) {
		s.stats.Stale++
		s.RecordDecision(Stale)
		return false
	}
	n, ok := checkedAdd(int64(len(receipt.Scope.Key)), int64(len(receipt.Scope.ALegID)))
	if !ok || !s.reserve(n, 0, now) {
		return false
	}
	e.scope = Scope{Key: strings.Clone(receipt.Scope.Key), ALegID: strings.Clone(receipt.Scope.ALegID)}
	e.deadline = receipt.Deadline
	e.used = now
	e.staged = false
	for previous := s.head; previous != nil; previous = previous.next {
		if previous.watermark && previous.scope == e.scope {
			previous.indexed = false
			previous.watermark = false
		}
	}
	s.RecordDecision(Published)
	e.watermark = true
	e.indexed = true
	e.refs--
	c.entry = nil
	c.store = nil
	s.release(candidateBytes, 0)
	s.collect(now)
	return true
}

func validScope(k Scope) bool             { return k.Key != "" && k.ALegID != "" }
func before(now, deadline time.Time) bool { return deadline.IsZero() || now.Before(deadline) }
func (s *Store) fresh(e *entry, now time.Time) bool {
	return before(now, e.deadline) && now.Before(e.used.Add(s.cfg.IdleTTL))
}

func (c *Candidate) Binding() CandidateBinding { return c.binding }
func (c *Candidate) Discard() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.store
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.RecordDecision(CandidateDiscarded)
	e := c.entry
	e.refs--
	e.staged = false
	c.entry = nil
	c.store = nil
	s.release(candidateBytes, 0)
	s.collect(time.Time{})
}

func (l *Lease) Release() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.store
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l.entry.refs--
	l.entry = nil
	l.store = nil
	s.release(leaseBytes, 0)
	s.collect(time.Time{})
}

func (s *Store) insert(e *entry) {
	e.next = s.head
	if s.head != nil {
		s.head.prev = e
	}
	s.head = e
	if s.cursor == nil {
		s.cursor = e
	}
}

func (s *Store) remove(e *entry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		s.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	}
	if s.cursor == e {
		s.cursor = e.next
		if s.cursor == nil {
			s.cursor = s.head
		}
	}
	e.next = nil
	e.prev = nil
}

func (s *Store) newer(scope Scope, version uint64) bool {
	for e := s.head; e != nil; e = e.next {
		if e.watermark && e.scope == scope && e.version > version {
			return true
		}
	}
	return false
}

// An evicted latest success keeps only a charged scope/version watermark while
// older unknown-scope candidates can still publish. Otherwise index eviction
// would allow a stale overlapping turn to resurrect it. No backing chain stays
// alive: unpinned bytes are freed immediately. Publication clears superseded
// watermarks, so collection needs only one oldest-publishable-stage scan.
// A zero sample conservatively preserves live-stage fences during clock-free
// release. Retirement marks all stages stale before terminal collection.
func (s *Store) oldestStage(now time.Time) uint64 {
	oldestStage := uint64(math.MaxUint64)
	for e := s.head; e != nil; e = e.next {
		if e.staged && !e.stale && e.version < oldestStage && now.Before(e.used.Add(s.cfg.IdleTTL)) {
			oldestStage = e.version
		}
	}
	return oldestStage
}

func (s *Store) collect(now time.Time) {
	oldestStage := s.oldestStage(now)
	for e := s.head; e != nil; {
		next := e.next
		if !e.indexed && e.refs == 0 {
			// Every entry retains at least one charged segment slot, so the
			// first drop always releases bytes; a retained watermark re-enters
			// with no segments and releases nothing.
			s.release(dropSegments(e), 0)
			if !e.watermark || oldestStage >= e.version {
				s.remove(e)
				s.release(entryBytes+int64(len(e.scope.Key))+int64(len(e.scope.ALegID)), 1)
				e.scope = Scope{}
			}
		}
		e = next
	}
	s.releaseBase()
}

// RecordVerifiedResume counts only codec consumption after exact verification.
func (s *Store) RecordVerifiedResume(items int) {
	if items <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats.VerifiedResumes++
	s.RecordDecision(VerifiedResume)
	s.stats.VerifiedItems += uint64(items)
}

func (s *Store) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}
