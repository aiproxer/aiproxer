package backendplugin_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/adapter"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/catalog"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/discovery"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/processhost"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/trust"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	bpkit "github.com/aiproxer/aiproxer/internal/testkit/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkplugin "github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"gopkg.in/yaml.v3"
)

// Coexistence constants.
//
// The legacy private-Codex connector and the new official ChatGPT-plan
// connector are two independent connectors with two independent plugin ids.
// While the new connector is under validation both stay usable, and neither may
// answer for the other (requirement 1.6).
const (
	legacyCodexPluginID = "com.aiproxer.backend.codex"
	planPluginID        = "com.aiproxer.backend.openai-chatgpt-plan"

	legacyCodexKind          = "openai-codex"
	legacyCodexAppServerKind = "openai-codex-app-server"
	planKind                 = "openai-chatgpt-plan"
)

// TestCoexistence_OnePluginRootDiscoversLegacyAndNewConnectors proves that a
// single plugin root can carry the legacy private-Codex connector and the new
// official ChatGPT-plan connector side by side: the host discovers two
// manifests with distinct safe ids and distinct plugin ids, and the catalog
// resolves the three export kinds to the connector that actually declares
// them.
func TestCoexistence_OnePluginRootDiscoversLegacyAndNewConnectors(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	t.Parallel()
	root := bpkit.StageCodexAndOpenAIChatGPTPlan(t)

	res, _ := resolveCoexistenceCatalog(t, root)
	if res.CatalogErr != nil {
		t.Fatalf("catalog error: %v", res.CatalogErr)
	}

	// Two manifests, two safe ids, two plugin ids: the shared root must not
	// collapse the two connectors into one plugin.
	if len(res.Discovered) != 2 {
		t.Fatalf("shared root must expose 2 discovered manifests, got %d: %+v", len(res.Discovered), res.Discovered)
	}
	safeIDs := map[string]struct{}{}
	pluginIDs := map[string]struct{}{}
	for _, d := range res.Discovered {
		if d.Status != discovery.StatusDiscovered {
			t.Fatalf("manifest %q status = %q (%s), want discovered", d.ManifestPath, d.Status, d.Reason)
		}
		if _, dup := safeIDs[d.SafeID]; dup {
			t.Fatalf("duplicate discovery safe id %q in the shared root", d.SafeID)
		}
		safeIDs[d.SafeID] = struct{}{}
		if _, dup := pluginIDs[d.Manifest.PluginID]; dup {
			t.Fatalf("duplicate plugin id %q in the shared root", d.Manifest.PluginID)
		}
		pluginIDs[d.Manifest.PluginID] = struct{}{}
	}
	for _, want := range []string{legacyCodexPluginID, planPluginID} {
		if _, ok := pluginIDs[want]; !ok {
			t.Fatalf("shared root must publish plugin id %q, got %v", want, sortedKeys(pluginIDs))
		}
	}

	// Every export kind resolves to the connector that declares it, and no
	// kind is in conflict: the two plugin ids are distinct, so the shared
	// root is not a duplicate-plugin-id conflict.
	wantOwners := map[string]string{
		legacyCodexKind:          legacyCodexPluginID,
		legacyCodexAppServerKind: legacyCodexPluginID,
		planKind:                 planPluginID,
	}
	entries := map[string]catalog.Entry{}
	for _, e := range res.Snapshot.Entries {
		if e.ExportKind == "" {
			continue
		}
		if e.State == catalog.StateConflict {
			t.Fatalf("shared root must not produce a catalog conflict: %+v", e)
		}
		entries[e.ExportKind] = e
	}
	for kind, owner := range wantOwners {
		e, ok := entries[kind]
		if !ok {
			t.Fatalf("kind %q not discovered in the shared root, got %v", kind, sortedEntries(entries))
		}
		if e.State != catalog.StateDiscovered {
			t.Fatalf("kind %q state = %q (%s), want discovered", kind, e.State, e.Reason)
		}
		if e.PluginID != owner {
			t.Fatalf("kind %q resolved to plugin id %q, want %q", kind, e.PluginID, owner)
		}
	}
	if len(entries) != len(wantOwners) {
		t.Fatalf("shared root must expose exactly %d export kinds, got %v", len(wantOwners), sortedEntries(entries))
	}
}

