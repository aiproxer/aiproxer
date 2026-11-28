package runtime

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
)

func TestStrictCacheControl_ExcludesIncapableRouteFromProviderSizeCount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, first string
		capability  bool
		dialect     bool
	}{
		{name: "no capability", first: "first:m", dialect: true},
		{name: "no exact dialect after alias expansion", first: "cache-alias", capability: true},
		{name: "capable after default backend resolution", first: "m", capability: true, dialect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := newCacheControlRequestExecutor(t)
			var firstCounts, fallbackCounts, firstOpens, localEstimates atomic.Int32
			first := cacheControlRequestBackend("first", func(aipapi.Call) error { firstOpens.Add(1); return nil })
			if !tc.capability {
				first.Caps = aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
			}
			if !tc.dialect {
				first.DialectSupport = aipapi.DialectSupport{}
			}
			ex.Backends["first"] = first
			ex.DefaultBackend = "first"
			ex.Backends["fallback"] = cacheControlRequestBackend("fallback", nil)
			ex.Preflight = accountingpreflight.NewChecker(authorityAdmissionCountFunc(func(_ context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
				switch in.Backend {
				case "first":
					firstCounts.Add(1)
				case "fallback":
					fallbackCounts.Add(1)
				}
				return accountingapp.CountResult{InputTokens: 11, TotalTokens: 11}, nil
			}), accountingpreflight.Config{Enabled: true, Mode: accountingpreflight.ModeAdvisory})
			ex.RequestTokenEstimator = cacheControlSizeEstimator{calls: &localEstimates}
			aliases, err := routing.NewAliasResolver([]routing.ModelAliasRule{{Pattern: "cache-alias", Replacement: "first:m"}})
			if err != nil {
				t.Fatal(err)
			}
			ex.SelectorAliases = aliases
			call := cacheControlAdmissionCall(t)
			call.Route.Selector = "[max_context=100]" + tc.first + "|fallback:m"
			served := executeStrictCacheControlRequest(t, ex, &call)
			if tc.capability && tc.dialect {
				if served != "first" || firstCounts.Load() < 2 || firstOpens.Load() != 1 || localEstimates.Load() != 0 {
					t.Fatalf("capable first target: served=%q, count=%d, opens=%d, local=%d", served, firstCounts.Load(), firstOpens.Load(), localEstimates.Load())
				}
				return
			}
			if served != "fallback" || fallbackCounts.Load() == 0 || localEstimates.Load() == 0 {
				t.Errorf("fallback did not serve with local route estimate and attempt preflight: served=%q, count=%d, local=%d", served, fallbackCounts.Load(), localEstimates.Load())
			}
			if gotCount, gotOpen := firstCounts.Load(), firstOpens.Load(); gotCount != 0 || gotOpen != 0 {
				t.Errorf("excluded candidate received %d counts and %d inference opens, want zero", gotCount, gotOpen)
			}
		})
	}
}

func TestStrictCacheControl_DoesNotUseByteEstimateForTokenLimit(t *testing.T) {
	t.Parallel()
	ex := newCacheControlRequestExecutor(t)
	var excludedCounts, excludedOpens atomic.Int32
	first := cacheControlRequestBackend("first", func(aipapi.Call) error { excludedOpens.Add(1); return nil })
	first.Caps = aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
	ex.Backends["first"] = first
	ex.Backends["preferred"] = cacheControlRequestBackend("preferred", nil)
	ex.Backends["last"] = cacheControlRequestBackend("last", nil)
	ex.Preflight = accountingpreflight.NewChecker(authorityAdmissionCountFunc(func(_ context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
		if in.Backend == "first" {
			excludedCounts.Add(1)
		}
		return accountingapp.CountResult{InputTokens: 90, TotalTokens: 90}, nil
	}), accountingpreflight.Config{Enabled: true, Mode: accountingpreflight.ModeAdvisory})
	ex.RequestTokenEstimator = modelcatalog.DefaultSizeEstimator{}
	call := cacheControlAdmissionCall(t)
	call.Messages = []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(strings.Repeat("hello ", 17))}}}
	call.Route.Selector = "first:m|[max_context=100]preferred:m|last:m"
	served := executeStrictCacheControlRequest(t, ex, &call)
	if served != "preferred" {
		t.Errorf("served by %q, want preferred: the 102-byte estimate cannot rule out a 100-token route", served)
	}
	if counts, opens := excludedCounts.Load(), excludedOpens.Load(); counts != 0 || opens != 0 {
		t.Errorf("excluded candidate received %d counts and %d inference opens, want zero", counts, opens)
	}
}

