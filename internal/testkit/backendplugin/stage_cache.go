package backendplugin

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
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

// connectorBuild is one in-flight connector build. Distinct keys build
// concurrently: holding one lock across `go build` serialized every staged
// connector in the test process, so parallel tests queued behind unrelated
// links. Identical keys coalesce on done; entry/err are written before done
// is closed and read only after it.
type connectorBuild struct {
	done  chan struct{}
	entry cachedConnectorBinary
	err   string
}

var (
	connectorCacheMu sync.Mutex
	connectorCache   = make(map[string]cachedConnectorBinary)
	connectorBuilds  = make(map[string]*connectorBuild)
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
	rel, dst := connectorDest(tb, root, binName)

	key := filepath.Join(buildDir, cmdPkg)
	connectorCacheMu.Lock()
	if cb, ok := connectorCache[key]; ok {
		connectorCacheMu.Unlock()
		writeStagedConnector(tb, dst, cb)
		return rel, cb.digest
	}
	build, building := connectorBuilds[key]
	if !building {
		build = &connectorBuild{done: make(chan struct{})}
		connectorBuilds[key] = build
	}
	connectorCacheMu.Unlock()

	if building {
		<-build.done
		if build.err != "" {
			tb.Fatal(build.err)
		}
		writeStagedConnector(tb, dst, build.entry)
		return rel, build.entry.digest
	}

	// The builder publishes its result (or failure) before any tb.Fatal, so
	// waiters coalesced on done always wake with a complete entry.
	entry, buildErr := buildConnectorBinary(dst, buildDir, connectorDir, cmdPkg)
	connectorCacheMu.Lock()
	if buildErr == nil {
		connectorCache[key] = entry
	}
	delete(connectorBuilds, key)
	build.entry = entry
	if buildErr != nil {
		build.err = buildErr.Error()
	}
	close(build.done)
	connectorCacheMu.Unlock()
	if buildErr != nil {
		tb.Fatal(buildErr)
	}
	return rel, entry.digest
}

// stageConnectorBinaryWithLdflags builds a connector with an explicit
// linker-flag set directly into root and returns its digest. Unlike
// StageConnectorBinary it never touches connectorCache or connectorBuilds:
// a variant may bake a per-test value such as an ephemeral endpoint, so it
// is built once for this staging call (into this caller's own root) and then
// dropped rather than retained for process life. Fixture-only endpoint
// injection uses this to bake a per-test loopback endpoint into a test-only
// connector binary while the production binary keeps the plain build.
func stageConnectorBinaryWithLdflags(tb testing.TB, root, connectorDir, cmdPkg, binName, ldflags string) (rel, digest string) {
	tb.Helper()
	if strings.TrimSpace(ldflags) == "" {
		tb.Fatal("stageConnectorBinaryWithLdflags: ldflags is empty")
	}
	buildDir := filepath.Join(findRepoRoot(tb), connectorDir)
	rel, dst := connectorDest(tb, root, binName)
	if err := runConnectorBuild(dst, buildDir, connectorDir, cmdPkg, ldflags); err != nil {
		tb.Fatal(err)
	}
	return rel, stagedConnectorDigest(tb, dst)
}

// connectorDest resolves binName inside root's bin directory, creating that
// directory. On Windows the executable gains an .exe suffix unless present.
func connectorDest(tb testing.TB, root, binName string) (rel, dst string) {
	tb.Helper()
	if runtime.GOOS == "windows" && !strings.HasSuffix(binName, ".exe") {
		binName += ".exe"
	}
	rel = filepath.ToSlash(filepath.Join("bin", binName))
	dst = filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		tb.Fatal(err)
	}
	return rel, dst
}

func writeStagedConnector(tb testing.TB, dst string, cb cachedConnectorBinary) {
	tb.Helper()
	if err := os.WriteFile(dst, cb.data, 0o755); err != nil {
		tb.Fatal(err)
	}
}

func runConnectorBuild(dst, buildDir, connectorDir, cmdPkg, ldflags string) error {
	cmd := exec.Command("go", "build", "-ldflags="+ldflags, "-o", dst, cmdPkg)
	cmd.Dir = buildDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build connector %s: %w\n%s", connectorDir, err, out)
	}
	return nil
}

func buildConnectorBinary(dst, buildDir, connectorDir, cmdPkg string) (cachedConnectorBinary, error) {
	if err := runConnectorBuild(dst, buildDir, connectorDir, cmdPkg, "-w"); err != nil {
		return cachedConnectorBinary{}, err
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		return cachedConnectorBinary{}, err
	}
	sum := sha256.Sum256(data)
	return cachedConnectorBinary{data: data, digest: hex.EncodeToString(sum[:])}, nil
}

// stagedConnectorDigest streams the staged binary through SHA-256 so variant
// staging never buffers a full executable in memory just to hash it.
func stagedConnectorDigest(tb testing.TB, dst string) string {
	tb.Helper()
	f, err := os.Open(dst)
	if err != nil {
		tb.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		tb.Fatal(err)
	}
	return hex.EncodeToString(sum.Sum(nil))
}
