package archtest

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/aiproxer/aiproxer/internal/testkit/gitscope"
	"github.com/aiproxer/aiproxer/internal/testkit/opensource"
)

func TestCrashSafetyPolicy(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	tree := os.DirFS(root)
	enterprise, err := crashSafetyEnterpriseCheckout(t, root, tree, os.Getenv("AIP_CRASH_SAFETY_REQUIRE_ENTERPRISE") == "1")
	if err != nil {
		t.Fatal(err)
	}
	scanCrashSafetyGate(t, root, tree, enterprise)
}

func TestCrashSafetyFixtures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		src  string
		want string
	}{
		{"direct go", "package app; func start() { go func() {}() }", "go"},
		{"aliased WaitGroup method expression", `package app
import s "sync"
type Join = s.WaitGroup
func start(w *Join) { (*Join).Go(w, func() {}) }`, "Go"},
		{"errgroup method wrapper", `package app
import e "golang.org/x/sync/errgroup"
func start(g *e.Group, fn func() error) { launch := g.Go; launch(fn) }`, "Go"},
		{"context callback", `package app
import c "context"
func start(ctx c.Context) { c.AfterFunc(ctx, func() {}) }`, "async callback"},
		{"timer alias", `package app
import t "time"
var after = t.AfterFunc
func start() { after(0, func() {}) }`, "async callback"},
		{"parent guard", `package app
import s "github.com/aiproxer/aiproxer/internal/core/safety"
func start() { _ = s.Call(s.BoundaryWorker, "parent", func() error { go func() {}(); return nil }) }`, "go"},
		{"discarded guard result", `package app
import s "github.com/aiproxer/aiproxer/internal/core/safety"
func start() { go s.Call(s.BoundaryWorker, "worker", func() error { return nil }) }`, "go"},
		{"guarded result returned", `package app
import (
	e "golang.org/x/sync/errgroup"
	s "github.com/aiproxer/aiproxer/internal/core/safety"
)
func start(g *e.Group) {
	g.Go(func() error { return s.Call(s.BoundaryWorker, "worker", func() error { return nil }) })
}`, ""},
		{"guard arguments evaluated before recovery", `package app
import (
	e "golang.org/x/sync/errgroup"
	s "github.com/aiproxer/aiproxer/internal/core/safety"
)
func start(g *e.Group, resolve func() func() error) {
	g.Go(func() error { return s.Call(s.BoundaryWorker, "worker", resolve()) })
}`, "Go"},
		{"guard passes error to an unapproved handler", `package app
import s "github.com/aiproxer/aiproxer/internal/core/safety"
func start(report func(error)) {
	go func() {
		if err := s.Call(s.BoundaryWorker, "worker", func() error { return nil }); err != nil {
			report(err)
		}
	}()
}`, "go"},
		{"guard discards a formatted failure", `package app
import (
	"fmt"
	s "github.com/aiproxer/aiproxer/internal/core/safety"
)
func start() {
	go func() {
		if err := s.Call(s.BoundaryWorker, "worker", func() error { return nil }); err != nil {
			fmt.Sprint(err)
		}
	}()
}`, "go"},
		{"library exit", `package app
import o "os"
var stop = o.Exit`, "process exit"},
		{"logger method value", `package app
import l "log"
func handle(logger *l.Logger) { fail := logger.Fatalf; fail("fatal") }`, "process exit"},
		{"logger exit at main", `package main
import l "log"
func main() { l.Default().Fatal("fatal") }`, ""},
		{"logger exit via assignment at main", `package main
import l "log"
func main() { logger := l.New(nil, "", 0); logger.Fatal("fatal") }`, ""},
		{"logger method alias from main", `package main
import l "log"
func main() { exit := l.Default().Fatal; exit("fatal") }`, "process exit"},
		{"request error accessor", `package app
type result struct{}
func (result) Fatal() error { return nil }
func handle(r result) error { return r.Fatal() }`, ""},
		{"Unix process signal", `package app
import u "golang.org/x/sys/unix"
func stop(pid int) { _ = u.Kill(pid, u.SIGKILL) }`, "process exit"},
		{"aliased syscall kill", `package app
import s "syscall"
var kill = s.Kill`, "process exit"},
		{"os.Process kill", `package app
import "os"
func stop(p *os.Process) { _ = p.Kill() }`, "process exit"},
		{"os.Process signal value", `package app
import "os"
func stop(p *os.Process) { signal := p.Signal; _ = signal(os.Kill) }`, "process exit"},
		{"signal method value from process factory", `package app
import "os"
func stop(pid int) { p, _ := os.FindProcess(pid); signal := p.Signal; _ = signal(os.Kill) }`, "process exit"},
		{"process descriptor signal", `package app
import u "golang.org/x/sys/unix"
func stop(fd int) { _ = u.PidfdSendSignal(fd, u.SIGTERM, nil, 0) }`, "process exit"},
		{"Goexit even in main", `package main
import r "runtime"
func main() { r.Goexit() }`, "process exit"},
		{"entrypoint", `package main
import o "os"
func main() { o.Exit(1) }`, ""},
		{"nested handler exit even in main", `package main
import o "os"
func main() { handler := func() { o.Exit(1) }; handler() }`, "process exit"},
		{"connector entrypoint", `package main
import b "github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
func main() { b.Main("connector", nil) }`, ""},
		{"connector exit wrapper in host code", `package app
import b "github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
func run() { b.Main("connector", nil) }`, "process exit"},
		{"HTTP abort", `package app
import "net/http"
func handle() { panic(http.ErrAbortHandler) }`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := scanCrashSafetyFile("connectors/sample/cmd/sample/main.go", []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			want := []string(nil)
			if tc.want != "" {
				want = []string{tc.want}
			}
			var rules []string
			for _, site := range got {
				rules = append(rules, site.rule)
			}
			if !slices.Equal(rules, want) {
				t.Fatalf("violations = %v, want %v", rules, want)
			}
		})
	}
}

