package runtime_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
)

type excludeAllTransform struct {
	reason string
	calls  *atomic.Int64
	policy func(request.AttemptMeta) bool
}

func (e *excludeAllTransform) ID() string                      { return "exclude-all-xform" }
func (*excludeAllTransform) Order() int                        { return 0 }
func (*excludeAllTransform) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (e *excludeAllTransform) HandleAttempt(_ context.Context, _ *aipapi.Call, meta request.AttemptMeta, _ request.Services) (request.AttemptDecision, error) {
	if e.calls != nil {
		e.calls.Add(1)
	}
	kind := request.AttemptExcludeCandidate
	if e.policy != nil && e.policy(meta) {
		kind = request.AttemptPolicyExcludeCandidate
	}
	return request.AttemptDecision{Kind: kind, ReasonCode: e.reason}, nil
}

func TestCandidateAttemptTransform_policyExhaustion(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"a:m|b:m", "a:m!b:m"} {
		for _, all := range []bool{true, false} {
			st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			bundle := contributeAttemptTransformBundle(t, &excludeAllTransform{reason: "fixture-participant-reason", policy: func(meta request.AttemptMeta) bool { return all || meta.BackendID == "a" }})
			bus, snap := wireMergedAttemptSurface(t, bundle)
			var opens atomic.Int64
			ex := runtime.TestExecutor()
			ex.Store, ex.Bus, ex.RuntimeSnapshot = st, bus, snap
			ex.MaxAttempts, ex.Rand = 4, routing.NewSeededRng(5)
			ex.Backends = map[string]execbackend.Backend{"a": streamingNoOpenBackend(&opens), "b": streamingNoOpenBackend(&opens)}
			_, err = ex.Execute(t.Context(), attemptTransformBaseCall(route))
			want := aipapi.ErrAllCandidatesExcluded
			if all {
				want = aipapi.ErrPolicyDenied
			}
			if !errors.Is(err, want) || opens.Load() != 0 || strings.Contains(err.Error(), "fixture-participant-reason") {
				t.Errorf("route=%s all=%t err=%v opens=%d", route, all, err, opens.Load())
			}
		}
	}
}

type excludePolicyBackendA struct{ excludeAllTransform }

func (r *excludePolicyBackendA) HandleAttempt(ctx context.Context, c *aipapi.Call, m request.AttemptMeta, s request.Services) (request.AttemptDecision, error) {
	if m.BackendID != "a" {
		return request.AttemptDecision{Kind: request.AttemptContinue}, nil
	}
	return r.excludeAllTransform.HandleAttempt(ctx, c, m, s)
}

func TestCandidateAttemptTransform_policyAndClampExhaustion(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"b:m", "a:m|b:m", "a:m!b:m"} {
		st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
		if err != nil {
			t.Fatal(err)
		}
		bundle := contributeAttemptTransformBundle(t, &excludePolicyBackendA{excludeAllTransform{reason: "fixture", policy: func(request.AttemptMeta) bool { return true }}})
		bus, snap := wireMergedAttemptSurface(t, bundle)
		ex := runtime.TestExecutor()
		ex.Store, ex.Bus, ex.RuntimeSnapshot = st, bus, snap
		ex.MaxAttempts, ex.Rand = 4, routing.NewSeededRng(5)
		var opens atomic.Int64
		sink := streamingNoOpenBackend(&opens)
		sink.IgnoresAuthorityMaxOutputTokensClamp = func(aipapi.Call) bool { return true }
		ex.Backends = map[string]execbackend.Backend{"a": sink, "b": sink}
		ex.AttemptCoordinator = &authoritycoord.AttemptCoordinator{Slots: []authoritycoord.AttemptSlot{{ID: "alg-clamp-preview", Class: authoritycoord.AttemptPriorityHardSpend, Provider: &algClampPreviewProbe{log: &algOrderLog{}, clamp: algClampTokens}, Strength: authority.StrengthRequired}}}
		_, err = ex.Execute(t.Context(), attemptTransformBaseCall(route))
		ordinary := errors.Is(err, routing.ErrNoEligibleCandidate)
		if route == "a:m!b:m" {
			ordinary = err != nil && strings.Contains(err.Error(), "parallel race arm failed")
		}
		if !ordinary || opens.Load() != 0 || errors.Is(err, aipapi.ErrPolicyDenied) || errors.Is(err, aipapi.ErrAllCandidatesExcluded) {
			t.Errorf("route %s: want ordinary exhaustion without an open, got %v opens=%d", route, err, opens.Load())
		}
	}
}

func streamingNoOpenBackend(opens *atomic.Int64) execbackend.Backend {
	return execbackend.Backend{
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			opens.Add(1)
			return nil, errors.New("must not open")
		},
	}
}

