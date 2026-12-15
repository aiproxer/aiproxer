package runtime

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

func TestStrictNamedModelPolicyFollowsFinalRouteAuthority(t *testing.T) {
	t.Parallel()
	ex := TestExecutor()
	const selector = "backendA:model-x"
	prep := testPreparedRequest("trace-1", aipapi.Call{Route: aipapi.RouteIntent{Selector: selector}}, b2bua.ALegRecord{}, execctx.Views{}, false)
	ctx := routing.WithModelFallback(t.Context(), routing.ModelFallback{
		Requested: "missing", Reason: routing.ModelFallbackUnknown, Reject: true,
	})
	defaultCtx := routing.WithRouteOrigin(ctx, routing.RouteOriginDefault)
	var missing *routing.ModelNotFoundError
	if _, err := ex.buildRoutePlan(defaultCtx, prep); !errors.As(err, &missing) || missing.Model != "missing" {
		t.Fatalf("strict fallback error = %v", err)
	}
	override := finalRouteOrigin(routing.RouteOriginDefault, selector, selector, true)
	plan, err := ex.buildRoutePlan(routing.WithRouteOrigin(ctx, override), prep)
	if err != nil {
		t.Fatal(err)
	}
	if got := primaryBackend(plan.sel); got != "backendA" {
		t.Fatalf("override selected %q", got)
	}
}

// TestRequestRouteCompile_ExpandsAliasesExactlyOnceAcrossExecutorSeams proves
// every executor compile seam applies the model aliases to a request route
// exactly once in total: a named-model selector (already expanded at
// ingress) is not re-expanded, and every other origin's raw selector is
// expanded once at compile. The chained rules carry a second hop, and the
// test asserts it exists, so a green run cannot be vacuous.
func TestRequestRouteCompile_ExpandsAliasesExactlyOnceAcrossExecutorSeams(t *testing.T) {
	t.Parallel()

	aliases, err := routing.NewAliasResolver([]routing.ModelAliasRule{
		{Pattern: "^be:a$", Replacement: "be:b"},
		{Pattern: "^be:b$", Replacement: "be:c"},
	})
	if err != nil {
		t.Fatalf("NewAliasResolver: %v", err)
	}
	if got := aliases.Resolve("be:b"); got != "be:c" {
		t.Fatalf("test setup vacuous: second hop of be:b = %q, want be:c", got)
	}
	ex := TestExecutor()
	ex.SelectorAliases = aliases

	for _, tc := range []struct {
		name     string
		origin   routing.RouteOrigin
		selector string
	}{
		// Already expanded at ingress: compiling be:b must not hop to be:c.
		{"named_model", routing.RouteOriginNamedModel, "be:b"},
		{"explicit", routing.RouteOriginExplicit, "be:a"},
		{"default", routing.RouteOriginDefault, "be:a"},
		{"unset", routing.RouteOriginUnset, "be:a"},
		{"override", routing.RouteOriginOverride, "be:a"},
		{"lineage", routing.RouteOriginLineage, "be:a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := routing.WithRouteOrigin(t.Context(), tc.origin)

			cands, sel, err := ex.ComposeRequestCandidates(ctx, tc.selector, nil)
			if err != nil {
				t.Fatalf("ComposeRequestCandidates(%q): %v", tc.selector, err)
			}
			if len(cands) != 1 || sel == nil || len(sel.Alternatives) != 1 || sel.Alternatives[0].Primary == nil ||
				sel.Alternatives[0].Primary.Backend != "be" || sel.Alternatives[0].Primary.Model != "b" {
				t.Fatalf("compiled route = %+v candidates %+v, want the single be:b leaf", sel, cands)
			}

			intent, err := ex.initialModelIntent(ctx, tc.selector)
			if err != nil {
				t.Fatalf("initialModelIntent(%q): %v", tc.selector, err)
			}
			if intent.Model != "b" {
				t.Fatalf("initial intent model = %q, want b", intent.Model)
			}
		})
	}
}

