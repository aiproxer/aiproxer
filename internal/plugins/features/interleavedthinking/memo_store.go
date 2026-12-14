package interleavedthinking

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/aiproxer/aiproxer/internal/plugins/features/interleavedthinking/state"
)

// Sentinel errors for the memo store contract.
var (
	// ErrMemoNotFound is returned when a memo reference does not exist under
	// the requested scope. Cross-scope access must surface this error so
	// session isolation is enforced by the store contract.
	ErrMemoNotFound = errors.New("interleavedthinking: memo not found")
	// ErrMemoTooLarge is returned when a put or update would store memo content
	// exceeding the configured byte limit.
	ErrMemoTooLarge = errors.New("interleavedthinking: memo too large")
	// ErrEmptyScope is returned when a mutating or lookup operation is called
	// with an empty scope. An empty scope cannot own a memo.
	ErrEmptyScope = errors.New("interleavedthinking: empty scope")
	// ErrEmptyMemoRef is returned when a mutating or lookup operation is called
	// with a memo reference whose key is empty. Lookup is keyed by ref.Key, so
	// an empty key cannot identify a memo.
	ErrEmptyMemoRef = errors.New("interleavedthinking: empty memo ref")
)

// Scope identifies the authoritative session or A-leg that owns a memo. Memos
type Scope string

// MemoRef aliases state.MemoRef for convenience.
type MemoRef = state.MemoRef

// MemoState aliases state.MemoState for convenience.
type MemoState = state.MemoState

// MemoStore is the bounded memo store contract keyed by memo reference under an
// authoritative scope.
type MemoStore interface {
	Put(ctx context.Context, scope Scope, st state.MemoState) (state.MemoRef, error)
	Get(ctx context.Context, scope Scope, ref state.MemoRef) (state.MemoState, bool, error)
	Update(ctx context.Context, scope Scope, ref state.MemoRef, st state.MemoState) (state.MemoRef, error)
	Delete(ctx context.Context, scope Scope, ref state.MemoRef) error
	LatestEntry(ctx context.Context, scope Scope) (state.MemoState, state.MemoRef, bool, error)
}

// maxMemosPerScope bounds retained memos per scope. Every finalized thinker
// turn Puts a new entry and only the newest refs are consulted afterwards,
// so older entries are unreachable retention; the small surplus keeps refs
// held by concurrent race arms valid across interleaved Puts.
const maxMemosPerScope = 8

// maxRetainedScopes bounds distinct scopes held by the store. Scopes whose
// sessions never return would otherwise retain their state for the store
// lifetime; Put evicts the least recently mutated scope (by Put or Update)
// past the bound. Evicted scopes read as misses, which callers already
// handle as "no memo".
const maxRetainedScopes = 1024

type memoEntry struct {
	state state.MemoState
	ref   state.MemoRef
}

// scopeState is all retained state for one scope: its mutation recency and
// its memos in Put order (oldest first, at most maxMemosPerScope).
type scopeState struct {
	seq     uint64
	entries []memoEntry
}

// InMemoryMemoStore is a process-local, bounded MemoStore keyed by scope and
// memo reference. It is safe for concurrent use.
type InMemoryMemoStore struct {
	mu       sync.Mutex
	maxBytes int
	nextKey  int64
	nextSeq  uint64
	byScope  map[Scope]*scopeState
}

var _ MemoStore = (*InMemoryMemoStore)(nil)

// NewMemoStore returns an in-memory memo store that rejects memo content larger
// than maxBytes. A non-positive maxBytes disables size enforcement.
func NewMemoStore(maxBytes int) *InMemoryMemoStore {
	return &InMemoryMemoStore{
		maxBytes: maxBytes,
		byScope:  make(map[Scope]*scopeState),
	}
}

func (s *InMemoryMemoStore) checkSize(body string) error {
	if s.maxBytes <= 0 {
		return nil
	}
	if len(body) > s.maxBytes {
		return fmt.Errorf("%w: %d > %d", ErrMemoTooLarge, len(body), s.maxBytes)
	}
	return nil
}

func (s *InMemoryMemoStore) touchScopeLocked(sc *scopeState) {
	s.nextSeq++
	sc.seq = s.nextSeq
}

func (s *InMemoryMemoStore) evictOldestScopeLocked() {
	var oldest Scope
	var oldestSeq uint64
	hasOldest := false
	for scope, sc := range s.byScope {
		if !hasOldest || sc.seq < oldestSeq {
			oldest, oldestSeq, hasOldest = scope, sc.seq, true
		}
	}
	if !hasOldest {
		return
	}
	delete(s.byScope, oldest)
}

func (s *InMemoryMemoStore) scopeLocked(scope Scope) *scopeState {
	if s.byScope == nil {
		s.byScope = make(map[Scope]*scopeState)
	}
	sc, ok := s.byScope[scope]
	if !ok {
		sc = &scopeState{}
		s.byScope[scope] = sc
	}
	return sc
}

