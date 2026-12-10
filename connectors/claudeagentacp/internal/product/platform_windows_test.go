package product

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/aiproxer/aiproxer/connector-support/acp"
)

// The packaged manifest ships linux/amd64 only, so on Windows every native
// trust gate must refuse before any adapter or Node execution. Positive
// permission and sidecar cases live on the certified host; these cases prove
// the unsupported platform never becomes trusted to pass a test run.

func TestUnsupportedPlatform_RuntimeFileAndNodeRefuse(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "runtime.js")
	if err := os.WriteFile(file, []byte("runtime"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := hashRuntimeFile(t.Context(), file); err == nil {
		t.Fatal("regular runtime file admitted on an unsupported platform")
	}
	node := filepath.Join(root, "node")
	if err := os.WriteFile(node, []byte("node"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := certifiedNodeExecutable(t.Context(), node); err == nil {
		t.Fatal("Node executable admitted on an unsupported platform")
	}
}

func TestUnsupportedPlatform_SidecarRefuses(t *testing.T) {
	root := t.TempDir()
	sidecar := filepath.Join(root, "claudeagentacp-adapter-extension")
	if err := os.Mkdir(sidecar, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bootstrap.mjs", "identity.mjs", "models.mjs"} {
		if err := os.WriteFile(filepath.Join(sidecar, name), []byte("synthetic sidecar"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	profile := RuntimeProfile{
		Executable:     filepath.Join(root, "node_modules", "@agentclientprotocol", "claude-agent-acp", "dist", "index.js"),
		AdapterVersion: "0.89.1",
		SDKVersion:     "0.3.293",
		CLIVersion:     "2.1.293",
		BundleSHA256:   "installation-closure",
	}
	if _, err := inspectIdentityExtension(t.Context(), filepath.Join(root, "connector"), profile); err == nil || !strings.Contains(err.Error(), "missing or untrusted") {
		t.Fatalf("sidecar admitted on an unsupported platform: %v", err)
	}
}

func TestUnsupportedPlatform_ResolveNeverExecutes(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "adapter-executed")
	exe := adapterFixture(t, root, "0.89.1", marker)
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + root, "CLAUDE_CONFIG_DIR=" + root}
	resolver := AdapterResolver{
		Cache:  acp.NewExecutableCache(func(string) (string, error) { return exe, nil }),
		Policy: PolicyGate{Files: fstest.MapFS{}},
	}
	if _, err := resolver.Resolve(t.Context(), exe, nil, root, env, "honor"); err == nil || !strings.Contains(err.Error(), "not certified on this platform") {
		t.Fatalf("resolver admitted an unsupported platform: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("adapter executed on an unsupported platform")
	}
}

func TestUnsupportedPlatform_ResolveIdentityExtensionNeverExecutesNode(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "adapter-executed")
	exe := adapterFixture(t, root, "0.89.1", marker)
	nodeMarker := filepath.Join(root, "node-executed")
	node := filepath.Join(root, "node")
	if err := os.WriteFile(node, []byte("#!/bin/sh\nprintf executed > '"+nodeMarker+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	profile := RuntimeProfile{Executable: exe, CLIVersion: "2.1.293", BundleSHA256: "installation-closure"}
	resolver := AdapterResolver{Policy: PolicyGate{Files: fstest.MapFS{}}}
	result, err := resolver.ResolveIdentityExtension(t.Context(), profile, filepath.Join(root, "connector"), node, root, []string{"PATH=/usr/bin:/bin", "HOME=" + root, "CLAUDE_CONFIG_DIR=" + root}, "honor")
	if err == nil || !strings.Contains(err.Error(), "runtime closure changed") {
		t.Fatalf("identity extension admitted an unsupported platform: %v", err)
	}
	if result.NodeExecutable != "" || result.NodeVersion != "" {
		t.Fatalf("refused resolution published observed identity: %+v", result)
	}
	for _, file := range []string{marker, nodeMarker} {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatal("a runtime executable ran on an unsupported platform")
		}
	}
}
