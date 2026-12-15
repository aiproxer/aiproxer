package routing_test

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
)

type compiledLeaf struct {
	backend string
	model   string
}

func assertCompiledLeaves(t *testing.T, sel *routing.Selector, want []compiledLeaf) {
	t.Helper()
	if len(sel.Alternatives) != len(want) {
		t.Fatalf("compiled alternatives = %d, want %d", len(sel.Alternatives), len(want))
	}
	for i, w := range want {
		primary := sel.Alternatives[i].Primary
		if primary == nil || primary.Backend != w.backend || primary.Model != w.model {
			t.Fatalf("compiled leaf %d = %+v, want backend %q model %q", i, primary, w.backend, w.model)
		}
	}
}

// TestAliasExpansion_SingleApplicationAcrossCompositionSeams proves the
// system-level idempotence #2214 needs: composing the layers that touch a
// selector — default-route resolution, frontend named-model resolution, and
// selector compilation — applies the model aliases exactly once in total, so
// the executed route always equals the single-expansion route a layer
// advertised, never a second hop through another alias rule.
//
// AliasResolver.Resolve itself is single-step (first matching rule); the
// property under test is that no composition seam feeds an already-expanded
// selector back through the aliases. Every rule set below carries a second
// hop that would rewrite the expanded selector, and the test asserts that
// second hop really exists (Resolve(expanded) != expanded), so a green run
// cannot be vacuous.
func TestAliasExpansion_SingleApplicationAcrossCompositionSeams(t *testing.T) {
	t.Parallel()

	t.Run("named model alias result is not re-expanded at compile", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name        string
			rules       []routing.ModelAliasRule
			lookup      func(string) routing.NamedModelMatch
			clientModel string
			wantRoute   string
			wantLeaves  []compiledLeaf
		}{
			{
				name: "chain a to b, second hop to c withheld",
				rules: []routing.ModelAliasRule{
					{Pattern: "^a$", Replacement: "be:b"},
					{Pattern: "^be:b$", Replacement: "be:c"},
				},
				clientModel: "a",
				wantRoute:   "be:b",
				wantLeaves:  []compiledLeaf{{backend: "be", model: "b"}},
			},
			{
				name: "capture group result is not re-expanded",
				rules: []routing.ModelAliasRule{
					{Pattern: "^friendly-(.*)$", Replacement: "be:$1"},
					{Pattern: "^be:(.*)$", Replacement: "other:$1"},
				},
				clientModel: "friendly-x",
				wantRoute:   "be:x",
				wantLeaves:  []compiledLeaf{{backend: "be", model: "x"}},
			},
			{
				name: "composite replacement leaves are not re-expanded",
				rules: []routing.ModelAliasRule{
					{Pattern: "^friendly$", Replacement: "be:a|be:b"},
					{Pattern: "be:b", Replacement: "be:z"},
				},
				clientModel: "friendly",
				wantRoute:   "be:a|be:b",
				wantLeaves:  []compiledLeaf{{backend: "be", model: "a"}, {backend: "be", model: "b"}},
			},
			{
				name: "registry exact selector is not rewritten by a matching alias",
				rules: []routing.ModelAliasRule{
					{Pattern: "^be:canonical$", Replacement: "other:rewritten"},
				},
				lookup: func(name string) routing.NamedModelMatch {
					if name == "friendly" {
						return routing.NamedModelMatch{BackendID: "be", CanonicalID: "canonical"}
					}
					return routing.NamedModelMatch{}
				},
				clientModel: "friendly",
				wantRoute:   "be:canonical",
				wantLeaves:  []compiledLeaf{{backend: "be", model: "canonical"}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				aliases, err := routing.NewAliasResolver(tc.rules)
				if err != nil {
					t.Fatalf("NewAliasResolver: %v", err)
				}
				lookup := tc.lookup
				if lookup == nil {
					lookup = func(string) routing.NamedModelMatch { return routing.NamedModelMatch{} }
				}
				ctx := routing.WithNamedModelPolicy(context.Background(), routing.NamedModelPolicy{
					Lookup:  lookup,
					Aliases: aliases,
				})
				route := routing.NewPrefixSet(nil).ResolveNamedModel(ctx, tc.clientModel, "be:fallback")
				if route.Origin != routing.RouteOriginNamedModel {
					t.Fatalf("route origin = %q, want named_model (route %+v)", route.Origin, route)
				}
				if route.Selector != tc.wantRoute {
					t.Fatalf("route selector = %q, want single-expansion %q", route.Selector, tc.wantRoute)
				}
				// Non-vacuity: a second expansion would change the route, so
				// equality below really proves withholding.
				if got := aliases.Resolve(route.Selector); got == route.Selector {
					t.Fatalf("test setup vacuous: second expansion of %q leaves it unchanged", route.Selector)
				}

				compileCtx := routing.WithRouteOrigin(ctx, route.Origin)
				sel, err := routing.CompileSelector(route.Selector, routing.AliasesForRouteOrigin(compileCtx, aliases), "")
				if err != nil {
					t.Fatalf("CompileSelector(%q): %v", route.Selector, err)
				}
				assertCompiledLeaves(t, sel, tc.wantLeaves)
			})
		}
	})

	t.Run("raw default route executes the advertised selector exactly once", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name         string
			defaultRoute string
			rules        [][2]string
			wantSelector string
			wantLeaves   []compiledLeaf
		}{
			{
				name:         "chain second hop withheld",
				defaultRoute: "be:a",
				rules: [][2]string{
					{"^be:a$", "be:b"},
					{"^be:b$", "be:c"},
				},
				wantSelector: "be:b",
				wantLeaves:   []compiledLeaf{{backend: "be", model: "b"}},
			},
			{
				name:         "capture group expansion applied once",
				defaultRoute: "be:a",
				rules: [][2]string{
					{"^be:(.*)$", "be:$1-fast"},
				},
				wantSelector: "be:a-fast",
				wantLeaves:   []compiledLeaf{{backend: "be", model: "a-fast"}},
			},
			{
				name:         "composite expansion leaves kept",
				defaultRoute: "be:a",
				rules: [][2]string{
					{"^be:a$", "be:a|be:b"},
					{"be:b", "be:z"},
				},
				wantSelector: "be:a|be:b",
				wantLeaves:   []compiledLeaf{{backend: "be", model: "a"}, {backend: "be", model: "b"}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				res, err := routing.ResolveDefaultRoute(aliasConfig(tc.defaultRoute, tc.rules...), nil)
				if err != nil {
					t.Fatalf("ResolveDefaultRoute: %v", err)
				}
				if res.Selector != tc.wantSelector {
					t.Fatalf("advertised selector = %q, want %q", res.Selector, tc.wantSelector)
				}
				// Non-vacuity: expanding the advertised selector again would
				// change it, so executed == advertised is a real constraint.
				if got := res.Aliases.Resolve(res.Selector); got == res.Selector {
					t.Fatalf("test setup vacuous: second expansion of %q leaves it unchanged", res.Selector)
				}
				// Frontends receive RawSelector; the executor compiles it
				// (origin default, aliases eligible) exactly once.
				ctx := routing.WithRouteOrigin(context.Background(), routing.RouteOriginDefault)
				sel, err := routing.CompileSelector(res.RawSelector, routing.AliasesForRouteOrigin(ctx, res.Aliases), res.DefaultBackend)
				if err != nil {
					t.Fatalf("CompileSelector(%q): %v", res.RawSelector, err)
				}
				assertCompiledLeaves(t, sel, tc.wantLeaves)
			})
		}
	})

	t.Run("explicit selector is expanded once at compile", func(t *testing.T) {
		t.Parallel()
		aliases, err := routing.NewAliasResolver([]routing.ModelAliasRule{
			{Pattern: "^be:a$", Replacement: "be:b"},
			{Pattern: "^be:b$", Replacement: "be:c"},
		})
		if err != nil {
			t.Fatalf("NewAliasResolver: %v", err)
		}
		route := routing.NewPrefixSet([]string{"be"}).ResolveInlineOrDefault("be:a", "be:fallback")
		if route.Origin != routing.RouteOriginExplicit {
			t.Fatalf("route origin = %q, want explicit", route.Origin)
		}
		ctx := routing.WithRouteOrigin(context.Background(), route.Origin)
		sel, err := routing.CompileSelector(route.Selector, routing.AliasesForRouteOrigin(ctx, aliases), "")
		if err != nil {
			t.Fatalf("CompileSelector(%q): %v", route.Selector, err)
		}
		assertCompiledLeaves(t, sel, []compiledLeaf{{backend: "be", model: "b"}})
	})
}
