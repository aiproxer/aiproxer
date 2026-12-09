package snapshotgen

import (
	"context"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

func (l *maxActiveLimiter) renewWrapped(ctx context.Context, in authority.LeaseRenew) (authority.LeaseDecision, error) {
	target := authority.LeaseRelease{RequestID: in.RequestID, LeaseID: in.LeaseID, SetID: in.SetID}
	reqID, slot := l.beginRenewal(target)
	var applied authority.LeaseDecision
	if slot != nil {
		defer func() { l.finishRenewal(reqID, slot, target, applied) }()
	}
	d, err := l.inner.RenewLease(ctx, in)
	if slot != nil && err == nil && d.Kind == authority.LeaseAllow && d.ValidateRenewalFor(in, l.desc) == nil {
		applied = d
	}
	return d, err
}

// Keep the occupancy through the old expiry until the pending store result is known.
func (l *maxActiveLimiter) beginRenewal(target authority.LeaseRelease) (string, *leaseSlot) {
	if target.LeaseID == "" && target.SetID == "" {
		return "", nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	reqID := strings.TrimSpace(target.RequestID)
	slot := l.active[reqID]
	if reqID == "" {
		for id, candidate := range l.active {
			if matchesRelease(id, candidate.LeaseDecision, target) {
				reqID, slot = id, candidate
				break
			}
		}
	}
	if slot == nil || !matchesRelease(reqID, slot.LeaseDecision, target) {
		return "", nil
	}
	if slot.renewals == 0 {
		slot.renewed = make(chan struct{})
	}
	slot.renewals++
	return reqID, slot
}

func (l *maxActiveLimiter) finishRenewal(reqID string, slot *leaseSlot, target authority.LeaseRelease, d authority.LeaseDecision) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active[reqID] != slot {
		return
	}
	if renewalStillLive(d, time.Now()) {
		slot.applyRenewal(target, d)
	}
	slot.renewals--
	if slot.renewals == 0 {
		close(slot.renewed)
		slot.renewed = nil
	}
}

func renewalStillLive(d authority.LeaseDecision, now time.Time) bool {
	if !d.ExpiresAt.After(now) {
		return false
	}
	for _, member := range d.Leases {
		if !member.ExpiresAt.After(now) {
			return false
		}
	}
	return true
}

func (s *leaseSlot) applyRenewal(target authority.LeaseRelease, d authority.LeaseDecision) {
	set := target.SetID != ""
	if set || target.LeaseID == s.LeaseID {
		applyRenewalTiming(&s.Generation, &s.ExpiresAt, d.Generation, d.ExpiresAt)
	}
	for i := range s.Leases {
		member := &s.Leases[i]
		if !set && target.LeaseID != member.LeaseID {
			continue
		}
		generation, expiry := d.Generation, d.ExpiresAt
		for _, updated := range d.Leases {
			if updated.LeaseID == member.LeaseID {
				expiry = updated.ExpiresAt
				if updated.Generation > 0 {
					generation = updated.Generation
				}
				break
			}
		}
		applyRenewalTiming(&member.Generation, &member.ExpiresAt, generation, expiry)
	}
}

func applyRenewalTiming(generation *int64, expiry *time.Time, nextGeneration int64, nextExpiry time.Time) {
	if nextGeneration > *generation || (nextGeneration == *generation && nextExpiry.After(*expiry)) {
		*generation, *expiry = nextGeneration, nextExpiry
	}
}