func TestCrashSafetyRootsFailClosed(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{
		"enterprise/internal/worker_windows.go": {Data: []byte("//go:build windows && special\n\npackage worker; func start() { go func() {}() }")},
		"connectors/nested/go.mod":              {Data: []byte("module example.com/nested")},
		"connectors/nested/worker_linux.go":     {Data: []byte("package worker; func start() { go func() {}() }")},
		"connectors/nested/worker_test.go":      {Data: []byte("invalid source that must be ignored")},
	}
	roots := []string{"enterprise", "connectors"}
	sites, err := scanCrashSafetyRoots(tree, roots)
	if err != nil || len(sites) != 2 {
		t.Fatalf("got %v, %v, want two cross-platform/nested sites", sites, err)
	}
	delete(tree, "enterprise/internal/worker_windows.go")
	if _, err := scanCrashSafetyRoots(tree, roots); err == nil || !strings.Contains(err.Error(), "enterprise") {
		t.Fatalf("missing production root did not fail closed: %v", err)
	}
	tree["enterprise/internal/worker_windows.go"] = &fstest.MapFile{Data: []byte("invalid source")}
	if _, err := scanCrashSafetyRoots(tree, roots); err == nil || !strings.Contains(err.Error(), "worker_windows.go") {
		t.Fatalf("failed parse did not fail closed: %v", err)
	}
}

func TestCrashSafetyExceptionIsSiteSpecific(t *testing.T) {
	t.Parallel()
	const filename = "internal/worker/already_allowed.go"
	const src = "package worker; func start(run func()) { go run() }"
	sites, err := scanCrashSafetyFile(filename, []byte(src))
	if err != nil || len(sites) != 1 {
		t.Fatalf("existing sites = %v, err = %v", sites, err)
	}
	exceptions := map[string]string{sites[0].key(): "worker owner | parent joins the worker and receives the result"}
	if problems := reconcileCrashSafety(sites, exceptions); len(problems) != 0 {
		t.Fatalf("reviewed site rejected: %v", problems)
	}
	second, err := scanCrashSafetyFile(filename, []byte(strings.Replace(src, "go run()", "go run(); go run()", 1)))
	if err != nil || len(second) != 2 {
		t.Fatalf("new sites = %v, err = %v", second, err)
	}
	if problems := reconcileCrashSafety(second, exceptions); len(problems) != 1 || !strings.Contains(problems[0], "unapproved") {
		t.Fatalf("new launch in the same function and file must fail: %v", problems)
	}
	if problems := reconcileCrashSafety(nil, exceptions); len(problems) != 1 || !strings.Contains(problems[0], "stale") {
		t.Fatalf("stale exception must fail: %v", problems)
	}
}

