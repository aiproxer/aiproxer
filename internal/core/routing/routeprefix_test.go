package routing

import (
	"context"
	"slices"
	"testing"
)

func TestPrefixSet_ResolveInlineOrDefault(t *testing.T) {
	t.Parallel()
	prefixes := NewPrefixSet([]string{"backend", "other"})
	cases := []struct {
		name         string
		model        string
		defaultRoute string
		want         string
	}{
		{name: "single known prefix", model: "backend:model", defaultRoute: "backend:default", want: "backend:model"},
		{name: "single unknown prefix", model: "forbidden:model", defaultRoute: "backend:default", want: "backend:default"},
		{name: "all-known weighted composite", model: "[weight=2]backend:m1^[weight=1]other:m2", defaultRoute: "backend:default", want: "[weight=2]backend:m1^[weight=1]other:m2"},
		{name: "composite with forbidden leaf falls back", model: "backend:m1|forbidden:m2", defaultRoute: "backend:default", want: "backend:default"},
		{name: "weighted composite with forbidden leaf falls back", model: "[weight=2]backend:m1^[weight=1]forbidden:m2", defaultRoute: "backend:default", want: "backend:default"},
		{name: "embedded model-only leaf stays explicit", model: "backend:m1|plain-model", defaultRoute: "backend:default", want: "backend:m1|plain-model"},
		{name: "global parameter weighted composite", model: "{session_sticky}[weight=2]backend:m1^[weight=1]other:m2", defaultRoute: "backend:default", want: "{session_sticky}[weight=2]backend:m1^[weight=1]other:m2"},
		{name: "global parameter composite with forbidden leaf falls back", model: "{session_sticky}backend:m1|forbidden:m2", defaultRoute: "backend:default", want: "backend:default"},
		{name: "bare model uses default", model: "plain-model", defaultRoute: "backend:default", want: "backend:default"},
		{name: "malformed selector with known leading prefix falls back", model: "backend:m1|", defaultRoute: "backend:default", want: "backend:default"},
		{name: "malformed selector with forbidden leading prefix falls back", model: "forbidden:m1|", defaultRoute: "backend:default", want: "backend:default"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := prefixes.ResolveInlineOrDefault(tc.model, tc.defaultRoute)
			if got.Selector != tc.want {
				t.Fatalf("ResolveInlineOrDefault(%q, %q) = %q want %q", tc.model, tc.defaultRoute, got.Selector, tc.want)
			}
		})
	}
}

func TestPrefixSet_AllowsSelector(t *testing.T) {
	t.Parallel()
	prefixes := NewPrefixSet([]string{"backend", "other"})
	cases := []struct {
		name     string
		selector string
		want     bool
	}{
		{name: "single allowed", selector: "backend:model", want: true},
		{name: "single forbidden", selector: "forbidden:model", want: false},
		{name: "weighted composite allowed leaves", selector: "[weight=2]backend:m1^[weight=1]other:m2", want: true},
		{name: "weighted composite forbidden leaf", selector: "[weight=2]backend:m1^[weight=1]forbidden:m2", want: false},
		{name: "failover composite forbidden leaf", selector: "backend:m1|forbidden:m2", want: false},
		{name: "parallel composite forbidden leaf", selector: "backend:m1!forbidden:m2", want: false},
		{name: "thinker hybrid allowed leaves", selector: "[thinker]backend:m1^other:m2!backend:m3", want: true},
		{name: "global parameter weighted composite allowed leaves", selector: "{session_sticky}[weight=2]backend:m1^[weight=1]other:m2", want: true},
		{name: "global parameter composite forbidden leaf", selector: "{session_sticky}backend:m1|forbidden:m2", want: false},
		{name: "model only rejected", selector: "plain-model", want: false},
		{name: "embedded model only leaf stays default-routed", selector: "backend:m1|plain-model", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := prefixes.AllowsSelector(tc.selector); got != tc.want {
				t.Fatalf("AllowsSelector(%q) = %v want %v", tc.selector, got, tc.want)
			}
		})
	}
}

func TestPrefixSet_ModelOnlyLeafUsesDefaultBackendWithoutRegistryLookup(t *testing.T) {
	t.Parallel()
	lookups := 0
	ctx := WithNamedModelPolicy(context.Background(), NamedModelPolicy{
		Lookup: func(name string) NamedModelMatch {
			lookups++
			return NamedModelMatch{BackendID: "forbidden", CanonicalID: name}
		},
	})
	prefixes := NewPrefixSet([]string{"backend"})
	route := prefixes.ResolveNamedModel(ctx, "backend:m1|plain-model", "backend:default")
	if route.Origin != RouteOriginExplicit || route.Selector != "backend:m1|plain-model" {
		t.Fatalf("route = %+v, want explicit composite", route)
	}
	if lookups != 0 {
		t.Fatalf("named model lookup called %d times, want explicit composite bypass", lookups)
	}
	sel, err := CompileSelector(route.Selector, nil, "backend")
	if err != nil {
		t.Fatal(err)
	}
	leaves := routeLeaves(sel)
	if len(leaves) != 2 || leaves[0].Backend != "backend" || leaves[1].Backend != "backend" || leaves[1].Model != "plain-model" {
		t.Fatalf("leaves = %+v, want backend:m1 and backend:plain-model", leaves)
	}
}

func TestFilterRoutePrefixes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input []string
		want  []string
	}{
		{name: "empty input", input: nil, want: []string{}},
		{name: "trims whitespace", input: []string{"  openai-codex  ", "anthropic"}, want: []string{"anthropic", "openai-codex"}},
		{name: "drops empty", input: []string{"", "openai-codex", "   "}, want: []string{"openai-codex"}},
		{name: "drops colon-bearing prefix", input: []string{"openai-codex", "foo:bar"}, want: []string{"openai-codex"}},
		{name: "drops slash-bearing prefix", input: []string{"openai-codex", "foo/bar"}, want: []string{"openai-codex"}},
		{name: "dedups", input: []string{"openai-codex", "anthropic", "openai-codex"}, want: []string{"anthropic", "openai-codex"}},
		{name: "sorted output", input: []string{"ollama", "anthropic", "gemini"}, want: []string{"anthropic", "gemini", "ollama"}},
		{name: "all invalid", input: []string{"", ":", "/", "  "}, want: []string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := FilterRoutePrefixes(tt.input)
			if !slices.Equal(got, tt.want) {
				t.Errorf("FilterRoutePrefixes(%v) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}
