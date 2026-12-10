package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// versionScript is a Unix-hosted fake CLI: it prints version (or exits 1
// when version is empty). Windows never reaches it; see the refusal branch
// in TestProbeRuntime_ExactIdentityMatrix.
func versionScript(t *testing.T, version string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "version-probe")
	body := "#!/bin/sh\n"
	if version == "" {
		body += "exit 1\n"
	} else {
		body += "printf '%s\\n' " + version + "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProbeRuntime_ExactIdentityMatrix(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		// The shipped manifest (manifest/template.backendplugin.json)
		// declares linux/amd64 only, so Windows is an unsupported OS for
		// this connector. Production must refuse at the executable gate
		// rather than certify a Windows runtime through a shell fixture
		// or a relaxed executable-trust check.
		cli := filepath.Join(t.TempDir(), "version-probe")
		if err := os.WriteFile(cli, []byte("2.1.311\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loc := sidecarLocation{Script: filepath.Join(t.TempDir(), "bridge.mjs"), SDKVersion: pinnedSDKVersion}
		_, err := probeRuntime(context.Background(), Config{Executable: cli}, loc)
		if err == nil || !strings.Contains(err.Error(), "executable must be an executable Claude Code CLI file") {
			t.Fatalf("windows probe err=%v, want executable refusal per linux/amd64-only manifest", err)
		}
		return
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	goodCLI := versionScript(t, "2.1.311")
	failedCLI := versionScript(t, "")
	base := sidecarLocation{NodePath: node, Script: filepath.Join(t.TempDir(), "bridge.mjs"), SDKVersion: pinnedSDKVersion}

	identity, err := probeRuntime(context.Background(), Config{Executable: goodCLI}, base)
	if err != nil {
		t.Fatal(err)
	}
	if identity.NodeVersion == "" || identity.CLIVersion != "2.1.311" || identity.SDKVersion != pinnedSDKVersion {
		t.Fatalf("identity=%+v", identity)
	}

	cases := []struct {
		name    string
		cfg     Config
		loc     sidecarLocation
		wantErr string
	}{
		{name: "missing cli", cfg: Config{Executable: filepath.Join(t.TempDir(), "missing-claude")}, loc: base, wantErr: "executable must be"},
		{name: "failed cli identity is not an authentication diagnosis", cfg: Config{Executable: failedCLI}, loc: base, wantErr: "verify the executable and launch environment"},
		{name: "old cli", cfg: Config{Executable: versionScript(t, "2.1.247")}, loc: base, wantErr: "2.1.248"},
		{name: "unparseable cli", cfg: Config{Executable: versionScript(t, "not-a-version")}, loc: base, wantErr: "2.1.248"},
		{name: "sdk digest mismatch", cfg: Config{Executable: goodCLI}, loc: sidecarLocation{NodePath: node, Script: base.Script, SDKVersion: "0.0.1"}, wantErr: "SDK identity mismatch"},
		{name: "old node", cfg: Config{Executable: goodCLI}, loc: sidecarLocation{NodePath: versionScript(t, "18.13.0"), Script: base.Script, SDKVersion: pinnedSDKVersion}, wantErr: "Node 18.14"},
		{name: "unparseable node", cfg: Config{Executable: goodCLI}, loc: sidecarLocation{NodePath: versionScript(t, "not-a-version"), Script: base.Script, SDKVersion: pinnedSDKVersion}, wantErr: "Node 18.14"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := probeRuntime(context.Background(), tc.cfg, tc.loc)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err=%v want %q", err, tc.wantErr)
			}
		})
	}
}