const (
	crashSafetyTestdata         = "internal/archtest/testdata/architecture/"
	crashSafetyEnterpriseMarker = crashSafetyTestdata + "crash_safety_enterprise"
)

func crashSafetyEnterpriseCheckout(t *testing.T, root string, tree fs.FS, required bool) (bool, error) {
	t.Helper()
	if required {
		return true, nil
	}
	for _, path := range []string{crashSafetyEnterpriseMarker, "enterprise"} {
		if _, err := fs.Stat(tree, path); !errors.Is(err, fs.ErrNotExist) {
			return err == nil, err
		}
	}
	// A sparse checkout can omit both paths. In a Git checkout, HEAD still
	// identifies the edition. Export archives have neither Git nor the marker.
	if _, err := fs.Stat(tree, ".git"); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	cmd := exec.CommandContext(t.Context(), "git", "-C", root, "ls-tree", "--name-only", "HEAD", "--", "enterprise")
	cmd.Env = gitscope.Environ()
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("identify checkout edition: %w", err)
	}
	return strings.TrimSpace(string(out)) == "enterprise", nil
}

func scanCrashSafetyGate(t *testing.T, root string, tree fs.FS, enterprise bool) {
	t.Helper()
	roots := append(ProductionScanRoots(), "api", "connector-support", "connectors")
	baseline := []string{crashSafetyTestdata + "crash_safety_pending.tsv"}
	reviewed := []string{crashSafetyTestdata + "crash_safety_reviewed.tsv"}
	if enterprise {
		roots = append(roots, "enterprise")
		baseline = append(baseline, "enterprise/internal/archtest/testdata/crash_safety_pending.tsv")
		reviewed = append(reviewed, "enterprise/internal/archtest/testdata/crash_safety_reviewed.tsv")
	}

	exceptions := make(map[string]string)
	for _, path := range baseline {
		if err := readCrashSafetyEntries(tree, path, false, exceptions); err != nil {
			t.Fatal(err)
		}
	}
	pendingKeys := maps.Clone(exceptions)
	for _, path := range reviewed {
		if err := readCrashSafetyEntries(tree, path, true, exceptions); err != nil {
			t.Fatal(err)
		}
	}
	// The published tree excludes some scanned roots (for example the
	// claudeagentacp acceptance harness): approvals for files the
	// distribution does not carry can never reconcile there, so they are
	// not stale. A development tree keeps the fail-closed stale check.
	if !opensource.IsDevelopmentTree(root) {
		for key := range exceptions {
			file, _, _ := strings.Cut(key, "\t")
			if _, err := fs.Stat(tree, file); errors.Is(err, fs.ErrNotExist) {
				delete(exceptions, key)
				delete(pendingKeys, key)
			}
		}
	}
	pending := len(pendingKeys)
	if pending != 0 {
		t.Errorf("%d launch sites still require CS15/CS16 reconciliation", pending)
	}
	t.Logf("crash-safety policy: %d pending launch sites, %d reviewed exceptions", pending, len(exceptions)-pending)

	sites, err := scanCrashSafetyRoots(tree, roots)
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range reconcileCrashSafety(sites, exceptions) {
		t.Error(problem)
	}
}

func readCrashSafetyEntries(tree fs.FS, path string, reviewed bool, entries map[string]string) error {
	src, err := fs.ReadFile(tree, path)
	if err != nil {
		return err
	}
	columns := 4
	if reviewed {
		columns = 6
	}
	lineNumber := 0
	for line := range strings.SplitSeq(string(src), "\n") {
		lineNumber++
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != columns || slices.Contains(fields, "") {
			return fmt.Errorf("%s:%d: expected %d nonempty fields", path, lineNumber, columns)
		}
		hash, err := hex.DecodeString(fields[3])
		if err != nil || len(hash) != 32 {
			return fmt.Errorf("%s:%d: invalid site SHA-256", path, lineNumber)
		}
		if !reviewed && fields[2] == processExitRule {
			return fmt.Errorf("%s:%d: process exit requires an owned, reviewed exception", path, lineNumber)
		}
		key := strings.Join(fields[:4], "\t")
		if _, exists := entries[key]; exists {
			return fmt.Errorf("%s:%d: duplicate crash safety entry %s", path, lineNumber, key)
		}
		entries[key] = line
	}
	return nil
}

