package snapshotgen

import (
	"fmt"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
)

// PublishExecutable validates and publishes an executable generation.
// On validation failure the prior executable generation remains active (9.6).
func (p *Publisher) PublishExecutable(gen *ExecutableGeneration) (*ExecutableGeneration, error) {
	if p == nil {
		return nil, fmt.Errorf("snapshotgen: nil publisher")
	}
	if gen == nil {
		return nil, fmt.Errorf("snapshotgen: nil executable generation")
	}
	if err := gen.ValidateComplete(); err != nil {
		return p.CurrentExecutable(), err
	}
	if gen.PublishedAt.IsZero() {
		gen.PublishedAt = time.Now().UTC()
	}
	if gen.State == "" {
		gen.State = economics.SnapshotReady
	}

	p.retainedMu.Lock()
	gen.ID = p.seq.Add(1)
	p.executable.Store(gen)
	p.retainExecutableLocked(gen)
	p.pruneRetainedLocked(gen)
	meta := RuntimeGeneration{
		ID:          gen.ID,
		PublishedAt: gen.PublishedAt,
		State:       gen.State,
		Reason:      gen.Reason,
		Usage:       gen.Usage,
		Concurrency: gen.Concurrency,
		Rating:      gen.Rating,
	}
	if prior := p.active.Load(); prior != nil {
		if meta.Usage.Version == "" && meta.Usage.State == "" {
			meta.Usage = prior.Usage
		}
		if meta.Concurrency.Version == "" && meta.Concurrency.State == "" {
			meta.Concurrency = prior.Concurrency
		}
		if meta.Rating.Version == "" && meta.Rating.State == "" {
			meta.Rating = prior.Rating
		}
	}
	p.active.Store(&meta)
	p.retainedMu.Unlock()
	return gen, nil
}

// CurrentExecutable returns the active executable generation, if any.
func (p *Publisher) CurrentExecutable() *ExecutableGeneration {
	if p == nil {
		return nil
	}
	return p.executable.Load()
}

// AcquireCurrentExecutable returns the active executable generation with one
// live reference held. The reference keeps the generation resolvable by ID
// until the caller calls Release, even when a publication replaces it. Callers
// must Release the returned generation.
func (p *Publisher) AcquireCurrentExecutable() *ExecutableGeneration {
	if p == nil {
		return nil
	}
	p.retainedMu.RLock()
	defer p.retainedMu.RUnlock()
	gen := p.executable.Load()
	if gen == nil {
		return nil
	}
	gen.Retain()
	return gen
}

// LookupExecutable returns a retained generation by ID (in-flight / pending drain).
func (p *Publisher) LookupExecutable(id int64) *ExecutableGeneration {
	if p == nil || id <= 0 {
		return nil
	}
	p.retainedMu.RLock()
	defer p.retainedMu.RUnlock()
	return p.retained[id]
}

// UnresolvedProviderIDs aggregates pending provider IDs across retained generations.
func (p *Publisher) UnresolvedProviderIDs() []string {
	if p == nil {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	p.retainedMu.RLock()
	defer p.retainedMu.RUnlock()
	for _, gen := range p.retained {
		if gen == nil {
			continue
		}
		for _, id := range gen.PendingProviderIDs() {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

// retainExecutableLocked stores a published generation for lookup by ID.
// The caller must hold retainedMu for writing.
func (p *Publisher) retainExecutableLocked(gen *ExecutableGeneration) {
	if p == nil || gen == nil {
		return
	}
	if p.retained == nil {
		p.retained = make(map[int64]*ExecutableGeneration)
	}
	p.retained[gen.ID] = gen
}

// pruneRetainedLocked drops generations that can no longer receive work. The
// caller must hold retainedMu for writing; the write lock makes the eligibility
// check and deletion atomic with request binding and pending-work claims.
func (p *Publisher) pruneRetainedLocked(active *ExecutableGeneration) {
	for id, gen := range p.retained {
		if gen == nil {
			delete(p.retained, id)
			continue
		}
		if gen == active || gen.needsRetention() {
			continue
		}
		delete(p.retained, id)
	}
}

// CanRemoveProvider reports whether providerID may be removed across retained generations.
func (p *Publisher) CanRemoveProvider(providerID string) bool {
	if p == nil {
		return true
	}
	p.retainedMu.RLock()
	defer p.retainedMu.RUnlock()
	for _, gen := range p.retained {
		if gen == nil {
			continue
		}
		if !gen.CanRemoveProvider(providerID) {
			return false
		}
	}
	return true
}

// ClearPendingProvider clears a pending provider ref on the named generation.
func (p *Publisher) ClearPendingProvider(generationID int64, providerID string) {
	if p == nil {
		return
	}
	p.retainedMu.RLock()
	defer p.retainedMu.RUnlock()
	if gen := p.retained[generationID]; gen != nil {
		gen.ClearPendingProvider(providerID)
	}
}

// AddPendingWork registers WorkID-keyed pending ownership on the named generation.
func (p *Publisher) AddPendingWork(generationID int64, workID, providerID string) bool {
	if p == nil {
		return false
	}
	p.retainedMu.RLock()
	defer p.retainedMu.RUnlock()
	gen := p.retained[generationID]
	if gen == nil {
		return false
	}
	return gen.AddPendingWork(workID, providerID)
}

// ClearPendingWork clears WorkID-keyed pending ownership on the named generation.
func (p *Publisher) ClearPendingWork(generationID int64, workID string) {
	if p == nil {
		return
	}
	p.retainedMu.RLock()
	defer p.retainedMu.RUnlock()
	if gen := p.retained[generationID]; gen != nil {
		gen.ClearPendingWork(workID)
	}
}
