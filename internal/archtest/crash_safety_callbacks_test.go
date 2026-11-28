package archtest

import (
	"testing"
	"testing/fstest"
)

func TestCrashSafetyScan_IdentifiesHTTPShutdownCallbacks(t *testing.T) {
	t.Parallel()
	const preamble = `package app
import h "net/http"
func initShutdown(s *h.Server, f func()) { `
	for _, statement := range []string{
		"s.RegisterOnShutdown(f)",
		"register := s.RegisterOnShutdown; register(f)",
		"(*h.Server).RegisterOnShutdown(s, f)",
	} {
		source := preamble + statement + " }"
		sites, err := scanCrashSafetyFile("internal/app/shutdown.go", []byte(source))
		if err != nil || len(sites) != 1 || sites[0].rule != "async callback" {
			t.Fatalf("%s: want one async callback site, got %v, %v", statement, sites, err)
		}
	}
}

func TestCrashSafetyScan_InvalidatesChangedNamedCallback(t *testing.T) {
	t.Parallel()
	const path = "internal/app/worker.go"
	const before = "package app; func start() { go worker() }; func worker() { defer func(){ recover() }(); work() }; func work() {}"
	const after = "package app; func start() { go worker() }; func worker() { work() }; func work() {}"
	oldSites, err := scanCrashSafetyFile(path, []byte(before))
	if err != nil || len(oldSites) != 1 {
		t.Fatalf("baseline: %v %v", oldSites, err)
	}
	sites, err := scanCrashSafetyFile(path, []byte(after))
	if err != nil {
		t.Fatal(err)
	}
	reviewed := map[string]string{oldSites[0].key(): "worker owner | guard covers callback"}
	if problems := reconcileCrashSafety(sites, reviewed); len(problems) != 2 {
		t.Fatalf("want unreviewed and stale approval diagnostics, got %v", problems)
	}
}

func TestCrashSafetyScan_InvalidatesSiblingMethodUsedByAsyncCallback(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{
		"app/start.go": {Data: []byte(`package app
import h "net/http"
func start(s *h.Server, w *worker) { s.RegisterOnShutdown(w.stop) }`)},
		"app/worker.go": {Data: []byte(`package app
type worker struct{}
func (*worker) stop() { defer func() { recover() }() }`)},
	}
	before, err := scanCrashSafetyRoots(tree, []string{"app"})
	if err != nil || len(before) != 1 {
		t.Fatalf("baseline: %v %v", before, err)
	}
	tree["app/worker.go"].Data = []byte(`package app
type worker struct{}
func (*worker) stop() {}`)
	after, err := scanCrashSafetyRoots(tree, []string{"app"})
	if err != nil || len(after) != 1 {
		t.Fatalf("changed: %v %v", after, err)
	}
	if before[0].key() == after[0].key() {
		t.Fatal("removed callback recovery must invalidate the fingerprint")
	}
}
