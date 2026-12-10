package runtimehost

import (
	"context"
	"errors"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

// PublicationOutcome distinguishes durable rejection from a lost acknowledgement.
type PublicationOutcome uint8

const (
	PublicationUnknown PublicationOutcome = iota
	PublicationCommitted
	PublicationRolledBack
)

// PublicationRequest identifies one immutable candidate. Accept must retain its
// durable operation receipt until resolution; retries must never mint another ID.
type PublicationRequest struct {
	OperationID string
	Plane       PublishedRequestPlane
}

// PublicationReceipt carries an infallible local projection swap and optional
// completion diagnostics. Commit runs under Manager.mu and returns the release
// of any projection guard, held through the active swap. Neither may do I/O.
// AfterCommit runs outside publication exclusion; it cannot reject the swap.
// A committed outcome remains committed even when accompanied by an error.
type PublicationReceipt struct {
	Outcome     PublicationOutcome
	Commit      func(PublishedRequestPlane) func()
	AfterCommit func()
}

// PublicationAcceptance is startup-fixed and borrowed by Manager. Accept and
// Resolve run outside lifecycle mutexes. Resolve must join the original write
// before reporting rollback: an absent receipt during an in-flight write is unknown.
// The adapter owns inventory/writer fences and preserves durable receipts across
// terminal local cleanup and reboot. Manager never replays Accept.
type PublicationAcceptance interface {
	Accept(context.Context, PublicationRequest) (PublicationReceipt, error)
	Resolve(context.Context, string) (PublicationReceipt, error)
}

var (
	ErrPublicationUnknown     = errors.New("runtimehost: publication acceptance unknown")
	ErrPublicationUnavailable = errors.New("runtimehost: publication acceptance unavailable")
)

type publicationReservation struct {
	request   PublicationRequest
	candidate *Generation
	finish    func(PublicationOutcome)
	ready     chan struct{}
	resume    func(PublicationOutcome)
}

// handoff publishes the attempt-lease continuation, which schedules coordinator work
// without joining compilation. Direct publication has no attempt lease to transfer.
func (p *publicationReservation) handoff(resume func(PublicationOutcome)) {
	p.resume = resume
	close(p.ready)
}

// PendingPublication enumerates the sole owned acceptance, including an Accept
// still in flight. Resolving waits for Accept and its source/attempt handoff.
func (m *Manager) PendingPublication() (PublicationRequest, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending == nil {
		return PublicationRequest{}, false
	}
	return m.pending.request, true
}

func (m *Manager) settlePublication(p *publicationReservation, receipt PublicationReceipt) (*publishPostSwap, error) {
	defer func() {
		if p.finish != nil {
			p.finish(receipt.Outcome)
		}
		m.mu.Lock()
		m.pending = nil
		m.mu.Unlock()
		m.publicationGate.Release(1)
	}()
	if receipt.Outcome != PublicationCommitted {
		p.candidate.word.Store(packLease(GenPrepared, 0))
		return nil, m.discardCandidate(p.candidate)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	prior := m.active.Load()
	var prevID int64
	if prior != nil {
		prevID = prior.ID()
	}
	publishedAt := time.Now().UTC()
	if m.clock != nil {
		publishedAt = m.clock.Now()
	}
	if receipt.Commit != nil {
		if release := receipt.Commit(p.request.Plane); release != nil {
			defer release()
		}
	}
	p.candidate.commitReserved(m.nextID.Add(1), prevID, m.instanceID, publishedAt)
	m.active.Store(p.candidate)
	if prior != nil {
		prior.markRetiring()
		m.retained = append(m.retained, prior)
	}
	return &publishPostSwap{manager: m, prior: prior, candidate: p.candidate, afterCommit: receipt.AfterCommit}, nil
}

// ResolvePublication performs one outcome read, never another acceptance. It is
// callable by the later process-owned worker; Manager starts no resolver worker.
func (m *Manager) ResolvePublication(ctx context.Context) error {
	return m.resolvePublication(ctx, false)
}

// ClosePendingPublication joins Accept/resolution and drops only process-local
// owners after shutdown. The borrowed adapter must retain the durable receipt
// for next boot. It must not be used as evidence of durable rollback.
func (m *Manager) ClosePendingPublication(ctx context.Context) error {
	if !m.ShuttingDown() {
		return ErrIllegalTransition
	}
	return m.resolvePublication(ctx, true)
}

func (m *Manager) resolvePublication(ctx context.Context, terminal bool) error {
	if err := m.resolutionGate.Acquire(ctx, 1); err != nil {
		return err
	}
	defer m.resolutionGate.Release(1)
	m.mu.Lock()
	p := m.pending
	m.mu.Unlock()
	if p == nil {
		return nil
	}
	select {
	case <-p.ready:
	case <-ctx.Done():
		return ctx.Err()
	}
	m.mu.Lock()
	current := m.pending == p
	m.mu.Unlock()
	if !current {
		return nil
	}
	receipt := PublicationReceipt{Outcome: PublicationUnknown}
	var err error
	if !terminal {
		err = safety.Call(safety.BoundaryWorker, "publication_resolution", func() error {
			var resolveErr error
			receipt, resolveErr = m.acceptance.Resolve(ctx, p.request.OperationID)
			return resolveErr
		})
		if receipt.Outcome != PublicationCommitted && receipt.Outcome != PublicationRolledBack {
			return errors.Join(ErrPublicationUnknown, err)
		}
	}
	post, cleanupErr := m.settlePublication(p, receipt)
	post.run()
	if p.resume != nil {
		p.resume(receipt.Outcome)
	}
	if receipt.Outcome == PublicationRolledBack {
		return errors.Join(ErrPublicationUnavailable, err, cleanupErr)
	}
	return cleanupErr
}
