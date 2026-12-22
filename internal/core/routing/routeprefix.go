package routing

import (
	"slices"
	"strings"
)

// FilterRoutePrefixes trims, drops invalid (empty, colon- or slash-bearing),
// dedups, and sorts backend route-selector prefixes. Shared by runtime bundle
// composition and frontend PrefixSet construction so the validation rule lives
// in one place. A prefix is the "<prefix>:" segment of a route selector; it must
// not itself contain ":" (which would make it a full selector) or "/" (which
// collides with provider-namespace model syntax).
func FilterRoutePrefixes(prefixes []string) []string {
	seen := make(map[string]struct{}, len(prefixes))
	out := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		prefix = strings.TrimSpace(prefix)
		if prefix == "" || strings.Contains(prefix, ":") || strings.Contains(prefix, "/") {
			continue
		}
		if _, dup := seen[prefix]; dup {
			continue
		}
		seen[prefix] = struct{}{}
		out = append(out, prefix)
	}
	slices.Sort(out)
	return out
}

// PrefixSet resolves inline model selectors against a frozen set of route prefixes.
type PrefixSet map[string]struct{}

func NewPrefixSet(prefixes []string) PrefixSet {
	filtered := FilterRoutePrefixes(prefixes)
	out := make(PrefixSet, len(filtered))
	for _, prefix := range filtered {
		out[prefix] = struct{}{}
	}
	return out
}

// ResolveInlineOrDefault returns model as an explicit route when it parses as
// a selector whose explicitly prefixed leaves are all configured and at least
// one leaf is explicitly prefixed; otherwise it returns defaultRoute. Composite
// selectors and global parameter blocks are validated leaf by leaf, so body
// model resolution accepts them with the same prefix rule as explicit route
// headers. An embedded model-only leaf is expanded by the default backend.
func (p PrefixSet) ResolveInlineOrDefault(model, defaultRoute string) ResolvedRoute {
	model = strings.TrimSpace(model)
	if model == "" {
		return DefaultRoute(defaultRoute)
	}
	sel, err := Parse(model)
	if err != nil || !p.allowsLeaves(routeLeaves(sel)) {
		return DefaultRoute(defaultRoute)
	}
	return ExplicitRoute(model)
}

// AllowsSelector reports whether a selector stays within configured route
// prefixes. Composite selectors (failover, weighted, parallel, thinker
// hybrids) are validated leaf by leaf so routing syntax is not mistaken for a
// backend prefix. Every explicitly prefixed leaf must name a configured prefix,
// and at least one explicit prefix is required so a bare model-only selector
// keeps its existing refusal; an embedded model-only leaf remains the default
// backend's responsibility.
func (p PrefixSet) AllowsSelector(selector string) bool {
	sel, err := Parse(selector)
	if err != nil {
		return false
	}
	return p.allowsLeaves(routeLeaves(sel))
}

func (p PrefixSet) allowsLeaves(leaves []Primary) bool {
	if len(leaves) == 0 {
		return false
	}
	explicit := false
	for _, leaf := range leaves {
		backend := strings.TrimSpace(leaf.Backend)
		if backend == "" {
			continue
		}
		if _, known := p[backend]; !known {
			return false
		}
		explicit = true
	}
	return explicit
}