// TestCoexistence_OnePluginRootConfiguresBothConnectorsWithoutAliasing drives
// the real staged executables through the host's discover→trust→catalog→
// install→activate→configure path and proves that the two connectors stay
// separate: the new factory is served by the new connector, the legacy
// factories stay served by the legacy connector, and configuring the new
// factory never reaches the legacy connector.
//
// This configuration names no registration store, so the new connector's
// attempt ends in one explicit pre-I/O failure with no fabricated output. This
// test proves discovery and configuration, not inference (the execution slice
// is proven by the host integration test next to this file).
//
// Nothing legacy is removed, disabled or redirected here: the legacy staging
// and the legacy exports stay exactly as they are while the migration gate is
// still pending (requirement 12.1).
func TestCoexistence_OnePluginRootConfiguresBothConnectorsWithoutAliasing(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	t.Parallel()
	root := bpkit.StageCodexAndOpenAIChatGPTPlan(t)

	res, reg := resolveCoexistenceCatalog(t, root)
	if res.CatalogErr != nil {
		t.Fatalf("catalog error: %v", res.CatalogErr)
	}

	// The two connectors are bound to two different executables: the new
	// factory can never be served by the legacy binary.
	planExport := installableExport(t, res.Installable, planKind)
	legacyExport := installableExport(t, res.Installable, legacyCodexKind)
	if planExport.Manifest.PluginID != planPluginID {
		t.Fatalf("kind %q manifest plugin id = %q, want %q", planKind, planExport.Manifest.PluginID, planPluginID)
	}
	if legacyExport.Manifest.PluginID != legacyCodexPluginID {
		t.Fatalf("kind %q manifest plugin id = %q, want %q", legacyCodexKind, legacyExport.Manifest.PluginID, legacyCodexPluginID)
	}
	if planExport.Artifact.DigestHex == legacyExport.Artifact.DigestHex {
		t.Fatal("the new factory and the legacy factory are bound to the same executable")
	}

	host := processhost.NewHost(processhost.Config{})
	t.Cleanup(func() { _ = host.Close() })
	if err := runtimebundle.InstallDiscoveredExports(reg, host, res.Installable, runtimebundle.DiscoveredInstallOptions{}); err != nil {
		t.Fatalf("install discovered exports: %v", err)
	}
	for _, kind := range []string{planKind, legacyCodexKind, legacyCodexAppServerKind} {
		if !reg.HasBackend(kind) {
			t.Fatalf("kind %q must stay registered in the shared root", kind)
		}
	}

	// Configure the new factory through the real staged executable. The host
	// compares the live runtime descriptor with the staged manifest before it
	// publishes the instance, so a successful activation proves the new
	// connector (and not the legacy one, whose descriptor declares two
	// factories under a different plugin id) serves the new kind.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	planBackend := buildCoexistenceBackend(t, reg, planKind, "plan-1", "{}\n")
	if !slices.Contains(planBackend.BackendPrefixes, planKind) {
		t.Fatalf("configured backend prefixes = %v, want %q", planBackend.BackendPrefixes, planKind)
	}
	for _, legacy := range []string{legacyCodexKind, legacyCodexAppServerKind} {
		if slices.Contains(planBackend.BackendPrefixes, legacy) {
			t.Fatalf("the new factory must not alias the legacy kind %q", legacy)
		}
	}
	if hasCapability(planBackend, aipapi.CapabilityVision) {
		t.Fatal("the new factory must be served by the new connector, which advertises no vision capability")
	}

	// The legacy factories stay independently usable: the legacy connector
	// still configures from the same shared root, and the host accepts its
	// runtime descriptor against the legacy manifest.
	legacyBackend := buildCoexistenceBackend(t, reg, legacyCodexAppServerKind, "legacy-1", "catalog_enabled: false\n")
	if !slices.Contains(legacyBackend.BackendPrefixes, legacyCodexAppServerKind) {
		t.Fatalf("configured legacy backend prefixes = %v, want %q", legacyBackend.BackendPrefixes, legacyCodexAppServerKind)
	}
	if slices.Contains(legacyBackend.BackendPrefixes, planKind) {
		t.Fatalf("the legacy factory must not alias the new kind %q", planKind)
	}
	if !hasCapability(legacyBackend, aipapi.CapabilityVision) {
		t.Fatal("the legacy factory must be served by the legacy connector, which advertises a vision capability")
	}

	// Honest execution expectation: this instance names no registration
	// store, so the attempt ends in one explicit pre-I/O failure and
	// fabricates no output at all.
	stream, err := openPlanConnector(ctx, t, planBackend, aipapi.Call{
		ID:         "coexistence-plan",
		Session:    aipapi.SessionRef{ALegID: "aleg"},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIResponses},
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}, routing.AttemptCandidate{
		Primary: routing.Primary{Backend: "plan-1", Model: planKind + "/gpt-5"},
		Key:     "plan-1:" + planKind + "/gpt-5",
	})
	if err != nil {
		t.Fatalf("open new factory: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	var events int
	var terminalErr error
	for {
		_, recvErr := stream.Recv(ctx)
		if recvErr != nil {
			if errors.Is(recvErr, io.EOF) {
				t.Fatal("the new factory must fail explicitly, not end the stream without a verdict")
			}
			terminalErr = recvErr
			break
		}
		events++
	}
	if events != 0 {
		t.Fatalf("the new factory fabricated %d event(s); it must produce none", events)
	}
	// The attempt must end in the connector's own explicit, non-retryable
	// pre-output refusal. A cancellation or a deadline would also end the
	// stream with an error, so those are rejected explicitly: they would
	// satisfy "some error arrived" without proving the connector refused.
	if errors.Is(terminalErr, context.Canceled) || errors.Is(terminalErr, context.DeadlineExceeded) {
		t.Fatalf("the attempt ended with %v; the connector must fail explicitly, not by cancellation or timeout", terminalErr)
	}
	var classified *adapter.ClassifiedError
	if !errors.As(terminalErr, &classified) {
		t.Fatalf("the attempt must end in a classified plugin failure, got %T: %v", terminalErr, terminalErr)
	}
	if classified.Code != string(sdkplugin.ErrorCodeFailedPrecondition) {
		t.Errorf("the missing-registration refusal must carry failed_precondition, got %q", classified.Code)
	}
	if classified.Retryable {
		t.Errorf("the explicit connector failure must not be retryable: %+v", classified)
	}
	if classified.OutputCommitted {
		t.Errorf("the explicit connector failure must not report committed output: %+v", classified)
	}
}

// resolveCoexistenceCatalog runs the host's shared discover→trust→catalog path
// over the coexistence root and returns the resolution with a registry that
// carries the standard builtins.
func resolveCoexistenceCatalog(t *testing.T, root string) (runtimebundle.PluginCatalogResolution, *pluginreg.Registry) {
	t.Helper()
	reg := pluginreg.NewRegistry()
	if err := standardplugins.InstallEssentialBackendsOn(reg, standardplugins.UpstreamAPIKeys{}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Plugins: config.PluginsConfig{
			BackendDiscovery: config.BackendDiscoveryConfig{
				Enabled:         true,
				Paths:           []string{root},
				DevelopmentMode: true,
			},
		},
	}
	res, err := runtimebundle.ResolvePluginCatalog(cfg, reg, t.TempDir())
	closeStagedArtifactsAtCleanup(t, res)
	if err != nil {
		t.Fatalf("resolve plugin catalog: %v", err)
	}
	return res, reg
}

// closeStagedArtifactsAtCleanup closes every verified artifact a catalog
// resolution holds when the test ends. It registers after the staging
// TempDir cleanup and before callers register host and backend cleanups,
// so LIFO cleanup order is: backends, process host (reaps connectors and
// releases their launch handles), these artifacts, then TempDir removal.
// A Windows protected-staging handle has no delete share and blocks that
// removal until it is closed. Artifacts live for the whole test, not one
// backend build, so a restarted connector can launch from them again.
func closeStagedArtifactsAtCleanup(t *testing.T, res runtimebundle.PluginCatalogResolution) {
	t.Helper()
	seen := make(map[*trust.VerifiedArtifact]struct{})
	var artifacts []*trust.VerifiedArtifact
	collect := func(artifact *trust.VerifiedArtifact) {
		if artifact == nil {
			return
		}
		if _, dup := seen[artifact]; dup {
			return
		}
		seen[artifact] = struct{}{}
		artifacts = append(artifacts, artifact)
	}
	for _, tr := range res.TrustBySafe {
		collect(tr.Artifact)
	}
	for _, exp := range res.Installable {
		collect(exp.Artifact)
	}
	if len(artifacts) == 0 {
		return
	}
	t.Cleanup(func() {
		for _, artifact := range artifacts {
			if err := artifact.Close(); err != nil {
				t.Errorf("close verified artifact %q: %v", artifact.DigestHex, err)
			}
		}
	})
}

// TestResolveCoexistenceCatalog_ReleasesVerifiedArtifactsAtTestCleanup proves
// the catalog helper releases every verified artifact handle when the test
// ends. On Windows the protected-staging handle is opened without a delete
// share, so the staging TempDir cannot be removed until the handle is closed;
// a leaked handle fails TempDir cleanup even when no connector was launched.
func TestResolveCoexistenceCatalog_ReleasesVerifiedArtifactsAtTestCleanup(t *testing.T) {
	if testing.Short() {
		t.Skip("skipped in short mode (slow); run without -short for full coverage")
	}
	t.Parallel()
	var artifacts []*trust.VerifiedArtifact
	t.Run("discover", func(t *testing.T) {
		root := bpkit.StageOpenAIChatGPTPlan(t)
		res, _ := resolveCoexistenceCatalog(t, root)
		if res.CatalogErr != nil {
			t.Fatalf("catalog error: %v", res.CatalogErr)
		}
		seen := make(map[*trust.VerifiedArtifact]struct{})
		for _, exp := range res.Installable {
			if exp.Artifact == nil {
				t.Fatal("installable export carries no verified artifact")
			}
			if _, dup := seen[exp.Artifact]; dup {
				continue
			}
			seen[exp.Artifact] = struct{}{}
			artifacts = append(artifacts, exp.Artifact)
		}
		if len(artifacts) == 0 {
			t.Fatal("resolution holds no verified artifacts")
		}
		for i, artifact := range artifacts {
			if artifact.OpenFile() == nil {
				t.Fatalf("verified artifact %d handle is not held during the test", i)
			}
		}
	})
	if len(artifacts) == 0 {
		t.Fatal("the discover subtest captured no verified artifacts")
	}
	for i, artifact := range artifacts {
		if artifact.OpenFile() != nil {
			t.Fatalf("verified artifact %d handle still open after subtest cleanup; Windows staging removal would fail", i)
		}
		if artifact.StagedPath == "" {
			continue
		}
		stagingDir := filepath.Dir(artifact.StagedPath)
		if _, err := os.Stat(stagingDir); !os.IsNotExist(err) {
			t.Fatalf("protected staging dir %q still present after subtest cleanup: %v", stagingDir, err)
		}
	}
}

// installableExport returns the installable export of one kind.
func installableExport(t *testing.T, exports []runtimebundle.ValidatedExport, kind string) runtimebundle.ValidatedExport {
	t.Helper()
	for _, exp := range exports {
		if exp.Kind == kind {
			return exp
		}
	}
	t.Fatalf("kind %q is not installable", kind)
	return runtimebundle.ValidatedExport{}
}

// buildCoexistenceBackend configures one discovered factory for real: the
// staged connector process is launched, peer-authenticated and configured over
// the backend-plugin ABI.
func buildCoexistenceBackend(t *testing.T, reg *pluginreg.Registry, kind, instanceID, configYAML string) execbackend.Backend {
	t.Helper()
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(configYAML), &node); err != nil {
		t.Fatal(err)
	}
	res, err := reg.BuildBackendWithLifecycle(kind, instanceID, node, http.DefaultClient, pluginreg.BackendFactoryDeps{})
	if err != nil {
		t.Fatalf("configure %q: %v", kind, err)
	}
	t.Cleanup(func() {
		if res.Cleanup != nil {
			_ = res.Cleanup()
		}
	})
	return res.Backend
}

