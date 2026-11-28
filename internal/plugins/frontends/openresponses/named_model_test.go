package openresponses

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func TestOpenResponsesNamedModelUsesBoundLookup(t *testing.T) {
	t.Parallel()
	const needed = "alternate:family/native"
	ctx := routing.WithNamedModelPolicy(t.Context(), routing.NamedModelPolicy{
		Lookup: func(model string) routing.NamedModelMatch {
			if model == "native" {
				return routing.NamedModelMatch{BackendID: "alternate", CanonicalID: "family/native"}
			}
			return routing.NamedModelMatch{}
		},
	})
	prefixes := []string{"primary", "alternate"}
	body := []byte(`{"model":"native","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	created, err := AuthenticateAndDecodeCreate(ctx, body, DecodeCreateOptions{
		RoutePrefixes: prefixes, DefaultRouteSelector: "primary:default",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Call.Route.Selector != needed || created.RouteOrigin != routing.RouteOriginNamedModel {
		t.Fatalf("create route = %s, %s", created.Call.Route.Selector, created.RouteOrigin)
	}
	compact, err := AuthenticateAndDecodeCompact(ctx, body, DecodeCompactOptions{
		RoutePrefixes: prefixes, DefaultRouteSelector: "primary:default",
	})
	if err != nil {
		t.Fatal(err)
	}
	if compact.Call.Route.Selector != needed || compact.RouteOrigin != routing.RouteOriginNamedModel {
		t.Fatalf("compact route = %s, %s", compact.Call.Route.Selector, compact.RouteOrigin)
	}
	turn, errTurn := decodeWSCreateEnvelope([]byte(`{"type":"response.create","model":"native","input":"hi"}`), wsTurnDecodeOptions{
		ctx: ctx, RoutePrefixes: prefixes, DefaultRouteSelector: "primary:default",
	})
	if errTurn != nil {
		t.Fatal(errTurn)
	}
	if turn.call.Route.Selector != needed || turn.routeOrigin != routing.RouteOriginNamedModel {
		t.Fatalf("WebSocket route = %s, %s", turn.call.Route.Selector, turn.routeOrigin)
	}
}

func TestOpenResponsesRestoresResolvedModelRoute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		resolved bool
		want     routing.RouteOrigin
	}{
		{false, routing.RouteOriginLineage},
		{true, routing.RouteOriginNamedModel},
	} {
		call := &aipapi.Call{}
		parent := aipcont.ContinuationRecord{
			Lineage: aipcont.Lineage{RouteSelector: "alternate:model-x", ResolvedModelRoute: tc.resolved},
		}
		if origin := applyParentLineage(nil, call, nil, parent); origin != tc.want || call.Route.Selector != parent.Lineage.RouteSelector {
			t.Errorf("restored route = %s, %s", call.Route.Selector, origin)
		}
	}
}