// TestExecutorSeams_RejectFallbackRefusesTheDefaultRoute proves every
// executor compile seam refuses a default route carrying a rejected
// unknown-model fallback, exactly as buildRoutePlan and
// ComposeRequestCandidates do: the conversation-bootstrap intent seam must
// not hand the bootstrap the default route's model to commit against, and
// the prefix-reuse seam must not prove scope for a backend the operator
// refused. A later authority that replaced the route (override origin)
// is not the default route, so the same fallback in ctx must not refuse
// either seam.
func TestExecutorSeams_RejectFallbackRefusesTheDefaultRoute(t *testing.T) {
	t.Parallel()
	ex := TestExecutor()
	ex.Backends = map[string]execbackend.Backend{"be": {}}
	fallbackCtx := routing.WithModelFallback(t.Context(), routing.ModelFallback{
		Requested: "missing", Reason: routing.ModelFallbackUnknown, Reject: true,
	})
	var missing *routing.ModelNotFoundError

	defaultCtx := routing.WithRouteOrigin(fallbackCtx, routing.RouteOriginDefault)
	if _, err := ex.initialModelIntent(defaultCtx, "be:a"); !errors.As(err, &missing) || missing.Model != "missing" {
		t.Fatalf("initialModelIntent on rejected default route: err = %v, want ModelNotFoundError for missing", err)
	}
	reuse := &prefixReuseRequest{e: ex, selector: "be:a"}
	if _, _, _, _, ok := reuse.route(defaultCtx); ok {
		t.Fatal("prefix reuse proved scope for a rejected default route")
	}

	overrideCtx := routing.WithRouteOrigin(fallbackCtx, routing.RouteOriginOverride)
	intent, err := ex.initialModelIntent(overrideCtx, "be:a")
	if err != nil || intent.Model != "a" {
		t.Fatalf("initialModelIntent on override route = %+v, %v, want model a", intent, err)
	}
	if _, _, _, _, ok := reuse.route(overrideCtx); !ok {
		t.Fatal("prefix reuse refused an override route carrying a stale rejected fallback")
	}
}

func TestModelFallbackReportsDispatchedCandidates(t *testing.T) {
	t.Parallel()
	var log bytes.Buffer
	ex := &Executor{ObservabilityRuntime: ObservabilityRuntime{Log: slog.New(slog.NewJSONHandler(&log, nil))}}
	fallback := routing.ModelFallback{Requested: "missing", Reason: routing.ModelFallbackUnknown}
	primary := routing.Primary{Backend: "primary", Model: "primary-model"}
	alternate := routing.Primary{Backend: "alternate", Model: "canonical", NativeModel: "alternate-model"}
	tx := &attemptTx{e: ex, failures: &candidateFailureHistory{progress: &recoveryController{modelFallback: fallback}}}
	tx.observeModelFallbackDispatch(t.Context(), primary, nil)
	tx.openInvoked = true
	tx.observeModelFallbackDispatch(t.Context(), primary, sdkbilling.ErrPreparedSendNotDispatched)
	tx.observeModelFallbackDispatch(t.Context(), primary, errors.New("local serialization failure"))
	tx.observeModelFallbackDispatch(t.Context(), primary, errors.New("transport outcome unknown"))
	tx.observeModelFallbackDispatch(t.Context(), primary, aipapi.WithProviderAnswerStatus(errors.New("upstream refused"), 400))
	tx.observeModelFallbackDispatch(t.Context(), alternate, nil)
	for _, fields := range []string{
		`"effective_model":"primary-model","backend":"primary","reason":"unknown"`,
		`"effective_model":"alternate-model","backend":"alternate","reason":"unknown"`,
	} {
		if strings.Count(log.String(), fields) != 1 {
			t.Errorf("expected one fallback dispatch with %s in %s", fields, log.String())
		}
	}
}
