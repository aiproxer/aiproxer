// Package routeselect derives explicit route selectors from model identifiers.
// Route selectors use "backend-prefix:model" to route requests to a backend family.
package routeselect

import (
	"context"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type PrefixSet routing.PrefixSet

func NewPrefixSet(prefixes []string) PrefixSet {
	return PrefixSet(routing.NewPrefixSet(prefixes))
}

// InlineOrDefault returns model when it has a known backend prefix before the colon delimiter.
// Otherwise it returns defaultRoute with surrounding whitespace removed.
func (p PrefixSet) InlineOrDefault(model, defaultRoute string) string {
	return p.ResolveInlineOrDefault(model, defaultRoute).Selector
}

// ResolveInlineOrDefault returns the route selector for a client model and the
// origin that produced it.
//
// The origin is the route's provenance: it is the default origin only when the
// client named no route, so the proxy chose its default route. A client that
// named a route keeps it, even when it names the route the default would have.
func (p PrefixSet) ResolveInlineOrDefault(model, defaultRoute string) routing.ResolvedRoute {
	return routing.PrefixSet(p).ResolveInlineOrDefault(model, defaultRoute)
}

// Prefixes returns the configured prefixes in sorted order, for consumers that
// must publish them as a slice (never as a mutable view of p).
func (p PrefixSet) Prefixes() []string {
	out := make([]string, 0, len(p))
	for prefix := range p {
		out = append(out, prefix)
	}
	slices.Sort(out)
	return out
}

// AllowsSelector reports whether selector's explicitly prefixed leaves all
// name configured route prefixes and at least one leaf is explicitly prefixed.
// Embedded model-only leaves remain the default backend's responsibility.
func (p PrefixSet) AllowsSelector(selector string) bool {
	return routing.PrefixSet(p).AllowsSelector(selector)
}

// FromModelOrDefault parses body for a model field and returns it when it carries a known inline route prefix.
// If decoding fails or the model has no known prefix, it returns defaultRoute with surrounding whitespace removed.
func (p PrefixSet) FromModelOrDefault(body []byte, defaultRoute string) string {
	return p.ResolveFromModelOrDefault(body, defaultRoute).Selector
}

// ResolveFromModelOrDefault parses body for a model field and returns the route
// selector with the origin that produced it. See
// [PrefixSet.ResolveInlineOrDefault] for the provenance.
func (p PrefixSet) ResolveFromModelOrDefault(body []byte, defaultRoute string) routing.ResolvedRoute {
	model, _ := ModelFromBody(body)
	return p.ResolveInlineOrDefault(model, defaultRoute)
}

func (p PrefixSet) ResolveNamedModel(ctx context.Context, model, defaultRoute string) routing.ResolvedRoute {
	return routing.PrefixSet(p).ResolveNamedModel(ctx, model, defaultRoute)
}

func (p PrefixSet) ResolveNamedModelFromBody(ctx context.Context, body []byte, defaultRoute string) routing.ResolvedRoute {
	model, _ := ModelFromBody(body)
	return p.ResolveNamedModel(ctx, model, defaultRoute)
}

// ModelFromBody reads the exact top-level model member.
func ModelFromBody(body []byte) (string, error) {
	return modelFromBody(body, jsoncodec.Unmarshal)
}

// ModelFromValidatedBody is [ModelFromBody] for body bytes a completed ingress
// scan already validated; it skips the redundant syntax pass.
func ModelFromValidatedBody(body []byte) (string, error) {
	return modelFromBody(body, jsoncodec.UnmarshalValidated)
}

func modelFromBody(body []byte, unmarshal func([]byte, any) error) (string, error) {
	var fields map[string]jsoncodec.RawMessage
	if err := unmarshal(body, &fields); err != nil {
		return "", err
	}
	return ModelFromFields(fields)
}

// ModelFromValue reads the exact top-level model member from its raw JSON value:
// a JSON string is unescaped and trimmed, null reads as empty, and any other
// value type is an error while still reading as empty.
func ModelFromValue(raw []byte) (string, error) {
	var model string
	if err := jsoncodec.Unmarshal(raw, &model); err != nil {
		return "", err
	}
	return strings.TrimSpace(model), nil
}

// ModelFromFields reads the model from an already decoded request object.
func ModelFromFields(fields map[string]jsoncodec.RawMessage) (string, error) {
	raw, present := fields["model"]
	if !present {
		return "", nil
	}
	return ModelFromValue(raw)
}