func TestCandidateAttemptTransform_allExcluded_sequentialUnrepresentable(t *testing.T) {
	t.Parallel()
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	calls := &atomic.Int64{}
	bundle := contributeAttemptTransformBundle(t, &excludeAllTransform{reason: "unrepresentable_replay", calls: calls})
	bus, snap := wireMergedAttemptSurface(t, bundle)
	var opens atomic.Int64
	ex := runtime.TestExecutor()
	ex.Store, ex.Bus, ex.RuntimeSnapshot = st, bus, snap
	ex.MaxAttempts, ex.Rand = 4, routing.NewSeededRng(3)
	ex.Backends = map[string]execbackend.Backend{
		"a": streamingNoOpenBackend(&opens),
		"b": streamingNoOpenBackend(&opens),
	}
	_, execErr := ex.Execute(t.Context(), attemptTransformBaseCall("a:m|b:m"))
	if !errors.Is(execErr, aipapi.ErrAllCandidatesUnrepresentableReplay) {
		t.Fatalf("want ErrAllCandidatesUnrepresentableReplay, got %v", execErr)
	}
	if opens.Load() != 0 {
		t.Fatalf("opens=%d", opens.Load())
	}
	if calls.Load() < 2 {
		t.Fatalf("transform calls=%d want >=2", calls.Load())
	}
}

func TestCandidateAttemptTransform_allExcluded_sequentialGeneric(t *testing.T) {
	t.Parallel()
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bundle := contributeAttemptTransformBundle(t, &excludeAllTransform{reason: "plugin_local_reason", calls: &atomic.Int64{}})
	bus, snap := wireMergedAttemptSurface(t, bundle)
	var opens atomic.Int64
	ex := runtime.TestExecutor()
	ex.Store, ex.Bus, ex.RuntimeSnapshot = st, bus, snap
	ex.MaxAttempts, ex.Rand = 4, routing.NewSeededRng(3)
	ex.Backends = map[string]execbackend.Backend{
		"a": streamingNoOpenBackend(&opens),
		"b": streamingNoOpenBackend(&opens),
	}
	_, execErr := ex.Execute(t.Context(), attemptTransformBaseCall("a:m|b:m"))
	if !errors.Is(execErr, aipapi.ErrAllCandidatesExcluded) {
		t.Fatalf("want ErrAllCandidatesExcluded, got %v", execErr)
	}
	if opens.Load() != 0 {
		t.Fatalf("opens=%d", opens.Load())
	}
	if strings.Contains(execErr.Error(), "plugin_local_reason") {
		t.Fatalf("aggregate must not leak participant reason: %v", execErr)
	}
}

func TestCandidateAttemptTransform_allExcluded_weighted(t *testing.T) {
	t.Parallel()
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bundle := contributeAttemptTransformBundle(t, &excludeAllTransform{reason: "unrepresentable_replay", calls: &atomic.Int64{}})
	bus, snap := wireMergedAttemptSurface(t, bundle)
	var opens atomic.Int64
	ex := runtime.TestExecutor()
	ex.Store, ex.Bus, ex.RuntimeSnapshot = st, bus, snap
	ex.MaxAttempts, ex.Rand = 6, routing.NewSeededRng(7)
	ex.Backends = map[string]execbackend.Backend{
		"a": streamingNoOpenBackend(&opens),
		"b": streamingNoOpenBackend(&opens),
	}
	_, execErr := ex.Execute(t.Context(), attemptTransformBaseCall("[first]a:m^b:m"))
	if !errors.Is(execErr, aipapi.ErrAllCandidatesUnrepresentableReplay) {
		t.Fatalf("want ErrAllCandidatesUnrepresentableReplay, got %v", execErr)
	}
	if opens.Load() != 0 {
		t.Fatalf("opens=%d", opens.Load())
	}
}

func TestCandidateAttemptTransform_allExcluded_parallel(t *testing.T) {
	t.Parallel()
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bundle := contributeAttemptTransformBundle(t, &excludeAllTransform{reason: "unrepresentable_replay", calls: &atomic.Int64{}})
	bus, snap := wireMergedAttemptSurface(t, bundle)
	var opens atomic.Int64
	ex := runtime.TestExecutor()
	ex.Store, ex.Bus, ex.RuntimeSnapshot = st, bus, snap
	ex.MaxAttempts, ex.Rand = 4, routing.NewSeededRng(5)
	ex.Backends = map[string]execbackend.Backend{
		"a": streamingNoOpenBackend(&opens),
		"b": streamingNoOpenBackend(&opens),
	}
	_, execErr := ex.Execute(t.Context(), attemptTransformBaseCall("a:m!b:m"))
	if !errors.Is(execErr, aipapi.ErrAllCandidatesUnrepresentableReplay) {
		t.Fatalf("want ErrAllCandidatesUnrepresentableReplay, got %v", execErr)
	}
	if opens.Load() != 0 {
		t.Fatalf("opens=%d", opens.Load())
	}
}
