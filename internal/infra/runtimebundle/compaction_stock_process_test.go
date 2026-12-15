package runtimebundle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	corestate "github.com/aiproxer/aiproxer/internal/core/state"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/internal/testkit/localstubreg"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
	"github.com/stretchr/testify/require"
)

func TestStockProcessUsesSelectedCompactionRegistry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := func() time.Time { return time.Unix(1_700_000_000, 0).UTC() }
	reg := pluginreg.NewRegistry()
	if err := standardplugins.InstallStandardBundleOn(reg, standardplugins.UpstreamAPIKeys{}); err != nil {
		t.Fatal(err)
	}
	ps, err := NewProcessServices(ctx, ProcessServicesInput{
		Cfg:  testProcessServicesOwnershipConfig(),
		Log:  testkit.DiscardLogger(),
		Opts: &BuildOptions{PluginRegistry: reg, Testing: TestingOptions{Clock: now}},
	})
	if err != nil {
		t.Fatalf("construct stock process: %v", err)
	}
	t.Cleanup(func() {
		if err := ps.Close(); err != nil {
			t.Error(err)
		}
	})
	requireStockCompactionSelector(t, ps.ExtensionState)
}

func requireStockCompactionSelector(t *testing.T, store aipstate.Store) json.RawMessage {
	t.Helper()
	ctx := t.Context()
	const ns = "aip.compaction-continuity/branch-coordinator/v1"
	var raw json.RawMessage
	found, expiry, err := corestate.GetMemWithDeadline(ctx, store, aipstate.ScopeGlobal, ns, "process", &raw)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("stock process did not select a compaction registry")
	}
	var selector struct {
		Version int `json:"version"`
		Slots   int `json:"slots"`
	}
	if err := json.Unmarshal(raw, &selector); err != nil {
		t.Fatal(err)
	}
	if selector.Version != 2 || selector.Slots != 1024 || !expiry.IsZero() {
		t.Fatalf("stock process selector = %+v, deadline = %v", selector, expiry)
	}
	return raw
}

func TestStockCompactionHostReloadKeepsProcessRegistry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "compaction.yaml")
	write := func(attempts int) {
		t.Helper()
		raw := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
routing:
  max_attempts: %d
  default_route: "reload-stub:stub-default"
continuity:
  in_memory: true
  store: memory
plugins:
  frontends:
    - id: openai-responses
      enabled: true
  backends:
    - kind: local-stub
      id: reload-stub
      enabled: true
      config:
        text: "stock reload"
        input_tokens: 1
        output_tokens: 1
  features:
    - id: compaction-continuity
      enabled: true
      config:
        extractor:
          enabled: true
          route: inherit
`, attempts)
		next := path + ".next"
		require.NoError(t, os.WriteFile(next, []byte(raw), 0o600))
		require.NoError(t, os.Rename(next, path))
	}
	write(3)
	var refused bool
	host, err := BuildHost(ctx, BuildHostInput{
		ConfigPath: path, LogWriter: io.Discard, RegistrySetup: localstubreg.RegisterInProcess,
		HandlerComposer: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
			if cfg.Routing.MaxAttempts == 5 {
				refused = true
				return nil, errors.New("fixture refuses candidate handler")
			}
			return stubHandlerComposer(ctx, cfg, log, in)
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, host.Close(closeCtx))
	})

	process := host.process
	store, scheduler, features := process.ExtensionState, process.BackgroundAux, process.StandardFeatures
	require.NotNil(t, scheduler)
	require.NotNil(t, features)
	raw := requireStockCompactionSelector(t, store)
	assertBorrowed := func() {
		t.Helper()
		require.Same(t, process, host.process)
		require.Same(t, scheduler, host.process.BackgroundAux)
		require.Same(t, features, host.process.StandardFeatures)
		require.Same(t, store, host.process.ExtensionState)
		require.Equal(t, raw, requireStockCompactionSelector(t, store))
	}

	initial := host.ActiveGenerationID()
	write(4)
	trigger := sdkreload.Trigger{Kind: sdkreload.TriggerAPI}
	result := host.Reload(ctx, trigger)
	require.Equal(t, sdkreload.ResultPublished, result.Category, "%+v", result)
	published := host.ActiveGenerationID()
	require.Greater(t, published, initial)
	assertBorrowed()

	write(5)
	result = host.Reload(ctx, trigger)
	require.True(t, refused, "%+v", result)
	require.NotEqual(t, sdkreload.ResultPublished, result.Category, "%+v", result)
	require.Equal(t, published, host.ActiveGenerationID())
	assertBorrowed()
}
