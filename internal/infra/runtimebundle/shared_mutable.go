package runtimebundle

import (
	"maps"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/policy"
	corestate "github.com/aiproxer/aiproxer/internal/core/state"
	"github.com/aiproxer/aiproxer/internal/infra/routinghealth"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
)

const healthNamespaceSep = "\x1e"

// sharedMutableRuntime holds process-owned overlap-sensitive mutable continuity.
type sharedMutableRuntime struct {
	ALegLifecycle    *leglifecycle.Coordinator
	ExtensionState   aipstate.Store
	affinity         *affinityRegistry
	nativeHintKey    affinity.NativeHintKey
	healthState      *policy.CircuitBreakerState
	underlyingHealth policy.CandidateHealth
	backendAdmin     backendAdminState
}

func buildSharedMutableRuntime(cfg *config.Config, nowFn func() time.Time) *sharedMutableRuntime {
	if nowFn == nil {
		nowFn = time.Now
	}
	healthState := policy.NewCircuitBreakerState(policy.CircuitBreakerStateOptions{})
	return &sharedMutableRuntime{
		ALegLifecycle:  leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{CancelTimeout: leglifecycle.DefaultCancelTimeout}),
		ExtensionState: corestate.NewMem(nowFn), affinity: newAffinityRegistry(), healthState: healthState,
		underlyingHealth: routinghealth.CandidateHealthPolicyFromState(cfg, healthState, nowFn),
		nativeHintKey:    affinity.NewNativeHintKey(),
	}
}

func (s *sharedMutableRuntime) candidateRoutingViews(active map[string]BackendStateIdentity, cfg *config.Config, nowFn func() time.Time) (affinity.Store, policy.CandidateHealth) {
	if s == nil {
		return nil, nil
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	health := routinghealth.CandidateHealthPolicyFromState(cfg, s.healthState, nowFn)
	return newAffinityView(s.affinity, active), newHealthView(newHealthRegistry(health), active)
}

type healthRegistry struct{ inner policy.CandidateHealth }

func newHealthRegistry(inner policy.CandidateHealth) *healthRegistry {
	return &healthRegistry{inner: inner}
}

type healthView struct {
	reg    *healthRegistry
	active map[string]BackendStateIdentity
}

func newHealthView(reg *healthRegistry, active map[string]BackendStateIdentity) *healthView {
	cp := make(map[string]BackendStateIdentity, len(active))
	maps.Copy(cp, active)
	return &healthView{reg: reg, active: cp}
}

func (v *healthView) UnhealthyCandidateKeys() map[string]struct{} {
	if v == nil || v.reg == nil || v.reg.inner == nil {
		return nil
	}
	raw := v.reg.inner.UnhealthyCandidateKeys()
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]struct{})
	for namespaced := range raw {
		candKey, id, ok := splitHealthNamespace(namespaced)
		if !ok {
			continue
		}
		backend := backendIDFromCandidateKey(candKey)
		active, present := v.active[backend]
		if !present || !active.Compatible(id) {
			continue
		}
		out[candKey] = struct{}{}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (v *healthView) OnRoutingAttemptOutcome(candidateKey string, outcome aipapi.AttemptOutcome) {
	sink, ok := v.reg.inner.(policy.RoutingAttemptOutcomeSink)
	if !ok || v == nil {
		return
	}
	backend := backendIDFromCandidateKey(candidateKey)
	id, present := v.active[backend]
	if !present || backend == "" {
		return
	}
	sink.OnRoutingAttemptOutcome(joinHealthNamespace(id, candidateKey), outcome)
}

var (
	_ policy.CandidateHealth           = (*healthView)(nil)
	_ policy.RoutingAttemptOutcomeSink = (*healthView)(nil)
)

func joinHealthNamespace(id BackendStateIdentity, candidateKey string) string {
	return id.Namespace() + healthNamespaceSep + candidateKey
}

func splitHealthNamespace(namespaced string) (candidateKey string, id BackendStateIdentity, ok bool) {
	i := strings.Index(namespaced, healthNamespaceSep)
	if i <= 0 {
		return "", BackendStateIdentity{}, false
	}
	ns := namespaced[:i]
	candidateKey = namespaced[i+len(healthNamespaceSep):]
	at := strings.LastIndexByte(ns, '@')
	if at <= 0 {
		return "", BackendStateIdentity{}, false
	}
	left, digest := ns[:at], ns[at+1:]
	before, after, ok := strings.Cut(left, "/")
	if !ok {
		return "", BackendStateIdentity{}, false
	}
	return candidateKey, BackendStateIdentity{FactoryKind: before, InstanceID: after, ConfigDigest: digest}, true
}

func backendIDFromCandidateKey(candidateKey string) string {
	candidateKey = strings.TrimSpace(candidateKey)
	if candidateKey == "" {
		return ""
	}
	i := strings.IndexByte(candidateKey, ':')
	if i <= 0 {
		return ""
	}
	return candidateKey[:i]
}
