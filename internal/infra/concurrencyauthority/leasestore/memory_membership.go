package leasestore

import (
	"iter"
	"maps"
	"strings"
	"time"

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
	state.noteLeaseReplacementLocked(key, previous, exists, lease)
	if state.legacy {
		state.syncSetRetentionLocked(key, previous, exists, lease)
		return
	}
	store, suffix, separated := strings.Cut(key, "\x00")
	// A multi-separator key can belong to more than one legacy store prefix.
	if !separated || strings.ContainsRune(suffix, '\x00') {
		state.legacy = true
		state.buckets, state.sets, state.expiry, state.capacity = nil, nil, nil, nil
		state.syncSetRetentionLocked(key, previous, exists, lease)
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
	state.syncSetRetentionLocked(key, previous, exists, lease)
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

// maxRetainedTerminalLeases bounds how many released/expired lease rows the
// memory store keeps as tombstones. Recent tombstones preserve observable
// semantics (idempotent release result, renew-after-release error class,
// query visibility of released leases); older ones are evicted whole, after
// which operations on them observe the same outcomes as an unknown lease.
const maxRetainedTerminalLeases = 1024

func isTerminalLease(lease domain.Lease) bool {
	return lease.State == domain.LeaseStateReleased || lease.State == domain.LeaseStateExpired
}

type terminalNode struct {
	key        string
	prev, next *terminalNode
}

// terminalFIFO is the exact-removal FIFO of terminal lease keys. It holds
// every retained tombstone; the evictable count subtracts the blocked
// members of still-live sets (MemoryState.blockedTerminals). Removal is
// O(1), so a lease that leaves the terminal state (or its set) can never
// leave a stale entry that would evict a later same-ID lease prematurely.
type terminalFIFO struct {
	byKey      map[string]*terminalNode
	head, tail *terminalNode
}

func (f *terminalFIFO) len() int { return len(f.byKey) }

func (f *terminalFIFO) push(key string) {
	if _, ok := f.byKey[key]; ok {
		return
	}
	if f.byKey == nil {
		f.byKey = make(map[string]*terminalNode)
	}
	node := &terminalNode{key: key, prev: f.tail}
	f.byKey[key] = node
	if f.tail != nil {
		f.tail.next = node
	} else {
		f.head = node
	}
	f.tail = node
}

func (f *terminalFIFO) remove(key string) {
	node, ok := f.byKey[key]
	if !ok {
		return
	}
	delete(f.byKey, key)
	if node.prev != nil {
		node.prev.next = node.next
	} else {
		f.head = node.next
	}
	if node.next != nil {
		node.next.prev = node.prev
	} else {
		f.tail = node.prev
	}
	node.key, node.prev, node.next = "", nil, nil
}

func (f *terminalFIFO) front() (string, bool) {
	if f.head == nil {
		return "", false
	}
	return f.head.key, true
}

func leaseKeyPrefix(key, leaseID string) (string, bool) {
	if leaseID != "" {
		if prefix, ok := strings.CutSuffix(key, leaseID); ok {
			return prefix, true
		}
	}
	store, _, separated := strings.Cut(key, "\x00")
	if !separated {
		return "", false
	}
	return store + "\x00", true
}

func (state *MemoryState) noteLeaseReplacementLocked(key string, previous domain.Lease, exists bool, next domain.Lease) {
	wasTerminal := exists && isTerminalLease(previous)
	nowTerminal := isTerminalLease(next)
	switch {
	case nowTerminal && !wasTerminal:
		state.terminals.remove(key)
		state.terminals.push(key)
	case nowTerminal && wasTerminal:
		if previous.SetID != next.SetID {
			state.terminals.remove(key)
			state.terminals.push(key)
		} else if _, queued := state.terminals.byKey[key]; !queued {
			state.terminals.push(key)
		}
	case wasTerminal:
		state.terminals.remove(key)
	}
}

// syncSetRetentionLocked refreshes blocked counts for the sets a replacement
// touches. It must run after the sets index reflects next (and the removal
// from previous), so membership reads are exact.
func (state *MemoryState) syncSetRetentionLocked(key string, previous domain.Lease, exists bool, next domain.Lease) {
	if next.SetID != "" {
		state.syncSetBlockedLocked(key, next)
	}
	if exists && previous.SetID != "" && previous.SetID != next.SetID {
		state.syncSetBlockedLocked(key, previous)
	}
}

// syncSetBlockedLocked recomputes one set's blocked contribution: its
// terminal members while any peer is non-terminal, else zero. The set key
// is the exact store prefix plus the set ID, so stores sharing a state in
// legacy mode (whose IDs may contain the separator) stay isolated unless
// one store ID is a separator-terminated prefix of another, in which case
// legacy membership already pools their rows (see setMemberKeysLocked).
func (state *MemoryState) syncSetBlockedLocked(key string, lease domain.Lease) {
	prefix, ok := leaseKeyPrefix(key, lease.LeaseID)
	if !ok {
		return
	}
	setKey := prefix + lease.SetID
	memberKeys := state.setMemberKeysLocked(key, lease)
	allTerminal := len(memberKeys) > 0
	terminalCount := 0
	for _, memberKey := range memberKeys {
		row, exists := state.leases[memberKey]
		if !exists {
			continue
		}
		if isTerminalLease(row) {
			terminalCount++
		} else {
			allTerminal = false
		}
	}
	blocked := 0
	if terminalCount > 0 && !allTerminal {
		blocked = terminalCount
	}
	old := state.blockedSets[setKey]
	if blocked == old {
		return
	}
	state.blockedTerminals += blocked - old
	if blocked == 0 {
		delete(state.blockedSets, setKey)
		return
	}
	if state.blockedSets == nil {
		state.blockedSets = make(map[string]int)
	}
	state.blockedSets[setKey] = blocked
}

func (state *MemoryState) evictableTerminalsLocked() int {
	return state.terminals.len() - state.blockedTerminals
}

func (s *MemoryStore) evictExcessTerminalLocked(now time.Time) {
	state := s.state
	for state.evictableTerminalsLocked() > maxRetainedTerminalLeases {
		key, ok := state.terminals.front()
		if !ok {
			break
		}
		lease, ok := state.leases[key]
		if !ok || !isTerminalLease(lease) {
			state.terminals.remove(key)
			if ok && lease.SetID != "" {
				state.syncSetBlockedLocked(key, lease)
			}
			continue
		}
		if lease.SetID != "" {
			if s.evictTerminalSetLocked(key, lease, now) {
				continue
			}
			// Still-live set: the member stays queued (blocked, so it does
			// not consume budget) and rotates to the back. Later pressure
			// revisits it, so a peer that terminalizes or expires in a
			// never-reclaimed bucket still evicts the set whole instead
			// of leaking. Rotation terminates because an evictable entry
			// is queued behind the blocked ones whenever this loop runs.
			state.terminals.remove(key)
			state.terminals.push(key)
			continue
		}
		s.deleteLeaseLocked(key, lease)
	}
}

func (state *MemoryState) setMemberKeysLocked(key string, lease domain.Lease) []string {
	var memberKeys []string
	if !state.legacy {
		store, _, _ := strings.Cut(key, "\x00")
		for memberKey := range state.sets[leaseSetBucket{store: store, id: lease.SetID}] {
			memberKeys = append(memberKeys, memberKey)
		}
		if len(memberKeys) > 0 {
			return memberKeys
		}
	}
	prefix, ok := leaseKeyPrefix(key, lease.LeaseID)
	if !ok {
		return nil
	}
	for k, row := range state.leases {
		if strings.HasPrefix(k, prefix) && row.SetID == lease.SetID {
			memberKeys = append(memberKeys, k)
		}
	}
	return memberKeys
}

func (s *MemoryStore) evictTerminalSetLocked(key string, lease domain.Lease, now time.Time) bool {
	state := s.state
	memberKeys := state.setMemberKeysLocked(key, lease)
	if len(memberKeys) == 0 {
		memberKeys = []string{key}
	}
	// A peer past expiry in a bucket that was never reclaimed again is
	// effectively terminal at now; expire it through the replace
	// chokepoint so the expiry/capacity indexes stay consistent.
	for _, memberKey := range memberKeys {
		row, ok := state.leases[memberKey]
		if !ok || isTerminalLease(row) {
			continue
		}
		if !row.IsLive(now) && expiryEligible(row) {
			row.Expire(now)
			s.replaceLeaseLocked(memberKey, row)
		}
	}
	for _, memberKey := range memberKeys {
		row, ok := state.leases[memberKey]
		if ok && !isTerminalLease(row) {
			return false
		}
	}
	for _, memberKey := range memberKeys {
		if row, ok := state.leases[memberKey]; ok {
			s.deleteLeaseLocked(memberKey, row)
		}
	}
	return true
}

func (s *MemoryStore) deleteLeaseLocked(key string, lease domain.Lease) {
	state := s.state
	if !state.legacy {
		store, _, _ := strings.Cut(key, "\x00")
		bucket := leaseBucket{store: store, rule: lease.RuleID, dimension: string(lease.Dimensions.Key())}
		if _, ok := state.buckets[bucket][key]; ok {
			removeLeaseKey(state.buckets, bucket, key)
		} else {
			for b := range state.buckets {
				removeLeaseKey(state.buckets, b, key)
			}
		}
		if lease.SetID != "" {
			removeLeaseKey(state.sets, leaseSetBucket{store: store, id: lease.SetID}, key)
		}
	}
	delete(state.leases, key)
	state.terminals.remove(key)
	if lease.SetID != "" {
		state.syncSetBlockedLocked(key, lease)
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
