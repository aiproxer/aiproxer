package state

import (
	"context"
	"fmt"
	"sync"
	"time"

	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// NewMem returns an in-memory [aipstate.Store] keyed by scope, execctx-derived partition, namespace, and key (tasks 6–6.1).
func NewMem(now func() time.Time) aipstate.Store {
	if now == nil {
		now = time.Now
	}
	return &memStore{now: now, data: make(map[memKey]entry), sweepAfterPuts: memSweepPuts}
}

type memKey struct {
	scope aipstate.Scope
	part  string
	ns    string
	key   string
}

type entry struct {
	value    any       // store-owned and immutable after Put
	deadline time.Time // zero means no TTL
}

// memSweepInterval bounds how long expired entries can outlive their
// deadline when their key is never read again; Put sweeps opportunistically
// once the interval has passed since the previous sweep. The sweep check
// itself is sampled: checking the clock on every Put would break the
// no-sample discipline of TTL-free writes, so it happens at most once per
// memSweepPuts writes (reusing the deadline sample when the write has a TTL).
const (
	memSweepInterval = time.Minute
	memSweepPuts     = 1024
)

type memStore struct {
	mu             sync.Mutex
	now            func() time.Time
	data           map[memKey]entry
	lastSweep      time.Time
	putsSinceSweep int
	sweepAfterPuts int
}

var _ aipstate.Store = (*memStore)(nil)

// GetMemWithDeadline reads a value and its exact backing deadline from a store
// created by NewMem. The deadline is zero on a miss, error, or nonexpiring entry.
func GetMemWithDeadline(ctx context.Context, store aipstate.Store, scope aipstate.Scope, ns, key string, out any) (bool, time.Time, error) {
	m, ok := store.(*memStore)
	if !ok || m == nil {
		return false, time.Time{}, fmt.Errorf("core/state: exact deadline read requires the stock memory store")
	}
	return m.getWithDeadline(ctx, scope, ns, key, out)
}

func (m *memStore) Get(ctx context.Context, scope aipstate.Scope, ns, key string, out any) (bool, error) {
	found, _, err := m.getWithDeadline(ctx, scope, ns, key, out)
	return found, err
}

func (m *memStore) getWithDeadline(ctx context.Context, scope aipstate.Scope, ns, key string, out any) (bool, time.Time, error) {
	part, err := partitionForScope(ctx, scope)
	if err != nil {
		return false, time.Time{}, err
	}
	ent, ok := m.lookup(memKey{scope: scope, part: part, ns: ns, key: key})
	if !ok {
		return false, time.Time{}, nil
	}
	if err := decodeValue(ent.value, out); err != nil {
		return true, time.Time{}, err
	}
	return true, ent.deadline, nil
}

func (m *memStore) lookup(key memKey) (entry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ent, ok := m.data[key]
	if ok && !ent.deadline.IsZero() && !m.now().Before(ent.deadline) {
		delete(m.data, key)
		return entry{}, false
	}
	return ent, ok
}

func (m *memStore) Put(ctx context.Context, scope aipstate.Scope, ns, key string, value any, ttl time.Duration) error {
	part, err := partitionForScope(ctx, scope)
	if err != nil {
		return err
	}
	enc, err := encodePutValue(value)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var now time.Time
	sampled := false
	if ttl > 0 {
		now = m.now()
		sampled = true
	}
	m.putsSinceSweep++
	sweepAfter := m.sweepAfterPuts
	if sweepAfter <= 0 {
		sweepAfter = memSweepPuts
	}
	if m.putsSinceSweep >= sweepAfter {
		m.putsSinceSweep = 0
		if !sampled {
			now = m.now()
		}
		if now.Sub(m.lastSweep) >= memSweepInterval {
			for k, ent := range m.data {
				if !ent.deadline.IsZero() && !now.Before(ent.deadline) {
					delete(m.data, k)
				}
			}
			m.lastSweep = now
		}
	}
	ent := entry{value: enc}
	if ttl > 0 {
		ent.deadline = now.Add(ttl)
	}
	m.data[memKey{scope: scope, part: part, ns: ns, key: key}] = ent
	return nil
}

func (m *memStore) Delete(ctx context.Context, scope aipstate.Scope, ns, key string) error {
	part, err := partitionForScope(ctx, scope)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, memKey{scope: scope, part: part, ns: ns, key: key})
	return nil
}

func (m *memStore) InspectTTL(ctx context.Context, scope aipstate.Scope, ns, key string) (time.Duration, bool, error) {
	part, err := partitionForScope(ctx, scope)
	if err != nil {
		return 0, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	k := memKey{scope: scope, part: part, ns: ns, key: key}
	ent, ok := m.data[k]
	if !ok {
		return 0, false, nil
	}
	if !ent.deadline.IsZero() {
		rem := ent.deadline.Sub(m.now())
		if rem <= 0 {
			delete(m.data, k)
			return 0, false, nil
		}
		return rem, true, nil
	}
	return 0, true, nil
}

func encodePutValue(value any) (any, error) {
	if value == nil {
		return nil, nil
	}
	switch v := value.(type) {
	case string:
		return v, nil
	case []byte:
		out := make([]byte, len(v))
		copy(out, v)
		return out, nil
	default:
		b, err := jsoncodec.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("core/state: encode value: %w", err)
		}
		return jsoncodec.RawMessage(b), nil
	}
}

func decodeValue(stored any, out any) error {
	if out == nil {
		return nil
	}
	switch dst := out.(type) {
	case *string:
		switch v := stored.(type) {
		case string:
			*dst = v
			return nil
		case jsoncodec.RawMessage:
			var s string
			if err := jsoncodec.Unmarshal(v, &s); err != nil {
				return fmt.Errorf("core/state: decode string: %w", err)
			}
			*dst = s
			return nil
		default:
			return fmt.Errorf("core/state: value is %T, want string-compatible", stored)
		}
	default:
		b, err := jsoncodec.Marshal(stored)
		if err != nil {
			return err
		}
		if err := jsoncodec.Unmarshal(b, out); err != nil {
			return fmt.Errorf("core/state: decode into %T: %w", out, err)
		}
		return nil
	}
}
