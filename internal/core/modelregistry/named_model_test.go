package modelregistry

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
)

func TestBoundViewResolveNamedModel(t *testing.T) {
	t.Parallel()
	models := []BackendModel{
		{BackendID: "primary", CanonicalID: "family/name", NativeID: "native-a"},
		{BackendID: "secondary", CanonicalID: "family/b", NativeID: "family/name"},
		{BackendID: "primary", CanonicalID: "family/ambiguous", NativeID: "native-shared"},
		{BackendID: "secondary", CanonicalID: "family/ambiguous", NativeID: "native-b"},
		{BackendID: "primary", CanonicalID: "family/other", NativeID: "native-shared"},
		{BackendID: "secondary", CanonicalID: "family/c", NativeID: "family/ambiguous"},
	}
	registry, err := newRegistryFromBackendModels(models, nil)
	if err != nil {
		t.Fatal(err)
	}
	view := BoundView{pub: &published{reg: registry}}
	for _, tc := range []struct {
		name string
		want routing.NamedModelMatch
	}{
		{"family/name", routing.NamedModelMatch{BackendID: "primary", CanonicalID: "family/name"}},
		{"native-b", routing.NamedModelMatch{BackendID: "secondary", CanonicalID: "family/ambiguous"}},
		{"family/ambiguous", routing.NamedModelMatch{Ambiguous: true}},
		{"native-shared", routing.NamedModelMatch{Ambiguous: true}},
		{"NATIVE-B", routing.NamedModelMatch{}},
	} {
		if got := view.ResolveNamedModel(tc.name); got != tc.want {
			t.Errorf("%s matched %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
