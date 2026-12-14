package reasoningpreservation

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type SessionPartition struct {
	opaque string
}

func NewSessionPartition(opaque string) SessionPartition {
	return SessionPartition{opaque: opaque}
}

func (p SessionPartition) String() string {
	return ""
}

func (p SessionPartition) key() string {
	return p.opaque
}

type EvictionSummary struct {
	EvictedTurns int
	EvictedBytes int
	ExpiredTurns int
	ExpiredBytes int
}

type TurnStore interface {
	Append(context.Context, SessionPartition, TurnArtifact) (EvictionSummary, error)
	Snapshot(context.Context, SessionPartition) ([]TurnArtifact, error)
	Delete(context.Context, SessionPartition, ...string) error
}

type StoreOptions struct {
	TTL                      time.Duration
	MaxTurnsPerSession       int
	MaxReasoningBytesPerTurn int
	MaxSessionBytes          int
	Now                      func() time.Time
	CompressionLimits        CompressionLimits
}

// maxRetainedSessions bounds distinct sessions held by the memory store.
// TTL expiry is lazy per session, so sessions that never return would
// otherwise retain their turns (and compression state) for the store
// lifetime; Append sweeps expired sessions past the bound and then evicts
// the least recently active ones.
const maxRetainedSessions = 1024

// sessionState is all retained state for one session: its turns and their
// optional compression state with the per-session budget counters. A
// session is removed from the store when both turns and compression state
// are gone.
type sessionState struct {
	turns          []TurnArtifact
	comp           map[string]*compressionEntry
	pending        int
	surrogateBytes int
}

type memoryTurnStore struct {
	opts StoreOptions
	mu   sync.Mutex

	sessions            map[string]*sessionState
	totalPending        int
	totalSurrogateBytes int
	reservationSeq      uint64
}

