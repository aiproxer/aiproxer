package runtime

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func orderedCacheRuntimeCall(t *testing.T) aipapi.Call {
	t.Helper()
	anchor, err := aipapi.NewOrderedCacheAnchor("message", 0, 0, aipapi.AutomaticCacheTTL5m, "hello")
	if err != nil {
		t.Fatal(err)
	}
	ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{anchor})
	if err != nil {
		t.Fatal(err)
	}
	item := textMessageItem(aipapi.RoleUser, "hello")
	item.MessageEnvelope = &aipapi.MessageEnvelope{GroupID: "cache-message", Count: 1, Origin: aipapi.MessageOriginMessages, Role: aipapi.RoleUser}
	return aipapi.Call{
		Items:              []aipapi.Item{item},
		SemanticExtensions: []aipapi.SemanticExtension{ext},
	}
}

func orderedRuntimeBackend(id string, ordered bool, opens *atomic.Int32) execbackend.Backend {
	be := cacheControlRequestBackend(id, func(aipapi.Call) error {
		if opens != nil {
			opens.Add(1)
		}
		return nil
	})
	if ordered {
		be.Caps[aipapi.CapabilityOrderedCacheBreakpoints] = struct{}{}
		be.DialectSupport.ExtensionTypes = append(be.DialectSupport.ExtensionTypes, aipapi.OrderedCacheBreakpointRequirement())
	}
	return be
}

func TestEvaluateCandidateAdmission_OrderedCachePolicyBoundary(t *testing.T) {
	t.Parallel()
	call := orderedCacheRuntimeCall(t)
	ex := TestExecutor()
	cand := routing.AttemptCandidate{Key: "legacy:g", Primary: routing.Primary{Backend: "legacy"}}
	be := execbackend.Backend{Caps: aipapi.NewBackendCaps()}
	req := capabilities.NewFailoverRequirementSet(call)

	strict := ex.evaluateCandidateAdmission(capabilities.WithStrictCacheControl(t.Context()), "trace-1", call, cand, be, req, false)
	if strict.admitRes.Kind != aipapi.NegotiationReject {
		t.Fatalf("strict kind=%s err=%v", strict.admitRes.Kind, strict.admitRes.Err())
	}
	serve := ex.evaluateCandidateAdmission(t.Context(), "trace-1", call, cand, be, req, false)
	if serve.admitRes.Kind != aipapi.NegotiationDowngrade || !hasOrderedCacheDowngrade(serve.admitRes.Capability) {
		t.Fatalf("serve kind=%s downgraded=%v err=%v", serve.admitRes.Kind, serve.admitRes.Capability.Downgraded, serve.admitRes.Err())
	}
	attempt := aipapi.CloneCall(call)
	loss := applyCandidateDowngrades(&attempt, serve.admitRes.Capability, false)
	if _, present, err := attempt.OrderedCacheBreakpoints(); err != nil || present || !loss.orderedCacheBreakpoints {
		t.Fatalf("served downgrade did not remove and record the ordered carrier: present=%v err=%v", present, err)
	}
}

func TestRestoreOrderedCacheBreakpointsFromBaseline_ReassertsClientCarrier(t *testing.T) {
	t.Parallel()
	baseline := orderedCacheRuntimeCall(t)
	attempt := aipapi.CloneCall(baseline)
	attempt.SemanticExtensions = nil
	other := aipapi.SemanticExtension{
		Namespace: "acme", Type: "widget", Implementor: "vendor",
		Direction: aipapi.SemanticExtensionDirectionRequest, Presence: aipapi.SemanticExtensionValue,
		Data: json.RawMessage(`"x"`),
	}
	attempt.SemanticExtensions = []aipapi.SemanticExtension{other}

	restoreOrderedCacheBreakpointsFromBaseline(baseline, &attempt)
	anchors, present, err := attempt.OrderedCacheBreakpoints()
	if err != nil || !present || len(anchors) != 1 || anchors[0].TTL != aipapi.AutomaticCacheTTL5m {
		t.Fatalf("anchors=(%#v,%v,%v)", anchors, present, err)
	}
	if len(attempt.SemanticExtensions) != 2 || attempt.SemanticExtensions[0].Type != "widget" ||
		attempt.SemanticExtensions[1].Type != "ordered_cache_breakpoints" {
		t.Fatalf("extensions=%+v", attempt.SemanticExtensions)
	}
}

