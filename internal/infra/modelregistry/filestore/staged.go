package filestore

import (
	"context"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/modelregistry"
)

// Staged reads the last published snapshot and buffers writes until publication.
type Staged struct {
	store   *Store
	mu      sync.Mutex
	ready   chan struct{}
	live    bool
	pending *modelregistry.Snapshot
}

func NewStaged(path string, authority *WriteAuthority) *Staged {
	store := New(path)
	store.authority = authority
	return &Staged{store: store, ready: make(chan struct{})}
}

func (s *Staged) Load(ctx context.Context) (modelregistry.Snapshot, error) {
	return s.store.Load(ctx)
}

func (s *Staged) Save(ctx context.Context, snapshot modelregistry.Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.live {
		s.pending = &snapshot
		return nil
	}
	return s.store.Save(ctx, snapshot)
}

// Publish transfers commit authority and flushes the most recent staged write.
func (s *Staged) Publish(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.live {
		return nil
	}
	defer close(s.ready)
	s.live = true
	if a := s.store.authority; a != nil {
		a.Publish(s.store)
	}
	pending := s.pending
	s.pending = nil
	if pending == nil {
		return nil
	}
	return s.store.Save(ctx, *pending)
}

// AwaitPublication waits until the initial cache write has settled.
func (s *Staged) AwaitPublication(ctx context.Context) bool {
	select {
	case <-s.ready:
		return true
	case <-ctx.Done():
		return false
	}
}