func NewMemoryTurnStore(opts StoreOptions) (TurnStore, error) {
	if opts.TTL <= 0 || opts.MaxTurnsPerSession <= 0 || opts.MaxReasoningBytesPerTurn <= 0 || opts.MaxSessionBytes <= 0 {
		return nil, fmt.Errorf("%s: invalid store options", ID)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.CompressionLimits.MaxPendingPerSession < 0 || opts.CompressionLimits.MaxPendingTotal < 0 || opts.CompressionLimits.MaxSurrogateBytesPerTurn < 0 || opts.CompressionLimits.MaxSurrogateBytesPerSession < 0 || opts.CompressionLimits.MaxSurrogateBytesTotal < 0 {
		return nil, fmt.Errorf("%s: invalid compression limits", ID)
	}
	return &memoryTurnStore{
		opts:     opts,
		sessions: make(map[string]*sessionState),
	}, nil
}

func (s *memoryTurnStore) ensureSessionLocked(key string) *sessionState {
	if s.sessions == nil {
		s.sessions = make(map[string]*sessionState)
	}
	sess, ok := s.sessions[key]
	if !ok {
		sess = &sessionState{}
		s.sessions[key] = sess
	}
	return sess
}

func (s *memoryTurnStore) maybeDeleteSessionLocked(key string) {
	sess, ok := s.sessions[key]
	if ok && len(sess.turns) == 0 && len(sess.comp) == 0 {
		delete(s.sessions, key)
	}
}

// deleteSessionLocked drops a whole session, accounting its turns as
// evicted and clearing every compression entry. Caller holds s.mu.
func (s *memoryTurnStore) deleteSessionLocked(key string, sum EvictionSummary) EvictionSummary {
	sess, ok := s.sessions[key]
	if !ok {
		return sum
	}
	for i := range sess.turns {
		sum.EvictedTurns++
		sum.EvictedBytes += max(0, sess.turns[i].ReasoningBytes)
		clearArtifact(&sess.turns[i])
	}
	for id := range sess.comp {
		s.clearOptionalLocked(key, id)
	}
	delete(s.sessions, key)
	return sum
}

func (s *memoryTurnStore) Append(ctx context.Context, partition SessionPartition, artifact TurnArtifact) (EvictionSummary, error) {
	if err := ctx.Err(); err != nil {
		return EvictionSummary{}, err
	}
	var sum EvictionSummary
	s.mu.Lock()
	defer s.mu.Unlock()

	key := partition.key()
	now := s.opts.Now()
	sum = s.expireLocked(key, now, sum)
	if artifact.ReasoningBytes > s.opts.MaxReasoningBytesPerTurn || artifact.ReasoningBytes > s.opts.MaxSessionBytes {
		sum.EvictedTurns++
		sum.EvictedBytes += max(0, artifact.ReasoningBytes)
		return sum, nil
	}
	if _, present := s.sessions[key]; !present && len(s.sessions) >= maxRetainedSessions {
		sum = s.sweepSessionsLocked(now, sum, maxRetainedSessions-1)
	} else if len(s.sessions) > maxRetainedSessions {
		sum = s.sweepSessionsLocked(now, sum, maxRetainedSessions)
	}

	copied := cloneArtifact(artifact)
	if copied.CreatedAt.IsZero() {
		copied.CreatedAt = now
	}

	sess := s.sessions[key]
	var list []TurnArtifact
	if sess != nil {
		list = sess.turns
	}
	for len(list) >= s.opts.MaxTurnsPerSession {
		var evicted TurnArtifact
		evicted, list = list[0], list[1:]
		sum.EvictedTurns++
		sum.EvictedBytes += max(0, evicted.ReasoningBytes)
		s.clearOptionalLocked(key, evicted.ID)
		clearArtifact(&evicted)
	}
	sessionBytes := sessionBytesOf(list)
	for sessionBytes+copied.ReasoningBytes > s.opts.MaxSessionBytes && len(list) > 0 {
		var evicted TurnArtifact
		evicted, list = list[0], list[1:]
		sum.EvictedTurns++
		sum.EvictedBytes += max(0, evicted.ReasoningBytes)
		sessionBytes -= max(0, evicted.ReasoningBytes)
		s.clearOptionalLocked(key, evicted.ID)
		clearArtifact(&evicted)
	}
	if sess == nil {
		sess = s.ensureSessionLocked(key)
	}
	if sessionBytes+copied.ReasoningBytes > s.opts.MaxSessionBytes {
		sum.EvictedTurns++
		sum.EvictedBytes += max(0, copied.ReasoningBytes)
		clearArtifact(&copied)
		sess.turns = list
		if len(list) == 0 {
			sum = s.deleteSessionLocked(key, sum)
		}
		return sum, nil
	}
	sess.turns = append(list, copied)
	return sum, nil
}

// sweepSessionsLocked expires every session, then evicts least recently
// active sessions until at most limit sessions remain. Caller holds s.mu.
func (s *memoryTurnStore) sweepSessionsLocked(now time.Time, sum EvictionSummary, limit int) EvictionSummary {
	for key := range s.sessions {
		sum = s.expireLocked(key, now, sum)
	}
	for len(s.sessions) > limit {
		var oldestKey string
		var oldestAt time.Time
		hasOldest := false
		for key, sess := range s.sessions {
			var at time.Time
			if len(sess.turns) > 0 {
				at = sess.turns[len(sess.turns)-1].CreatedAt
			}
			if !hasOldest || at.Before(oldestAt) {
				oldestKey, oldestAt, hasOldest = key, at, true
			}
		}
		if !hasOldest {
			return sum
		}
		sum = s.deleteSessionLocked(oldestKey, sum)
	}
	return sum
}

func (s *memoryTurnStore) Snapshot(ctx context.Context, partition SessionPartition) ([]TurnArtifact, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := partition.key()
	_ = s.expireLocked(key, s.opts.Now(), EvictionSummary{})
	var list []TurnArtifact
	if sess := s.sessions[key]; sess != nil {
		list = sess.turns
	}
	out := make([]TurnArtifact, len(list))
	for i := range list {
		out[i] = cloneArtifact(list[i])
	}
	return out, nil
}

func (s *memoryTurnStore) Delete(ctx context.Context, partition SessionPartition, ids ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	want := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		want[id] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := partition.key()
	sess := s.sessions[key]
	if sess == nil || len(sess.turns) == 0 {
		return nil
	}
	list := sess.turns
	kept := list[:0]
	for i := range list {
		if _, drop := want[list[i].ID]; drop {
			s.clearOptionalLocked(key, list[i].ID)
			clearArtifact(&list[i])
			continue
		}
		kept = append(kept, list[i])
	}
	if len(kept) == 0 {
		for id := range sess.comp {
			s.clearOptionalLocked(key, id)
		}
		delete(s.sessions, key)
		return nil
	}
	sess.turns = kept
	return nil
}

func (s *memoryTurnStore) expireLocked(key string, now time.Time, sum EvictionSummary) EvictionSummary {
	sess := s.sessions[key]
	if sess == nil || len(sess.turns) == 0 {
		return sum
	}
	list := sess.turns
	kept := list[:0]
	for i := range list {
		if now.Sub(list[i].CreatedAt) >= s.opts.TTL {
			sum.ExpiredTurns++
			sum.ExpiredBytes += max(0, list[i].ReasoningBytes)
			s.clearOptionalLocked(key, list[i].ID)
			clearArtifact(&list[i])
			continue
		}
		kept = append(kept, list[i])
	}
	if len(kept) == 0 {
		for id := range sess.comp {
			s.clearOptionalLocked(key, id)
		}
		delete(s.sessions, key)
		return sum
	}
	sess.turns = kept
	return sum
}

func (s *memoryTurnStore) clearOptionalLocked(sessionKey, artifactID string) {
	sess, ok := s.sessions[sessionKey]
	if !ok {
		return
	}
	entry, ok := sess.comp[artifactID]
	if !ok {
		return
	}
	if entry.pending != nil {
		if sess.pending > 0 {
			sess.pending--
		}
		if s.totalPending > 0 {
			s.totalPending--
		}
	}
	if entry.surrogate != nil {
		b := entry.surrogate.Bytes
		if sess.surrogateBytes >= b {
			sess.surrogateBytes -= b
		} else {
			sess.surrogateBytes = 0
		}
		if s.totalSurrogateBytes >= b {
			s.totalSurrogateBytes -= b
		} else {
			s.totalSurrogateBytes = 0
		}
	}
	delete(sess.comp, artifactID)
	s.maybeDeleteSessionLocked(sessionKey)
}

func sessionBytesOf(list []TurnArtifact) int {
	n := 0
	for i := range list {
		n += max(0, list[i].ReasoningBytes)
	}
	return n
}

func clearArtifact(a *TurnArtifact) {
	if a == nil {
		return
	}
	a.Anchor = [32]byte{}
	a.SourceBackend = ""
	a.SourceModel = ""
	for i := range a.Reasoning {
		if a.Reasoning[i].Part.Reasoning != nil {
			a.Reasoning[i].Part.Reasoning.Text = ""
			a.Reasoning[i].Part.Reasoning.Signature = ""
			a.Reasoning[i].Part.Reasoning.Opaque = nil
			a.Reasoning[i].Part.Reasoning = nil
		}
		a.Reasoning[i].Part = aipapi.Part{}
	}
	a.Reasoning = nil
	a.ReasoningBytes = 0
}

func cloneArtifact(in TurnArtifact) TurnArtifact {
	out := in
	if len(in.Reasoning) > 0 {
		out.Reasoning = make([]PlacedReasoning, len(in.Reasoning))
		for i := range in.Reasoning {
			out.Reasoning[i] = PlacedReasoning{
				BeforeNonReasoningPart: in.Reasoning[i].BeforeNonReasoningPart,
				Part:                   clonePart(in.Reasoning[i].Part),
			}
		}
	}
	return out
}

func cloneArtifacts(in []TurnArtifact) []TurnArtifact {
	if len(in) == 0 {
		return nil
	}
	out := make([]TurnArtifact, len(in))
	for i := range in {
		out[i] = cloneArtifact(in[i])
	}
	return out
}
