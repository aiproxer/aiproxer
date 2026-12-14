package standardplugins

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/metaai"
	"gopkg.in/yaml.v3"
)

func metaAIFactory(t *testing.T, keys UpstreamAPIKeys) pluginreg.BackendFactory {
	t.Helper()
	bundle := EssentialBackendBundle(keys)
	for _, reg := range bundle.Backends {
		if reg.ID == metaai.ID {
			return reg.Factory
		}
	}
	t.Fatal("meta-ai backend not registered in essential bundle")
	return nil
}

func TestMetaAIFactoryUsesEnvironmentKeysOnly(t *testing.T) {
	t.Parallel()
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"muse-spark-1.3","object":"model","created":1715620000,"owned_by":"meta"}]}`)
	}))
	t.Cleanup(srv.Close)

	factory := metaAIFactory(t, UpstreamAPIKeys{MetaAI: []string{"env-secret"}})
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(`base_url: "`+srv.URL+`/v1"`), &node); err != nil {
		t.Fatal(err)
	}
	be, err := factory(*node.Content[0], srv.Client(), pluginreg.BackendFactoryDeps{})
	if err != nil {
		t.Fatal(err)
	}
	if len(be.BackendPrefixes) != 1 || be.BackendPrefixes[0] != metaai.ID {
		t.Fatalf("prefixes = %#v, want [meta-ai]", be.BackendPrefixes)
	}
	if be.ModelInventory == nil {
		t.Fatal("ModelInventory is nil")
	}
	snap, err := be.ModelInventory.LoadModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Models) != 1 || snap.Models[0].CanonicalID != "meta-ai/muse-spark-1.3" {
		t.Fatalf("models = %+v, want [meta-ai/muse-spark-1.3]", snap.Models)
	}
	if gotAuth != "Bearer env-secret" {
		t.Fatalf("inventory Authorization = %q, want Bearer env-secret", gotAuth)
	}
}

func TestMetaAIFactoryRejectsConfiguredAPIKey(t *testing.T) {
	t.Parallel()
	factory := metaAIFactory(t, UpstreamAPIKeys{MetaAI: []string{"env-secret"}})
	var node yaml.Node
	if err := yaml.Unmarshal([]byte("api_key: config-secret\n"), &node); err != nil {
		t.Fatal(err)
	}
	if _, err := factory(*node.Content[0], nil, pluginreg.BackendFactoryDeps{}); err == nil {
		t.Fatal("expected error for literal api_key in backend config")
	}
}

func TestResolveUpstreamAPIKeys_MetaAIRootNumberedSparse(t *testing.T) {
	t.Setenv("META_AI_API_KEY", "m1")
	t.Setenv("META_AI_API_KEY_2", "m2")
	t.Setenv("META_AI_API_KEY_3", "")

	keys := ResolveUpstreamAPIKeysFromEnv()
	if len(keys.MetaAI) != 2 || keys.MetaAI[0] != "m1" || keys.MetaAI[1] != "m2" {
		t.Fatalf("MetaAI keys = %#v, want [m1 m2]", keys.MetaAI)
	}
}

func TestResolveUpstreamAPIKeys_MetaAIRoot1Rejected(t *testing.T) {
	t.Setenv("META_AI_API_KEY", "m1")
	t.Setenv("META_AI_API_KEY_1", "misconfigured")
	t.Setenv("META_AI_API_KEY_2", "m2")

	if _, err := ResolveUpstreamAPIKeysWithPolicy(fakeCredentialEnv{
		values: map[string]string{
			"META_AI_API_KEY":   "m1",
			"META_AI_API_KEY_1": "misconfigured",
			"META_AI_API_KEY_2": "m2",
		},
	}, 20); err == nil {
		t.Fatal("expected root_1 rejection error")
	}
}

type fakeCredentialEnv struct {
	values map[string]string
}

func (e fakeCredentialEnv) Lookup(name string) (string, bool) {
	v, ok := e.values[name]
	return v, ok
}
