package snapshotgen

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

// maxActiveLimiter enforces MaxActiveRequests for one executable generation.
//
// The limiter is the generation's admission budget, so its mutex guards only
// the budget arithmetic: the committed occupancies plus the reservations of
// admissions currently inside the wrapped store. The store call itself runs
// outside the mutex, so one request's store latency never queues unrelated
// admissions of the same generation behind it.
type maxActiveLimiter struct {
	limit int
	inner authority.ConcurrencyProvider
	desc  authority.ProviderDescriptor

	mu       sync.Mutex
	active   map[string]*leaseSlot
	reserved map[string]chan struct{}
	// A releasing ID is unavailable for reuse, but doesn't consume capacity.
	releasing map[string]chan struct{}
	seq       atomic.Int64
}

type leaseSlot struct {
	authority.LeaseDecision
	renewals int
	renewed  chan struct{}
}

func (s *leaseSlot) expiry() time.Time {
	expiry := s.ExpiresAt
	if s.SetID == "" {
		for _, member := range s.Leases {
			if member.ExpiresAt.After(expiry) {
				expiry = member.ExpiresAt
			}
		}
	}
	return expiry
}

func newMaxActiveLimiter(limit int, inner authority.ConcurrencyProvider, desc authority.ProviderDescriptor) *maxActiveLimiter {
	if limit <= 0 {
		return nil
	}
	if desc.ID == "" {
		desc.ID = "generation-concurrency"
		desc.Kind = authority.ProviderKindAuthority
		desc.Postures = []authority.StagePosture{{
			Stage:           authority.StageLeaseAdmit,
			Strength:        authority.StrengthRequired,
			FailureBehavior: authority.FailureFailClosed,
		}}
	}
	return &maxActiveLimiter{
		limit:     limit,
		inner:     inner,
		desc:      desc,
		active:    make(map[string]*leaseSlot),
		reserved:  make(map[string]chan struct{}),
		releasing: make(map[string]chan struct{}),
	}
}

func (l *maxActiveLimiter) AdmitLease(ctx context.Context, in authority.LeaseAdmission) (authority.LeaseDecision, error) {
	if l == nil {
		return authority.LeaseDecision{}, fmt.Errorf("snapshotgen: nil max-active limiter")
	}
	reqID := strings.TrimSpace(in.RequestID)
	if reqID == "" {
		return authority.LeaseDecision{}, fmt.Errorf("snapshotgen: empty request id")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return authority.LeaseDecision{}, err
		}
		now := time.Now().UTC()
		l.mu.Lock()
		l.reapLocked(now)
		pending := l.reserved[reqID]
		if pending == nil {
			pending = l.releasing[reqID]
		}
		if slot := l.active[reqID]; slot != nil {
			if slot.expiry().After(now) {
				decision := cloneLeaseDecision(slot.LeaseDecision)
				decision.RemainingSlots = l.limit - l.usedLocked()
				l.mu.Unlock()
				return decision, nil
			}
			pending = slot.renewed
		}
		if pending != nil {
			l.mu.Unlock()
			select {
			case <-pending:
				continue
			case <-ctx.Done():
				return authority.LeaseDecision{}, ctx.Err()
			}
		}
		if l.usedLocked() >= l.limit {
			l.mu.Unlock()
			return authority.LeaseDecision{
				Kind:           authority.LeaseDeny,
				RemainingSlots: 0,
				Readiness:      authority.ReadinessReady,
			}, nil
		}
		pending = make(chan struct{})
		l.reserved[reqID] = pending
		l.mu.Unlock()
		return l.admitReserved(ctx, in, reqID, pending, now)
	}
}

func (l *maxActiveLimiter) admitReserved(ctx context.Context, in authority.LeaseAdmission, reqID string, pending chan struct{}, now time.Time) (authority.LeaseDecision, error) {
	defer l.finishOperation(l.reserved, reqID, pending)
	if err := ctx.Err(); err != nil {
		return authority.LeaseDecision{}, err
	}

	ld := authority.LeaseDecision{Kind: authority.LeaseAllow}
	if l.inner != nil {
		var err error
		ld, err = l.inner.AdmitLease(ctx, in)
		if err != nil || ld.Kind == authority.LeaseDeny {
			return ld, err
		}
	}
	ttl := in.TTL
	if ttl <= 0 {
		ttl = time.Minute
	}
	if ld.LeaseID == "" {
		ld.LeaseID = fmt.Sprintf("gen-lease-%d", l.seq.Add(1))
	}
	if ld.Generation == 0 {
		ld.Generation = 1
	}
	if ld.ExpiresAt.IsZero() {
		ld.ExpiresAt = now.Add(ttl)
	}
	if ld.TTL <= 0 {
		ld.TTL = ttl
	}
	if ld.RenewBefore <= 0 {
		ld.RenewBefore = ttl / 3
	}
	if ld.FailureBehavior == "" {
		ld.FailureBehavior = authority.FailureFailClosed
	}

	slot := cloneLeaseDecision(ld)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active[reqID] = &leaseSlot{LeaseDecision: slot}
	clearOperationLocked(l.reserved, reqID, pending)
	ld.RemainingSlots = l.limit - l.usedLocked()
	return ld, nil
}

