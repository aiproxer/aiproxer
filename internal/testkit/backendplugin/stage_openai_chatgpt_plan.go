package backendplugin

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Staged manifest file names for the coexistence root.
//
// A discovery root may hold more than one manifest: discovery scans the root's
// directory entries for every *.backendplugin.json file and gives each one a
// distinct safe id (the root's base name plus the manifest file name). The
// coexistence root therefore publishes the two connectors under separate file
// names so both are discoverable side by side.
const (
	// codexManifestFileName is the legacy private-Codex manifest file name in
	// the coexistence root.
	codexManifestFileName = "codex.backendplugin.json"
	// openAIChatGPTPlanManifestFileName is the new official ChatGPT-plan
	// manifest file name in the coexistence root.
	openAIChatGPTPlanManifestFileName = "openai-chatgpt-plan.backendplugin.json"
)

// StageOpenAIChatGPTPlan builds connectors/openaichatgptplan into a discovery
// root with a closed manifest exporting the direct-inference factory
// openai-chatgpt-plan (oauth_user, local_only, per_instance).
//
// The manifest mirrors the connector's packaged manifest template
// (connectors/openaichatgptplan/manifest/template.backendplugin.json). The
// connector module's parity suite keeps that template and the runtime
// descriptor in agreement, and the host re-checks the staged manifest against
// the live runtime descriptor at activation, so a posture drift fails the
// activation instead of passing silently.
func StageOpenAIChatGPTPlan(tb testing.TB) (pluginRoot string) {
	tb.Helper()
	root := ConnectorTempDir(tb)
	rel, digest := StageConnectorBinary(tb, root, "connectors/openaichatgptplan", "./cmd/aip-backend-openaichatgptplan", "aip-backend-openaichatgptplan")
	stageOpenAIChatGPTPlanManifest(tb, root, rel, digest)
	return root
}

// StageOpenAIChatGPTPlanReference stages the connector's TEST-ONLY reference
// executable with a local reference endpoint.
//
// The connector's production configuration surface has no endpoint key: the
// selected registration's bearer credential is only ever sent to the documented
// public Responses resource. The staged host integration still needs to observe
// the exact wire request, so it runs the connector's test-only command
// (internal/testcmd) with the endpoint linked into that binary at build time
// (-ldflags -X main.referenceBaseURL=...), after validating here that it is a
// loopback IP-literal origin. The endpoint therefore travels with the
// executable alone when the trust layer stages a digest-named copy of it, and
// no unverified file is written beside the staged artifact after verification.
// Each caller's isolated endpoint produces a distinct binary (variant
// staging builds directly for the call and is never retained in the
// process-wide plain-build cache), so parallel fixtures never share an
// endpoint. The production binary built by StageOpenAIChatGPTPlan is
// unchanged: it carries no linked endpoint and no configuration can set one.
//
// The staged manifest, the ABI surface, the descriptor and the connector
// service are the production ones. Only the endpoint the test observes differs,
// and no YAML or production constructor can reach it.
func StageOpenAIChatGPTPlanReference(tb testing.TB, referenceBaseURL string) (pluginRoot string) {
	tb.Helper()
	reference, err := validateLoopbackReferenceBaseURL(referenceBaseURL)
	if err != nil {
		tb.Fatalf("StageOpenAIChatGPTPlanReference: %v", err)
	}
	root := ConnectorTempDir(tb)
	ldflags := "-w -X main.referenceBaseURL=" + reference
	rel, digest := stageConnectorBinaryWithLdflags(tb, root, "connectors/openaichatgptplan", "./internal/testcmd", "aip-backend-openaichatgptplan", ldflags)
	stageOpenAIChatGPTPlanManifest(tb, root, rel, digest)
	return root
}