// planConnectorProjectionTarget builds the projection target the executor builds
// for this candidate: effective caps, replay support, and the connector's exact
// residual-extension declarations.
func planConnectorProjectionTarget(ctx context.Context, t *testing.T, backend execbackend.Backend, call aipapi.Call, cand routing.AttemptCandidate) aipapi.LegacyProjectionTarget {
	t.Helper()
	caps := backend.Caps
	if backend.ResolveCaps != nil {
		caps = backend.ResolveCaps(ctx, call, cand)
	}
	replay := backend.ReplaySupport
	if backend.ResolveReplaySupport != nil {
		replay = backend.ResolveReplaySupport(ctx, call, cand)
	}
	dialect := backend.DialectSupport
	if backend.ResolveDialectSupport != nil {
		dialect = backend.ResolveDialectSupport(ctx, call, cand)
	}
	target := aipapi.LegacyProjectionTargetFromCaps(caps, replay)
	target.SupportedExtensions = append([]aipapi.ExtensionRequirement(nil), dialect.ExtensionTypes...)
	return target
}

// adaptPlanCallToConnector applies production's own candidate adaptation to a
// clone: the staged plan connector deliberately does not advertise ordered_items,
// so core projects the item trajectory onto the connector's message authority
// before ABI encoding. These tests call Backend.Open directly and must apply the
// same seam instead of expecting the connector to accept an unnegotiated ABI.
func adaptPlanCallToConnector(ctx context.Context, t *testing.T, backend execbackend.Backend, call aipapi.Call, cand routing.AttemptCandidate) aipapi.Call {
	t.Helper()
	target := planConnectorProjectionTarget(ctx, t, backend, call, cand)
	adapted, err := aipapi.AdaptCallForCandidate(aipapi.CloneCall(call), target)
	if err != nil {
		t.Fatalf("adapt the decoded call onto the connector's declared authority: %v", err)
	}
	if err := adapted.Validate(); err != nil {
		t.Fatalf("the adapted call is not canonical: %v", err)
	}
	return adapted
}

func openPlanConnector(ctx context.Context, t *testing.T, backend execbackend.Backend, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
	t.Helper()
	return backend.Open(ctx, adaptPlanCallToConnector(ctx, t, backend, call, cand), cand)
}

// hasCapability reports whether a configured backend advertises a capability.
func hasCapability(backend execbackend.Backend, capability aipapi.Capability) bool {
	_, ok := backend.Caps[capability]
	return ok
}

// sortedKeys returns the sorted keys of a string set.
func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// sortedEntries returns the sorted export kinds of a catalog entry map.
func sortedEntries(entries map[string]catalog.Entry) []string {
	out := make([]string, 0, len(entries))
	for k := range entries {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