func TestStrictOrderedCache_ExcludesIncapableCountTarget(t *testing.T) {
	t.Parallel()
	ex := newCacheControlRequestExecutor(t)
	var firstCounts, fallbackCounts, firstOpens, fallbackOpens atomic.Int32
	ex.Backends["first"] = orderedRuntimeBackend("first", false, &firstOpens)
	ex.Backends["fallback"] = orderedRuntimeBackend("fallback", true, &fallbackOpens)
	ex.DefaultBackend = "first"
	ex.Preflight = accountingpreflight.NewChecker(authorityAdmissionCountFunc(func(_ context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
		switch in.Backend {
		case "first":
			firstCounts.Add(1)
		case "fallback":
			fallbackCounts.Add(1)
		}
		return accountingapp.CountResult{InputTokens: 11, TotalTokens: 11}, nil
	}), accountingpreflight.Config{Enabled: true, Mode: accountingpreflight.ModeAdvisory})
	ex.RequestTokenEstimator = cacheControlSizeEstimator{calls: new(atomic.Int32)}
	call := orderedCacheRuntimeCall(t)
	call.Route.Selector = "[max_context=1000]first:m|fallback:m"
	served := executeStrictCacheControlRequest(t, ex, &call)
	if served != "fallback" || fallbackOpens.Load() != 1 || fallbackCounts.Load() == 0 {
		t.Fatalf("capable fallback: served=%q opens=%d counts=%d", served, fallbackOpens.Load(), fallbackCounts.Load())
	}
	if firstCounts.Load() != 0 || firstOpens.Load() != 0 {
		t.Fatalf("excluded candidate got %d counts and %d opens", firstCounts.Load(), firstOpens.Load())
	}
}

func TestStrictOrderedCacheCount_RespectsCapsOnlyResolver(t *testing.T) {
	t.Parallel()
	ctx := capabilities.WithStrictCacheControl(t.Context())
	target := routing.Primary{Backend: "backend", Model: "logical", NativeModel: "native"}
	call := orderedCacheRuntimeCall(t)
	be := orderedRuntimeBackend("backend", true, nil)
	be.ResolveSupport = func(context.Context, aipapi.Call, routing.AttemptCandidate) execbackend.SupportObservation {
		t.Fatal("strict counting must not replace a caps-only resolver with compound support")
		return execbackend.SupportObservation{}
	}
	be.ResolveTransportCaps = func(context.Context, aipapi.Call, routing.AttemptCandidate) aipapi.BackendTransportCaps {
		t.Fatal("strict counting must not query transport")
		return aipapi.BackendTransportCaps{}
	}
	ex := TestExecutor()
	ex.Backends = map[string]execbackend.Backend{"backend": be}
	for _, caps := range []aipapi.BackendCaps{nil, aipapi.NewBackendCaps(), be.Caps} {
		ex.CapsResolver = capabilities.MapResolver{"backend": func(_ context.Context, c routing.AttemptCandidate, _ aipapi.Call) aipapi.BackendCaps {
			if c.Primary.Model != "native" {
				t.Errorf("caps resolver got %q, want native", c.Primary.Model)
			}
			return caps
		}}
		got, eligible := ex.routeSizeCountTarget(ctx, &target, call)
		wantEligible := len(caps) > 0
		if eligible != wantEligible || eligible && got.Model != "native" {
			t.Errorf("target = %q, eligible = %v for caps %v; want eligibility %v and native model when eligible", got.Model, eligible, caps, wantEligible)
		}
	}
}

func TestHasOrderedCacheDowngrade_IsClassSpecific(t *testing.T) {
	t.Parallel()
	if !hasOrderedCacheDowngrade(aipapi.NegotiationResult{
		Kind:       aipapi.NegotiationDowngrade,
		Downgraded: []aipapi.Capability{aipapi.CapabilityReasoning, aipapi.CapabilityOrderedCacheBreakpoints},
	}) {
		t.Fatal("mixed downgrade did not report ordered cache loss")
	}
	if hasOrderedCacheDowngrade(aipapi.NegotiationResult{
		Kind:       aipapi.NegotiationDowngrade,
		Downgraded: []aipapi.Capability{aipapi.CapabilityAutomaticCacheControl},
	}) {
		t.Fatal("automatic cache downgrade reported ordered loss")
	}
}