func TestRequestTransform_PreservesIngressAutomaticCacheControl(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		client, hook aipapi.AutomaticCacheTTL
	}{
		{"remove", aipapi.AutomaticCacheTTLDefault, ""},
		{"replace", aipapi.AutomaticCacheTTLDefault, aipapi.AutomaticCacheTTL1h},
		{"synthesize", "", aipapi.AutomaticCacheTTL1h},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ex := newCacheControlRequestExecutor(t)
			var hookExtensions []aipapi.SemanticExtension
			if tc.hook != "" {
				ext, err := aipapi.NewAutomaticCacheControl(tc.hook)
				if err != nil {
					t.Fatal(err)
				}
				hookExtensions = []aipapi.SemanticExtension{ext}
			}
			ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(ex.Bus, extensions.SnapshotOptions{
				Workspace:     voidResolver(),
				FeaturePlanes: freezeBundle(testFeatureBundle{RequestTransforms: []request.Transform{replaceCacheControl{extensions: hookExtensions}}}),
			})
			ex.Backends["target"] = cacheControlRequestBackend("target", func(call aipapi.Call) error {
				ttl, present, err := call.AutomaticCacheControl()
				if err != nil || ttl != tc.client || present != (tc.client != "") {
					return fmt.Errorf("dispatch cache control = (%q, %t, %v), want client value %q", ttl, present, err, tc.client)
				}
				return nil
			})
			call := cacheControlAdmissionCall(t)
			if tc.client == "" {
				aipapi.StripAutomaticCacheControl(&call)
			}
			call.Route.Selector = "target:m"
			if got := executeStrictCacheControlRequest(t, ex, &call); got != "target" {
				t.Fatalf("served by %q, want target", got)
			}
		})
	}
}

func newCacheControlRequestExecutor(t *testing.T) *Executor {
	t.Helper()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Backends = make(map[string]execbackend.Backend)
	return ex
}

func cacheControlRequestBackend(id string, check func(aipapi.Call) error) execbackend.Backend {
	return execbackend.Backend{
		Caps:           aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityAutomaticCacheControl),
		DialectSupport: aipapi.DialectSupport{ExtensionTypes: []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement()}},
		Open: func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			if check != nil {
				if err := check(call); err != nil {
					return nil, err
				}
			}
			return aipapi.NewFixedEventStream([]aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventMessageStarted},
				{Kind: aipapi.EventTextDelta, Delta: id},
				{Kind: aipapi.EventResponseFinished},
			}), nil
		},
	}
}

func executeStrictCacheControlRequest(t *testing.T, ex *Executor, call *aipapi.Call) string {
	t.Helper()
	ctx := capabilities.WithStrictCacheControl(t.Context())
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	collected, err := aipapi.Collect(ctx, stream)
	if err != nil {
		t.Fatal(err)
	}
	return collected.Text.String()
}

type cacheControlSizeEstimator struct{ calls *atomic.Int32 }

func (e cacheControlSizeEstimator) EstimateRequestTokens(context.Context, aipapi.Call) modelcatalog.SizeEstimate {
	e.calls.Add(1)
	return modelcatalog.SizeEstimate{Available: true, Units: "tokens", Input: 9, Basis: "local_test_estimate"}
}

type replaceCacheControl struct{ extensions []aipapi.SemanticExtension }

func (replaceCacheControl) ID() string                        { return "replace-cache-control" }
func (replaceCacheControl) Order() int                        { return 0 }
func (replaceCacheControl) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }
func (r replaceCacheControl) Handle(_ context.Context, call *aipapi.Call, _ request.RequestMeta, _ request.Services) error {
	call.SemanticExtensions = r.extensions
	return nil
}
