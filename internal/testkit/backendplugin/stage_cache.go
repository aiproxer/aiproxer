package backendplugin

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

type cachedConnectorBinary struct {
	data   []byte
	digest string
}

var (
	connectorCacheMu sync.Mutex
	connectorCache   = make(map[string]cachedConnectorBinary)
)

// ConnectorTempDir allocates executable fixture scratch when
// AIP_TEST_BUILD_TMPDIR is set. Other fixtures can continue using testing.TB.TempDir.
func ConnectorTempDir(tb testing.TB) string {
	tb.Helper()
	buildScratch := os.Getenv("AIP_TEST_BUILD_TMPDIR")
	if buildScratch == "" {
		return tb.TempDir()
	}
	dir, err := os.MkdirTemp(buildScratch, "aip-connector-stage-")
	if err != nil {
		tb.Fatalf("create connector staging directory: %v", err)
	}
	tb.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			tb.Errorf("remove connector staging directory: %v", err)
		}
	})
	return dir
}

// StageConnectorBinary builds a connector once per test process and stages it
// in a test-owned discovery root. Each fixture gets its own executable.
func StageConnectorBinary(tb testing.TB, root, connectorDir, cmdPkg, binName string) (rel, digest string) {
	tb.Helper()
	buildDir := filepath.Join(findRepoRoot(tb), connectorDir)
	if runtime.GOOS == "windows" && !strings.HasSuffix(binName, ".exe") {
		binName += ".exe"
	}
	rel = filepath.ToSlash(filepath.Join("bin", binName))
	dst := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		tb.Fatal(err)
	}

	key := filepath.Join(buildDir, cmdPkg)
	connectorCacheMu.Lock()
	if cb, ok := connectorCache[key]; ok {
		connectorCacheMu.Unlock()
		if err := os.WriteFile(dst, cb.data, 0o755); err != nil {
			tb.Fatal(err)
		}
		return rel, cb.digest
	}
	defer connectorCacheMu.Unlock()

	cmd := exec.Command("go", "build", "-ldflags=-w", "-o", dst, cmdPkg)
	cmd.Dir = buildDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		tb.Fatalf("build connector %s: %v\n%s", connectorDir, err, out)
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		tb.Fatal(err)
	}
	sum := sha256.Sum256(data)
	digest = hex.EncodeToString(sum[:])
	connectorCache[key] = cachedConnectorBinary{data: data, digest: digest}
	return rel, digest
}