func reconcileCrashSafety(sites []crashSafetySite, exceptions map[string]string) []string {
	var problems []string
	unused := maps.Clone(exceptions)
	for _, site := range sites {
		key := site.key()
		if _, ok := unused[key]; ok {
			delete(unused, key)
			continue
		}
		firstLine, _, _ := strings.Cut(site.statement, "\n")
		problems = append(problems, fmt.Sprintf("%s:%d: unapproved %s in %s (%s)", site.file, site.line, site.rule, site.function, firstLine))
	}
	for _, key := range slices.Sorted(maps.Keys(unused)) {
		problems = append(problems, "stale crash safety approval: "+key)
	}
	return problems
}

func TestCrashSafetyPolicyFilesAreRequired(t *testing.T) {
	t.Parallel()
	const filename = "crash_safety_pending.tsv"
	tree := fstest.MapFS{}
	if err := readCrashSafetyEntries(tree, filename, false, nil); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing policy input = %v, want file-not-found error", err)
	}
	tree[filename] = &fstest.MapFile{Data: []byte("worker.go\tstart\tprocess exit\t" + strings.Repeat("a", 64))}
	if err := readCrashSafetyEntries(tree, filename, false, nil); err == nil || !strings.Contains(err.Error(), "requires an owned, reviewed exception") {
		t.Fatalf("unreviewed process exit must fail: %v", err)
	}
}

func TestCrashSafetyApprovalBindsToBranch(t *testing.T) {
	t.Parallel()
	const file = "internal/worker/worker.go"
	for _, tc := range []struct{ first, second string }{
		{"switch n { case 1: go run(); case 2: }", "switch n { case 1: case 2: go run() }"},
		{"if n == 0 { go run() } else {}", "if n == 0 {} else { go run() }"},
		{"select { case <-ready: go run(); default: }", "select { case <-ready: default: go run() }"},
	} {
		src := "package worker; func start(run func(), n int, ready <-chan struct{}) { "
		before, err := scanCrashSafetyFile(file, []byte(src+tc.first+"}"))
		if err != nil || len(before) != 1 {
			t.Fatalf("first branch: %v, %v", before, err)
		}
		after, err := scanCrashSafetyFile(file, []byte(src+tc.second+"}"))
		if err != nil || len(after) != 1 {
			t.Fatalf("second branch: %v, %v", after, err)
		}
		if before[0].key() == after[0].key() {
			t.Errorf("approval survived moving launch from %q to %q", tc.first, tc.second)
		}
	}
}

func TestCrashSafetyCheckoutEdition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		tree fstest.MapFS
		want bool
	}{
		{"OSS export", fstest.MapFS{}, false},
		{"Enterprise marker without source", fstest.MapFS{crashSafetyEnterpriseMarker: {}}, true},
		{"Enterprise source", fstest.MapFS{"enterprise/worker.go": {}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := crashSafetyEnterpriseCheckout(t, t.TempDir(), tc.tree, false)
			if err != nil || got != tc.want {
				t.Fatalf("requires Enterprise = %t, %v, want %t", got, err, tc.want)
			}
		})
	}
}

func TestCrashSafetySparseEnterpriseCheckout(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		cmd.Env = gitscope.Environ()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	runGit("init", "-q")
	if err := os.Mkdir(filepath.Join(root, "enterprise"), 0o755); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "enterprise", "worker.go")
	if err := os.WriteFile(source, []byte("package enterprise"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "enterprise/worker.go")
	runGit("-c", "user.email=archtest@example.test", "-c", "user.name=Architecture Test", "-c", "core.hooksPath="+t.TempDir(), "commit", "-qm", "Enterprise fixture")
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Dir(source)); err != nil {
		t.Fatal(err)
	}
	tree := os.DirFS(root)
	required, err := crashSafetyEnterpriseCheckout(t, root, tree, false)
	if err != nil || !required {
		t.Fatalf("missing worktree sources require Enterprise scan = %t, %v", required, err)
	}
	if _, err := scanCrashSafetyRoots(tree, []string{"enterprise"}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing Enterprise root = %v, want file-not-found error", err)
	}
}