// usedLocked counts the generation's occupied slots: the committed occupancies
// plus the admissions currently inside the store. The caller holds the mutex.
func (l *maxActiveLimiter) usedLocked() int {
	return len(l.active) + len(l.reserved)
}

func cloneLeaseDecision(d authority.LeaseDecision) authority.LeaseDecision {
	d.Leases = slices.Clone(d.Leases)
	d.Evidence.Attrs = maps.Clone(d.Evidence.Attrs)
	d.Evidence.EvidenceRefs = slices.Clone(d.Evidence.EvidenceRefs)
	if ref := d.Evidence.QuotaPolicyRef; ref != nil {
		copyRef := *ref
		d.Evidence.QuotaPolicyRef = &copyRef
	}
	return d
}

func (l *maxActiveLimiter) finishOperation(operations map[string]chan struct{}, reqID string, pending chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	clearOperationLocked(operations, reqID, pending)
}

// Only the operation still recorded for reqID can wake its waiters.
func clearOperationLocked(operations map[string]chan struct{}, reqID string, pending chan struct{}) {
	if operations[reqID] == pending {
		delete(operations, reqID)
		close(pending)
	}
}

func (l *maxActiveLimiter) RenewLease(ctx context.Context, in authority.LeaseRenew) (authority.LeaseDecision, error) {
	if l == nil {
		return authority.LeaseDecision{}, fmt.Errorf("snapshotgen: nil max-active limiter")
	}
	if l.inner != nil {
		return l.renewWrapped(ctx, in)
	}
	ttl := in.TTL
	if ttl <= 0 {
		ttl = time.Minute
	}
	now := time.Now().UTC()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, slot := range l.active {
		if slot.LeaseID != in.LeaseID {
			continue
		}
		if in.ExpectedGeneration != 0 && slot.Generation != in.ExpectedGeneration {
			return authority.LeaseDecision{Kind: authority.LeaseDeny}, nil
		}
		slot.Generation++
		slot.ExpiresAt = now.Add(ttl)
		slot.TTL = ttl
		slot.RenewBefore = ttl / 3
		decision := slot.LeaseDecision
		decision.RemainingSlots = l.limit - l.usedLocked()
		return decision, nil
	}
	return authority.LeaseDecision{Kind: authority.LeaseDeny}, nil
}

func (l *maxActiveLimiter) ReleaseLease(ctx context.Context, in authority.LeaseRelease) error {
	if l == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var releaseID string
	var done chan struct{}
	l.mu.Lock()
	for reqID, slot := range l.active {
		if !matchesRelease(reqID, slot.LeaseDecision, in) {
			continue
		}
		delete(l.active, reqID)
		if slot.renewed != nil {
			close(slot.renewed)
		}
		if l.inner != nil {
			releaseID, done = reqID, make(chan struct{})
			l.releasing[reqID] = done
		}
		break
	}
	l.mu.Unlock()
	if done != nil {
		defer l.finishOperation(l.releasing, releaseID, done)
	}
	if l.inner != nil {
		return l.inner.ReleaseLease(ctx, in)
	}
	return nil
}

func matchesRelease(reqID string, slot authority.LeaseDecision, in authority.LeaseRelease) bool {
	if in.RequestID != "" && strings.TrimSpace(in.RequestID) != reqID {
		return false
	}
	if in.SetID != "" {
		return slot.SetID == in.SetID
	}
	if in.LeaseID != "" {
		return slot.LeaseID == in.LeaseID || slices.ContainsFunc(slot.Leases, func(lease authority.LeaseOccupancy) bool {
			return lease.LeaseID == in.LeaseID
		})
	}
	return in.RequestID != ""
}

func (l *maxActiveLimiter) QueryLeases(ctx context.Context, q authority.LeaseQuery) (authority.LeasePage, error) {
	if l != nil && l.inner != nil {
		return l.inner.QueryLeases(ctx, q)
	}
	return authority.LeasePage{}, nil
}

func (l *maxActiveLimiter) reapLocked(now time.Time) {
	for reqID, slot := range l.active {
		if slot.renewals == 0 && !slot.expiry().After(now) {
			delete(l.active, reqID)
		}
	}
}
