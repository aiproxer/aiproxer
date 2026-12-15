package backendplugin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/processhost"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	bpkit "github.com/aiproxer/aiproxer/internal/testkit/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"gopkg.in/yaml.v3"
)

// TestHostIntegration_OpenAIChatGPTPlanReferenceSurvivesExecutableRelocation
// proves the staged test-only connector carries its reference endpoint inside
// the executable alone: only the executable (and the discovery manifest that
// names its digest) is relocated to a fresh root, with no sidecar file beside
// it, and the provider request still reaches this test's isolated reference
// server. On Windows the trust layer stages exactly such a lone
// digest-named copy, so a sidecar-dependent fixture exits before dialing its
// channel there.
func TestHostIntegration_OpenAIChatGPTPlanReferenceSurvivesExecutableRelocation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	t.Parallel()
	reference := newPlanHostReference(t)
	storePath := stagePlanHostStore(t)
	root := bpkit.StageOpenAIChatGPTPlanReference(t, reference.URL())
	relocated := relocatePlanExecutableOnly(t, root)

	res, reg := resolveCoexistenceCatalog(t, relocated)
	if res.CatalogErr != nil {
		t.Fatalf("catalog error: %v", res.CatalogErr)
	}
	host := processhost.NewHost(processhost.Config{})
	t.Cleanup(func() { _ = host.Close() })
	if err := runtimebundle.InstallDiscoveredExports(reg, host, res.Installable, runtimebundle.DiscoveredInstallOptions{}); err != nil {
		t.Fatalf("install discovered exports: %v", err)
	}

	instanceConfig, err := yaml.Marshal(map[string]string{
		"profile_store_path": storePath,
	})
	if err != nil {
		t.Fatalf("marshal instance config: %v", err)
	}
	var node yaml.Node
	if err := yaml.Unmarshal(instanceConfig, &node); err != nil {
		t.Fatalf("unmarshal instance config: %v", err)
	}
	buildCtx, cancelBuild := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelBuild()
	built, err := reg.BuildBackendWithLifecycleContext(buildCtx, planKind, "plan-relocated", node, http.DefaultClient, pluginreg.BackendFactoryDeps{})
	if err != nil {
		t.Fatalf("configure the relocated staged connector: %v", err)
	}
	t.Cleanup(func() {
		if built.Cleanup != nil {
			_ = built.Cleanup()
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	call := aipapi.Call{
		ID:      "plan-host-relocated",
		Session: aipapi.SessionRef{ALegID: "aleg-plan-relocated"},
		Invocation: aipapi.Invocation{
			Operation:    aipapi.OperationOpenAIResponses,
			DeliveryMode: aipapi.DeliveryModeNonStreaming,
		},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello plan"}}}},
	}
	stream, err := openPlanConnector(ctx, t, built.Backend, call, routing.AttemptCandidate{
		Primary: routing.Primary{Backend: "plan-relocated", Model: planKind + "/gpt-5"},
		Key:     "plan-relocated:" + planKind + "/gpt-5",
	})
	if err != nil {
		t.Fatalf("open the relocated staged connector: %v", err)
	}
	collected, err := aipapi.Collect(ctx, stream)
	if err != nil {
		t.Fatalf("collect the relocated connector result: %v", err)
	}
	if got := collected.Text.String(); got != "Hello from the plan." {
		t.Fatalf("downstream text = %q, want the reference provider text %q", got, "Hello from the plan.")
	}
	requests := reference.captured()
	if len(requests) != 1 {
		t.Fatalf("the isolated reference server must observe exactly one request, got %d", len(requests))
	}
	if got := requests[0].Header.Get("Authorization"); got != "Bearer host-test-access-token" {
		t.Fatalf("provider Authorization = %q, want the staged registration's bearer token", got)
	}
}

// relocatePlanExecutableOnly copies only the staged executable named by the
// discovery manifest (plus the manifest itself, which discovery requires)
// into a fresh root. No other file from the staging root travels with it.
func relocatePlanExecutableOnly(t *testing.T, root string) string {
	t.Helper()
	manifestPath := filepath.Join(root, "plugin.backendplugin.json")
	manifestRaw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Executable string `json:"executable"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Executable == "" {
		t.Fatal("staged manifest names no executable")
	}
	dstRoot := bpkit.ConnectorTempDir(t)
	dstBin := filepath.Join(dstRoot, "bin")
	if err := os.MkdirAll(dstBin, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(manifest.Executable)))
	if err != nil {
		t.Fatal(err)
	}
	dstExe := filepath.Join(dstRoot, filepath.FromSlash(manifest.Executable))
	if err := os.WriteFile(dstExe, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstRoot, "plugin.backendplugin.json"), manifestRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dstBin)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(dstExe) {
		t.Fatalf("relocated bin must hold only the executable, got %v", entries)
	}
	return dstRoot
}
