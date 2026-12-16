package runtimebundle_test

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
	"gopkg.in/yaml.v3"
)

func TestCompileCandidate_PanickedActivationRollsBackStartedResources(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Routing:    config.RoutingConfig{MaxAttempts: 3},
		Continuity: config.ContinuityConfig{InMemory: true},
		Plugins: config.PluginsConfig{
			Backends: []config.PluginConfig{{ID: "openai-responses", Enabled: false}},
		},
	}
	reg := pluginreg.NewRegistry()
	var closed atomic.Int32
	var empty yaml.Node
	_ = yaml.Unmarshal([]byte("{}"), &empty)
	if err := reg.RegisterBackend("probe-close", func(yaml.Node, *http.Client, pluginreg.BackendFactoryDeps) (execbackend.Backend, error) {
		return execbackend.Backend{
			BackendPrefixes: []string{"probe"},
			ModelInventory: modelinventory.StaticProvider{
				Source: modelinventory.SourceStaticBuiltin,
				Models: []modelinventory.Model{{
					CanonicalID: "probe/model",
					NativeID:    "model",
					DisplayName: "Probe",
				}},
			},
			Close: func() error {
				closed.Add(1)
				return nil
			},
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
	cfg.Plugins.Backends = []config.PluginConfig{
		{Kind: "probe-close", ID: "probe", Enabled: true, Config: empty},
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("validate: %v", err)
	}
	ps, err := runtimebundle.NewProcessServices(context.Background(), runtimebundle.ProcessServicesInput{
		Cfg:  cfg,
		Log:  testkit.DiscardLogger(),
		Opts: &runtimebundle.BuildOptions{PluginRegistry: reg},
		Tracing: runtimebundle.ProcessTracing{
			Shutdown: func(context.Context) error { return nil },
		},
	})
	if err != nil {
		t.Fatalf("NewProcessServices: %v", err)
	}
	t.Cleanup(func() { _ = ps.Close() })

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = runtimebundle.CompileCandidateAssembly(context.Background(), runtimebundle.GenerationCompileInput{
			Process: ps,
			Bus:     hooks.New(hooks.Config{}),
			FaultInject: runtimebundle.CandidateFaultInject{
				After: "activate",
				Hook:  func() { panic("candidate compile boom") },
			},
		})
	}()
	if recovered == nil {
		t.Fatal("expected the injected candidate panic to propagate")
	}
	if closed.Load() != 1 {
		t.Fatalf("probe close=%d want 1 after panic rollback", closed.Load())
	}
	if ps.Closed() {
		t.Fatal("process services must survive candidate panic rollback")
	}
}