// validateLoopbackReferenceBaseURL admits only a bare loopback IP-literal
// origin (http or https, no user, path, query or fragment). It mirrors the
// connector transport's own reference-endpoint validator, narrowed to
// loopback: a fixture must never bake a non-local endpoint into a staged
// binary that carries a registration credential. The returned value contains
// no whitespace or quotes, so it is safe to carry in a single -ldflags
// argument.
func validateLoopbackReferenceBaseURL(referenceBaseURL string) (string, error) {
	trimmed := strings.TrimSpace(referenceBaseURL)
	if trimmed == "" {
		return "", fmt.Errorf("the reference base URL is empty")
	}
	if strings.ContainsAny(trimmed, " \t\r\n\"'") {
		return "", fmt.Errorf("the reference base URL %q contains whitespace or quotes", trimmed)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || !parsed.IsAbs() || parsed.Host == "" || parsed.User != nil {
		return "", fmt.Errorf("the reference base URL %q is not an absolute origin", trimmed)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return "", fmt.Errorf("the reference base URL %q must be a bare origin without path, query or fragment", trimmed)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("the reference base URL %q must use http or https", trimmed)
	}
	ip := net.ParseIP(parsed.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return "", fmt.Errorf("the reference base URL %q must be a loopback IP-literal origin", trimmed)
	}
	return trimmed, nil
}

// stageOpenAIChatGPTPlanManifest writes the closed plugin manifest a staged
// openai-chatgpt-plan root publishes.
func stageOpenAIChatGPTPlanManifest(tb testing.TB, root, rel, digest string) {
	tb.Helper()
	body := fmt.Sprintf(`{
  "schema":"aiproxer.backendplugin.manifest/v1",
  "plugin_id":"com.aiproxer.backend.openai-chatgpt-plan",
  "version":"0.1.0",
  "build_id":"test",
  "executable":%q,
  "sha256":%q,
  "protocol_major":2,
  "protocol_min_minor":0,
  "protocol_max_minor":0,
  "platforms":[{"os":%q,"arch":%q}],
  "exports":[{
    "kind":"openai-chatgpt-plan",
    "credential_mode":"oauth_user",
    "access_scope":"local_only",
    "process_sharing":"per_instance",
    "execution_class":"inference"
  }]
}`, rel, digest, runtime.GOOS, runtime.GOARCH)
	if err := os.WriteFile(filepath.Join(root, "plugin.backendplugin.json"), []byte(body), 0o600); err != nil {
		tb.Fatal(err)
	}
}

// StageCodexAndOpenAIChatGPTPlan stages the legacy private-Codex connector
// and the new official ChatGPT-plan connector into ONE discovery root.
//
// The root holds both real connector executables and two manifests with
// distinct plugin ids, so the host can discover, trust and configure the
// legacy and the new factory side by side while the new connector is still
// under validation (requirement 1.6). The legacy manifest is the byte
// identical manifest StageCodex writes; only its file name differs, because
// both manifests have to live in the same root.
func StageCodexAndOpenAIChatGPTPlan(tb testing.TB) (pluginRoot string) {
	tb.Helper()
	root := ConnectorTempDir(tb)
	stageConnectorInto(tb, root, StageCodex(tb), codexManifestFileName)
	stageConnectorInto(tb, root, StageOpenAIChatGPTPlan(tb), openAIChatGPTPlanManifestFileName)
	return root
}

// stageConnectorInto copies one staged connector (its executables and its
// manifest) into a shared discovery root under the given manifest file name.
//
// The manifest bytes are copied verbatim, so a connector staged in a shared
// root carries exactly the manifest its own staging helper publishes.
func stageConnectorInto(tb testing.TB, dstRoot, srcRoot, manifestName string) {
	tb.Helper()
	raw, err := os.ReadFile(filepath.Join(srcRoot, "plugin.backendplugin.json"))
	if err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstRoot, manifestName), raw, 0o600); err != nil {
		tb.Fatal(err)
	}
	binDir := filepath.Join(srcRoot, "bin")
	entries, err := os.ReadDir(binDir)
	if err != nil {
		tb.Fatal(err)
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(binDir, ent.Name()))
		if err != nil {
			tb.Fatal(err)
		}
		target := filepath.Join(dstRoot, "bin", ent.Name())
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(target, data, 0o755); err != nil {
			tb.Fatal(err)
		}
	}
}
