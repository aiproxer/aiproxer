//go:build linux

package processhost_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	inframanifest "github.com/aiproxer/aiproxer/internal/infra/backendplugins/manifest"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/processhost"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/trust"
)

// TestLinuxLaunchPreservesStartCause pins that a start failure keeps the
// launcher's own cause reachable while still reporting ReasonLaunchFailed.
//
// cmd.Start returns the context error when the launch context is already
// cancelled. Formatting it with %v classified the failure but dropped the
// cancellation, so a caller saw only "launch_failed" and could not distinguish
// an operator cancellation or deadline from an exec failure without parsing
// the rendered message.
func TestLinuxLaunchPreservesStartCause(t *testing.T) {
	t.Parallel()

	root := stageLaunchCauseFixture(t)
	raw, err := os.ReadFile(filepath.Join(root, "plugin.backendplugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := inframanifest.ParseStrictBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	res := trust.Verify(root, m, trust.VerifyOptions{})
	if res.Reason != trust.ReasonOK || res.Artifact == nil {
		t.Fatalf("verify: %+v", res)
	}
	t.Cleanup(func() { _ = res.Artifact.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = processhost.NewPlatformLauncher().Launch(ctx, processhost.LaunchSpec{
		Artifact:   res.Artifact,
		Generation: 1,
		Env:        []string{"PATH=/usr/bin:/bin"},
	})
	if err == nil {
		t.Fatal("launch with a cancelled context reported success")
	}
	if !errors.Is(err, processhost.ReasonLaunchFailed) {
		t.Errorf("launch error = %v, want the launch reason reachable", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("launch error = %v, want the launch context cause reachable", err)
	}
}

// stageLaunchCauseFixture stages a trivial pre-existing executable as a verified
// discovery root, so the launcher reaches cmd.Start instead of failing artifact
// validation first.
func stageLaunchCauseFixture(t *testing.T) string {
	t.Helper()
	src := ""
	for _, candidate := range []string{"/bin/true", "/usr/bin/true"} {
		if _, err := os.Stat(candidate); err == nil {
			src = candidate
			break
		}
	}
	if src == "" {
		t.Skip("no trivial executable available to stage")
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	rel := "bin/aip-backend-launchcause"
	dst := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o700); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	body := fmt.Sprintf(`{
  "schema":"aiproxer.backendplugin.manifest/v1",
  "plugin_id":"com.aiproxer.backend.launchcause",
  "version":"0.1.0",
  "build_id":"test",
  "executable":%q,
  "sha256":%q,
  "protocol_major":1,
  "protocol_min_minor":0,
  "protocol_max_minor":0,
  "platforms":[{"os":%q,"arch":%q}],
  "exports":[{
    "kind":"launch-cause-fixture",
    "credential_mode":"none",
    "access_scope":"any",
    "process_sharing":"per_instance"
  }]
}`, rel, hex.EncodeToString(sum[:]), runtime.GOOS, runtime.GOARCH)
	if err := os.WriteFile(filepath.Join(root, "plugin.backendplugin.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}
