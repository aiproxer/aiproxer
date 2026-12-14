package memorystore

import (
	"context"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
)

type Store struct {
	mu       sync.RWMutex
	bindings map[affinity.Key]affinity.Binding
}

func New() *Store {
	return &Store{bindings: map[affinity.Key]affinity.Binding{}}
}

func (s *Store) Get(ctx context.Context, key affinity.Key) (affinity.Binding, bool, error) {
	if err := ctx.Err(); err != nil {
		return affinity.Binding{}, false, err
	}
	if s == nil || !key.Valid() {
		return affinity.Binding{}, false, nil
	}
	// Retention is bounded by entry count (see Len/EvictOldest callers), not
	// by UpdatedAt expiry: UpdatedAt is stamped by the caller's clock, which
	// embedders and tests legitimately fake, so comparing it to the local
	// wall clock would expire live bindings.
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.bindings[key]
	return b, ok, nil
}

func (s *Store) Set(ctx context.Context, binding affinity.Binding) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || !binding.Key.Valid() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bindings == nil {
		s.bindings = map[affinity.Key]affinity.Binding{}
	}
	s.bindings[binding.Key] = binding
	return nil
}

func (s *Store) Delete(ctx context.Context, key affinity.Key) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || !key.Valid() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.bindings, key)
	return nil
}

// Len reports the number of retained bindings.
func (s *Store) Len() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.bindings)
}

// EvictOldest removes and returns the binding with the oldest UpdatedAt,
// breaking ties by key so eviction is deterministic. It reports false when
// the store is empty. Callers bounding the store use it to drop the least
// recently refreshed bindings first.
func (s *Store) EvictOldest() (affinity.Key, bool) {
	if s == nil {
		return affinity.Key{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var oldestKey affinity.Key
	var oldest affinity.Binding
	found := false
	for key, b := range s.bindings {
		if !found || bindingBefore(b, oldest) {
			oldestKey, oldest, found = key, b, true
		}
	}
	if !found {
		return affinity.Key{}, false
	}
	delete(s.bindings, oldestKey)
	return oldestKey, true
}

func bindingBefore(a, b affinity.Binding) bool {
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return a.UpdatedAt.Before(b.UpdatedAt)
	}
	if a.Key.Scope != b.Key.Scope {
		return a.Key.Scope < b.Key.Scope
	}
	return a.Key.ID < b.Key.ID
}

var _ affinity.Store = (*Store)(nil)
