package authorityattribution_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authorityattribution"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func expectedPrincipalKey(v scope.Value) string {
	encode := func(value scope.Value) string {
		if value.IsUnknown() {
			return "u"
		}
		return "k:" + url.QueryEscape(value.String())
	}
	fields := []struct {
		name  string
		value scope.Value
	}{
		{"principal", v},
		{"credential", scope.Unknown()},
		{"tenant", scope.Unknown()},
		{"organization", scope.Unknown()},
		{"workspace", scope.Unknown()},
		{"project", scope.Unknown()},
		{"department", scope.Unknown()},
		{"cost_center", scope.Unknown()},
		{"backend", scope.Unknown()},
		{"model", scope.Unknown()},
		{"route", scope.Unknown()},
	}
	parts := make([]string, 0, len(fields))
	for _, field := range fields {
		parts = append(parts, field.name+"="+encode(field.value))
	}
	return strings.Join(parts, "|")
}

func TestDimensionsKeyMatchesQueryEscapeForBoundaryBytes(t *testing.T) {
	t.Parallel()
	cases := []string{
		"",
		"alice",
		"AZaz09-_.~",
		"a b",
		"a+b",
		"a%b",
		"a/b",
		"a?b=c&d",
		"a!b*c'd(e)f",
		"café",
		"\x00",
		"\x01\x1f\x7f",
		"\x80\xff",
		"a~b-c_d.e",
	}
	for i := 0; i < 256; i++ {
		cases = append(cases, fmt.Sprintf("x%cy", byte(i)))
	}
	for _, value := range cases {
		dims := authorityattribution.Dimensions{Principal: scope.Known(value)}
		if got, want := string(dims.Key()), expectedPrincipalKey(scope.Known(value)); got != want {
			t.Fatalf("key for %q = %q, want %q", value, got, want)
		}
	}
	if got, want := string(authorityattribution.Dimensions{}.Key()), expectedPrincipalKey(scope.Unknown()); got != want {
		t.Fatalf("unknown key = %q, want %q", got, want)
	}
}

func TestDimensionsEqual(t *testing.T) {
	t.Parallel()
	base := authorityattribution.Dimensions{
		Principal:    scope.Known("alice"),
		Tenant:       scope.Known("tenant"),
		Backend:      scope.Known("backend"),
		PolicyLabels: map[string]scope.Value{"region": scope.Known("eu")},
	}
	if !base.Equal(base) {
		t.Fatal("identical dimensions must be equal")
	}
	cases := []struct {
		name   string
		mutate func(d *authorityattribution.Dimensions)
	}{
		{"principal", func(d *authorityattribution.Dimensions) { d.Principal = scope.Known("bob") }},
		{"credential", func(d *authorityattribution.Dimensions) { d.Credential = scope.Known("cred") }},
		{"tenant", func(d *authorityattribution.Dimensions) { d.Tenant = scope.Unknown() }},
		{"organization", func(d *authorityattribution.Dimensions) { d.Organization = scope.Known("org") }},
		{"workspace", func(d *authorityattribution.Dimensions) { d.Workspace = scope.Known("ws") }},
		{"project", func(d *authorityattribution.Dimensions) { d.Project = scope.Known("proj") }},
		{"department", func(d *authorityattribution.Dimensions) { d.Department = scope.Known("dept") }},
		{"cost center", func(d *authorityattribution.Dimensions) { d.CostCenter = scope.Known("cc") }},
		{"backend", func(d *authorityattribution.Dimensions) { d.Backend = scope.Known("other") }},
		{"model", func(d *authorityattribution.Dimensions) { d.Model = scope.Known("model") }},
		{"route", func(d *authorityattribution.Dimensions) { d.Route = scope.Known("route") }},
		{"label value", func(d *authorityattribution.Dimensions) {
			d.PolicyLabels = map[string]scope.Value{"region": scope.Known("us")}
		}},
		{"label missing", func(d *authorityattribution.Dimensions) { d.PolicyLabels = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			next := base
			tc.mutate(&next)
			if base.Equal(next) {
				t.Fatalf("dimensions differing in %s must not be equal", tc.name)
			}
		})
	}
	if !(authorityattribution.Dimensions{}).Equal(authorityattribution.Dimensions{PolicyLabels: map[string]scope.Value{}}) {
		t.Fatal("nil and empty policy labels must be equal")
	}
	staleUnknown := authorityattribution.Dimensions{Principal: scope.Value{Known: false, Value: "alice"}}
	if staleUnknown.Equal(authorityattribution.Dimensions{}) {
		t.Fatal("unknown value carrying a stale string must differ from plain unknown")
	}
}
