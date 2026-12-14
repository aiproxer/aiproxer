package leasestore

import (
	"iter"
	"maps"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/domain"
)

type (
	leaseBucket    struct{ store, rule, dimension string }
	leaseSetBucket struct{ store, id string }
	leaseKeys      map[string]struct{}
)

func (s *MemoryStore) replaceLeaseLocked(key string, lease domain.Lease) {
	s.replaceLeaseLockedWithKey(key, lease, "")
}

func (s *MemoryStore) replaceLeaseLockedWithKey(key string, lease domain.Lease, dimension string) {
	state := s.state
	previous, exists := state.leases[key]
	state.leases[key] = lease
	if state.legacy {
		return
	}
	store, suffix, separated := strings.Cut(key, "\x00")
	// A multi-separator key can belong to more than one legacy store prefix.
	if !separated || strings.ContainsRune(suffix, '\x00') {
		state.legacy = true
		state.buckets, state.sets, state.expiry, state.capacity = nil, nil, nil, nil
		return
	}
	if dimension == "" {
		dimension = string(lease.Dimensions.Key())
	}
	bucket := leaseBucket{store: store, rule: lease.RuleID, dimension: dimension}
	var oldBucket leaseBucket
	if exists {
		oldBucket = leaseBucket{store: store, rule: previous.RuleID, dimension: string(previous.Dimensions.Key())}
	}
	state.replaceExpiryLocked(oldBucket, bucket, key, previous, lease)
	state.replaceCapacityLocked(oldBucket, bucket, key, previous, lease, exists)
	if !exists || oldBucket != bucket {
		if exists {
			removeLeaseKey(state.buckets, oldBucket, key)
		}
		addLeaseKey(state.buckets, bucket, key)
	}
	if !exists || previous.SetID != lease.SetID {
		if exists && previous.SetID != "" {
			removeLeaseKey(state.sets, leaseSetBucket{store: store, id: previous.SetID}, key)
		}
		if lease.SetID != "" {
			addLeaseKey(state.sets, leaseSetBucket{store: store, id: lease.SetID}, key)
		}
	}
}

func addLeaseKey[K comparable](index map[K]leaseKeys, bucket K, key string) {
	keys := index[bucket]
	if keys == nil {
		keys = make(leaseKeys)
		index[bucket] = keys
	}
	keys[key] = struct{}{}
}

func removeLeaseKey[K comparable](index map[K]leaseKeys, bucket K, key string) {
	keys := index[bucket]
	delete(keys, key)
	if len(keys) == 0 {
		delete(index, bucket)
	}
}

func (s *MemoryStore) capacityRowsLocked(ruleID, dimension string) iter.Seq2[string, domain.Lease] {
	if s.state.legacy {
		return maps.All(s.state.leases)
	}
	keys := s.state.buckets[leaseBucket{store: s.cfg.StoreID, rule: ruleID, dimension: dimension}]
	return s.rowsForKeysLocked(keys)
}

func (s *MemoryStore) rowsForKeysLocked(keys leaseKeys) iter.Seq2[string, domain.Lease] {
	return func(yield func(string, domain.Lease) bool) {
		for key := range keys {
			if !yield(key, s.state.leases[key]) {
				return
			}
		}
	}
}

// Malformed sets can derive their header or equal-rule order from map traversal.
func ambiguousSet(set *domain.LeaseSet) bool {
	for i, member := range set.Members {
		if i > 0 && set.Members[i-1].RuleID == member.RuleID {
			return true
		}
		if set.RequestID != member.LogicalID || set.Generation != member.SetGeneration || set.State != member.SetState ||
			set.AcquiredAt != member.AcquiredAt || set.RenewedAt != member.RenewedAt || set.ExpiresAt != member.ExpiresAt {
			return true
		}
	}
	return false
}
