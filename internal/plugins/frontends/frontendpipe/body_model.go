package frontendpipe

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/jsonguard"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
)

// modelMember is the exact top-level request member that names a model.
const modelMember = "model"

// bodyModel is the request's top-level model member as the ingress scan
// recorded it. ok reports scan evidence, not the member's presence: an absent,
// null, or non-string member is known-empty and keeps the historical
// default-route behavior without decoding the body again.
type bodyModel struct {
	value string
	ok    bool
}

// modelFromRawValue reads a scanned model value span. A non-string value keeps
// the route decision's historical behavior: the decode error is ignored and the
// empty model falls back to the default route.
func modelFromRawValue(raw []byte) bodyModel {
	if len(raw) == 0 || raw[0] != '"' {
		return bodyModel{ok: true}
	}
	value, _ := routeselect.ModelFromValue(raw)
	return bodyModel{value: value, ok: true}
}

// modelFromSpan reads the model value at the exact span a successful scan
// recorded. A successful scan that recorded no span proves the member is
// absent, so the route decision stays known-empty instead of reading the body
// again; out-of-range spans are the only unknown case and keep the fallback.
func modelFromSpan(data []byte, span jsonshape.Span, ok bool) bodyModel {
	if !ok {
		return bodyModel{ok: true}
	}
	if span.Offset < 0 || span.Length <= 0 || span.Offset+span.Length > int64(len(data)) {
		return bodyModel{}
	}
	return modelFromRawValue(data[span.Offset : span.Offset+span.Length])
}

// preflightBody records the model span and original tool carrier during the
// shared buffered scan, avoiding subsequent whole-body decodes for these facts.
func preflightBody(ctx context.Context, body []byte, limits jsonguard.Limits, trackModel bool) (jsonshape.Span, bool, bool, error) {
	opts := []jsonshape.Option{jsonshape.WithFoldedTopLevelKey("tools")}
	if trackModel {
		opts = append(opts, jsonshape.WithTrackedTopLevelSpans(modelMember))
	}
	scan, _, err := jsonshape.ScanPreflightWithOptions(ctx, body, limits, opts...)
	if err != nil {
		return jsonshape.Span{}, false, false, err
	}
	span, ok := scan.TopLevelSpan(modelMember)
	return span, ok, scan.TopLevelKeyUnambiguous(), nil
}

// namedModelRoute resolves a route from the request's model member, using the
// ingress scan's evidence when the scan supplied it.
func namedModelRoute[Opts any](ctx context.Context, spec *Spec[Opts], body []byte, model bodyModel) routing.ResolvedRoute {
	if model.ok {
		return spec.RoutePrefixes.ResolveNamedModel(ctx, model.value, spec.DefaultRouteSelector)
	}
	return spec.RoutePrefixes.ResolveNamedModelFromBody(ctx, body, spec.DefaultRouteSelector)
}