func (s *InMemoryMemoStore) lookup(scope Scope, ref state.MemoRef) (*scopeState, *memoEntry, bool) {
	sc, ok := s.byScope[scope]
	if !ok {
		return nil, nil, false
	}
	for i := range sc.entries {
		if sc.entries[i].ref.Key == ref.Key {
			return sc, &sc.entries[i], true
		}
	}
	return sc, nil, false
}

func validateScopeRef(scope Scope, ref state.MemoRef) error {
	if scope == "" {
		return ErrEmptyScope
	}
	if ref.Key == "" {
		return ErrEmptyMemoRef
	}
	return nil
}

// Put stores a new memo under scope, allocates a new reference key with Version=1,
// and returns the allocated reference.
func (s *InMemoryMemoStore) Put(ctx context.Context, scope Scope, st state.MemoState) (state.MemoRef, error) {
	if err := ctx.Err(); err != nil {
		return state.MemoRef{}, err
	}
	if scope == "" {
		return state.MemoRef{}, ErrEmptyScope
	}
	if err := s.checkSize(st.Memo); err != nil {
		return state.MemoRef{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, present := s.byScope[scope]; !present {
		for len(s.byScope) >= maxRetainedScopes {
			before := len(s.byScope)
			s.evictOldestScopeLocked()
			if len(s.byScope) == before {
				break
			}
		}
	}
	s.nextKey++
	ref := state.MemoRef{Key: fmt.Sprintf("memo-%d", s.nextKey), Version: 1}
	sc := s.scopeLocked(scope)
	sc.entries = append(sc.entries, memoEntry{state: st, ref: ref})
	for len(sc.entries) > maxMemosPerScope {
		copy(sc.entries, sc.entries[1:])
		clear(sc.entries[len(sc.entries)-1:])
		sc.entries = sc.entries[:len(sc.entries)-1]
	}
	s.touchScopeLocked(sc)
	return ref, nil
}

// Get returns the memo state stored under scope for ref.Key.
func (s *InMemoryMemoStore) Get(ctx context.Context, scope Scope, ref state.MemoRef) (state.MemoState, bool, error) {
	if err := ctx.Err(); err != nil {
		return state.MemoState{}, false, err
	}
	if err := validateScopeRef(scope, ref); err != nil {
		return state.MemoState{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, e, ok := s.lookup(scope, ref)
	if !ok {
		return state.MemoState{}, false, nil
	}
	return e.state, true, nil
}

// Update replaces the memo state stored under scope for ref.Key, bumps Version,
// and returns the updated reference.
func (s *InMemoryMemoStore) Update(ctx context.Context, scope Scope, ref state.MemoRef, st state.MemoState) (state.MemoRef, error) {
	if err := ctx.Err(); err != nil {
		return state.MemoRef{}, err
	}
	if err := validateScopeRef(scope, ref); err != nil {
		return state.MemoRef{}, err
	}
	if err := s.checkSize(st.Memo); err != nil {
		return state.MemoRef{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sc, e, ok := s.lookup(scope, ref)
	if !ok {
		return state.MemoRef{}, ErrMemoNotFound
	}
	nextRef := state.MemoRef{Key: ref.Key, Version: e.ref.Version + 1}
	e.state = st
	e.ref = nextRef
	s.touchScopeLocked(sc)
	return nextRef, nil
}

// Delete removes the memo stored under scope for ref.Key.
func (s *InMemoryMemoStore) Delete(ctx context.Context, scope Scope, ref state.MemoRef) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateScopeRef(scope, ref); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sc, ok := s.byScope[scope]
	if !ok {
		return nil
	}
	for i := range sc.entries {
		if sc.entries[i].ref.Key != ref.Key {
			continue
		}
		copy(sc.entries[i:], sc.entries[i+1:])
		clear(sc.entries[len(sc.entries)-1:])
		sc.entries = sc.entries[:len(sc.entries)-1]
		break
	}
	if len(sc.entries) == 0 {
		delete(s.byScope, scope)
	}
	return nil
}

// LatestEntry returns the most recent memo state and reference stored under scope, if any.
func (s *InMemoryMemoStore) LatestEntry(ctx context.Context, scope Scope) (state.MemoState, state.MemoRef, bool, error) {
	if err := ctx.Err(); err != nil {
		return state.MemoState{}, state.MemoRef{}, false, err
	}
	if scope == "" {
		return state.MemoState{}, state.MemoRef{}, false, ErrEmptyScope
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sc, ok := s.byScope[scope]
	if !ok || len(sc.entries) == 0 {
		return state.MemoState{}, state.MemoRef{}, false, nil
	}
	latest := sc.entries[len(sc.entries)-1]
	return latest.state, latest.ref, true, nil
}

// Latest returns the most recent memo state and reference stored under scope, if any.
func (s *InMemoryMemoStore) Latest(ctx context.Context, scope Scope) (state.MemoState, bool, error) {
	st, _, ok, err := s.LatestEntry(ctx, scope)
	return st, ok, err
}
