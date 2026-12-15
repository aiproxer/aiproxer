package runtimebundle

import (
	"context"
	"maps"
	"strings"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
	affinitymem "github.com/aiproxer/aiproxer/internal/core/affinity/memorystore"
)

// maxAffinityBindings bounds retained affinity bindings (and their twin
// identity entries) in the process-owned registry. Keys derive from
// client-visible session hints, so without a bound every distinct session
// ever served is retained for the process lifetime. Eviction drops the
// least recently refreshed binding; affinity is a routing preference, so a
// miss simply falls back to ordinary routing.
const maxAffinityBindings = 100_000

type affinityRegistry struct {
	store           *affinitymem.Store
	mu              sync.Mutex
	bindingIdentity map[affinity.Key]BackendStateIdentity
	maxBindings     int
}

func newAffinityRegistry() *affinityRegistry {
	return &affinityRegistry{store: affinitymem.New(), bindingIdentity: make(map[affinity.Key]BackendStateIdentity), maxBindings: maxAffinityBindings}
}

// putBinding stores a binding and restores the retention bound.
func (r *affinityRegistry) putBinding(ctx context.Context, binding affinity.Binding) error {
	if err := r.store.Set(ctx, binding); err != nil {
		return err
	}
	r.enforceBindingBound()
	return nil
}

// enforceBindingBound evicts least recently refreshed bindings (and their
// twin identity entries) until both maps are within the bound.
func (r *affinityRegistry) enforceBindingBound() {
	if r.maxBindings <= 0 {
		return
	}
	for {
		overStore := r.store.Len() > r.maxBindings
		r.mu.Lock()
		overTwin := len(r.bindingIdentity) > r.maxBindings
		var twinEvict affinity.Key
		twinEvictFound := false
		if overTwin && !overStore && len(r.bindingIdentity) > 0 {
			for key := range r.bindingIdentity {
				twinEvict, twinEvictFound = key, true
				break
			}
			if twinEvictFound {
				delete(r.bindingIdentity, twinEvict)
			}
		}
		r.mu.Unlock()
		if twinEvictFound {
			_ = r.store.Delete(context.Background(), twinEvict)
			continue
		}
		if !overStore {
			return
		}
		key, ok := r.store.EvictOldest()
		if !ok {
			return
		}
		r.forgetBindingIdentity(key)
	}
}

func (r *affinityRegistry) forgetBindingIdentity(key affinity.Key) {
	r.mu.Lock()
	delete(r.bindingIdentity, key)
	r.mu.Unlock()
}

type affinityView struct {
	reg    *affinityRegistry
	active map[string]BackendStateIdentity
}

func newAffinityView(reg *affinityRegistry, active map[string]BackendStateIdentity) *affinityView {
	cp := make(map[string]BackendStateIdentity, len(active))
	maps.Copy(cp, active)
	return &affinityView{reg: reg, active: cp}
}

func (v *affinityView) Get(ctx context.Context, key affinity.Key) (affinity.Binding, bool, error) {
	if v == nil || v.reg == nil {
		return affinity.Binding{}, false, nil
	}
	b, ok, err := v.reg.store.Get(ctx, key)
	if err != nil {
		return b, ok, err
	}
	if !ok {
		// The binding was evicted or deleted; its twin identity entry is
		// dead weight and must not outlive the store entry.
		v.reg.forgetBindingIdentity(key)
		return b, ok, nil
	}
	backend := strings.TrimSpace(b.BackendID)
	active, present := v.active[backend]
	if !present || backend == "" {
		return affinity.Binding{}, false, nil
	}
	v.reg.mu.Lock()
	stored, have := v.reg.bindingIdentity[key]
	v.reg.mu.Unlock()
	if !have || !stored.Compatible(active) {
		return affinity.Binding{}, false, nil
	}
	return b, true, nil
}

func (v *affinityView) Set(ctx context.Context, binding affinity.Binding) error {
	if v == nil || v.reg == nil {
		return nil
	}
	if err := v.reg.putBinding(ctx, binding); err != nil {
		return err
	}
	backend := strings.TrimSpace(binding.BackendID)
	if id, ok := v.active[backend]; ok && binding.Key.Valid() {
		v.reg.mu.Lock()
		v.reg.bindingIdentity[binding.Key] = id
		v.reg.mu.Unlock()
		v.reg.enforceBindingBound()
	}
	return nil
}

func (v *affinityView) Delete(ctx context.Context, key affinity.Key) error {
	if v == nil || v.reg == nil {
		return nil
	}
	if err := v.reg.store.Delete(ctx, key); err != nil {
		return err
	}
	v.reg.mu.Lock()
	delete(v.reg.bindingIdentity, key)
	v.reg.mu.Unlock()
	return nil
}

var _ affinity.Store = (*affinityView)(nil)

type processAffinityHandle struct{ reg *affinityRegistry }

func (h *processAffinityHandle) Get(ctx context.Context, key affinity.Key) (affinity.Binding, bool, error) {
	if h == nil || h.reg == nil {
		return affinity.Binding{}, false, nil
	}
	b, ok, err := h.reg.store.Get(ctx, key)
	if err == nil && !ok {
		h.reg.forgetBindingIdentity(key)
	}
	return b, ok, err
}

func (h *processAffinityHandle) Set(ctx context.Context, binding affinity.Binding) error {
	if h == nil || h.reg == nil {
		return nil
	}
	return h.reg.putBinding(ctx, binding)
}

func (h *processAffinityHandle) Delete(ctx context.Context, key affinity.Key) error {
	if h == nil || h.reg == nil {
		return nil
	}
	if err := h.reg.store.Delete(ctx, key); err != nil {
		return err
	}
	h.reg.forgetBindingIdentity(key)
	return nil
}

var _ affinity.Store = (*processAffinityHandle)(nil)
