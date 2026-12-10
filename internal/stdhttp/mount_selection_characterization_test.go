package stdhttp

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"gopkg.in/yaml.v3"
)

func TestMountSelectionCharacterization_SnapshotAndStableGroups(t *testing.T) {
	child := &yaml.Node{Kind: yaml.ScalarNode, Value: "before"}
	plugins := []config.PluginConfig{
		{Kind: " gemini ", ID: "g1", Enabled: true},
		{Kind: "alpha", ID: "a1", Enabled: true},
		{Kind: "missing", ID: "disabled"},
		{ID: " beta ", Enabled: true, Config: yaml.Node{Kind: yaml.SequenceNode, Content: []*yaml.Node{child}}},
		{Kind: "gemini", ID: "g2", Enabled: true},
		{Kind: "alpha", ID: "a2", Enabled: true},
	}
	reg := pluginreg.NewRegistry()
	var got []string
	for _, kind := range []string{"alpha", "beta", "gemini"} {
		if err := reg.RegisterFrontend(kind, func(_ *http.ServeMux, opts aipsdk.FrontendMountOptions) error {
			got = append(got, opts.FrontendInstanceID)
			if len(got) == 1 {
				for i := range plugins {
					plugins[i].ID = "changed"
					plugins[i].Kind = "missing"
					plugins[i].Enabled = false
				}
				child.Value = "after"
			}
			if opts.FrontendInstanceID == "beta" && (len(opts.PluginCfg.Content) != 1 || opts.PluginCfg.Content[0] != child || opts.PluginCfg.Content[0].Value != "after") {
				t.Fatal("nested YAML must remain shallow-aliased")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	err := MountBundledFrontends(MountBundledFrontendsInput{Mux: http.NewServeMux(), Frontends: HTTPFrontendInput{
		Plugins: plugins, Registry: reg, Executor: testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "ok", nil),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a1", "beta", "a2", "g1", "g2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}
