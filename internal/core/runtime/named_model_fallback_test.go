package runtime

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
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
