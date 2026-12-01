package spill

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestSession_SpillsAtExactThreshold(t *testing.T) {
	t.Parallel()
	const threshold = 64 << 10
	a := bytes.Repeat([]byte("a"), threshold)
	b := bytes.Repeat([]byte("b"), threshold+1)
	dir := t.TempDir()
	ledger := NewLedger()
	s := newTestSession(t, ledger, dir)

	small := bytes.NewReader(a[:threshold-1])
	if src, err := s.Store(small, threshold-1); src != nil || err != nil || small.Len() != threshold-1 {
		t.Fatalf("below threshold must leave input inline and unread: src=%v err=%v remaining=%d", src, err, small.Len())
	}
	if names := filesIn(t, dir); len(names) != 0 {
		t.Fatalf("below threshold created %d files", len(names))
	}
	first := store(t, s, a)
	second := store(t, s, b)
	names := filesIn(t, dir)
	if len(names) != 1 {
		t.Fatalf("two qualifying fragments should share one file, got %d files", len(names))
	}
	if !regexp.MustCompile(`^aip_spill_[A-Z2-7]{26,}\.tmp$`).MatchString(names[0].Name()) {
		t.Fatal("spill filename should contain only the fixed template and a random nonce")
	}
	info, err := names[0].Info()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("spill permissions = %o, want 0600", info.Mode().Perm())
	}
	other := newTestSession(t, ledger, dir)
	_ = store(t, other, a)
	if len(filesIn(t, dir)) != 2 {
		t.Fatal("distinct requests must not share a spill file")
	}
	for _, tc := range []struct {
		src  aipapi.BlobSource
		want []byte
	}{{first, a}, {second, b}} {
		blob, err := aipapi.NewContentBlob(tc.src)
		if err != nil {
			t.Fatal(err)
		}
		if blob.Len() != int64(len(tc.want)) || blob.SHA256() != sha256.Sum256(tc.want) {
			t.Errorf("blob metadata does not describe the exact fragment")
		}
		assertPayload(t, tc.src, tc.want)
	}
	s.Close()
	other.Close()
	if len(filesIn(t, dir)) != 0 {
		t.Fatal("owner close did not remove the files")
	}
}

func TestSession_BudgetRemainsChargedUntilLastReaderCloses(t *testing.T) {
	t.Parallel()
	const size = 64 << 10
	p := bytes.Repeat([]byte("x"), size)
	ledger := &Ledger{limit: size}
	dir := t.TempDir()
	owner := newTestSession(t, ledger, dir)
	src := store(t, owner, p)
	r, err := src.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	other := newTestSession(t, ledger, dir)
	var logs bytes.Buffer
	other.logger = slog.New(slog.NewTextHandler(&logs, nil))
	assertDeclineUnread(t, other, p)
	owner.Close()
	assertDeclineUnread(t, other, p)
	if count := strings.Count(logs.String(), "reason=spill_budget_exhausted"); count != 1 {
		t.Errorf("wanted one fallback diagnostic, got %d: %s", count, &logs)
	}
	if len(filesIn(t, dir)) != 1 {
		t.Fatal("an exhausted budget created a file or owner close removed a live file")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if len(filesIn(t, dir)) != 0 {
		t.Fatal("last reader did not remove the file")
	}
	assertPayload(t, store(t, other, p), p)
}

func TestSession_AllocationFailureDoesNotConsumeInputOrBudget(t *testing.T) {
	t.Parallel()
	const size = 64 << 10
	p := bytes.Repeat([]byte("x"), size)
	dir := filepath.Join(t.TempDir(), "not-created-yet")
	s := newTestSession(t, &Ledger{limit: size}, dir)
	var logs bytes.Buffer
	s.logger = slog.New(slog.NewTextHandler(&logs, nil))
	assertDeclineUnread(t, s, p)
	assertDeclineUnread(t, s, p)
	if log := logs.String(); strings.Count(log, "reason=spill_storage_unavailable") != 1 || strings.Contains(log, dir) {
		t.Errorf("allocation fallback should log one bounded reason, got %s", log)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	assertPayload(t, store(t, s, p), p)
}

func assertDeclineUnread(t *testing.T, s *Session, p []byte) {
	t.Helper()
	r := bytes.NewReader(p)
	if src, err := s.Store(r, int64(len(p))); src != nil || err != nil || r.Len() != len(p) {
		t.Fatalf("spill refusal should leave input inline and unread: src=%v err=%v remaining=%d", src, err, r.Len())
	}
}

func TestSession_PartialWritePreservesPublishedFragments(t *testing.T) {
	t.Parallel()
	const (
		size    = 64 << 10
		partial = 17
	)
	original := bytes.Repeat([]byte("a"), size)
	next := bytes.Repeat([]byte("b"), size)
	for _, tc := range []struct {
		name       string
		failUndo   bool
		wantCharge int64
	}{
		{name: "short write rolls back", wantCharge: size},
		{name: "failed truncate stays charged", failUndo: true, wantCharge: size + partial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ledger := &Ledger{limit: 2 * size}
			s := newTestSession(t, ledger, dir)
			var f *faultyFile
			s.create = func() (spillFile, error) {
				file, err := createSpillFile(dir)
				f = &faultyFile{spillFile: file, truncateFails: tc.failUndo}
				return f, err
			}
			published := store(t, s, original)
			f.writePartial = partial
			if src, err := s.Store(bytes.NewReader(next), size); src != nil || err != nil {
				t.Fatalf("partial disk write should decline without a handle: src=%v err=%v", src, err)
			}
			if ledger.used != tc.wantCharge {
				t.Errorf("charged %d bytes after partial failure, want %d", ledger.used, tc.wantCharge)
			}
			entries := filesIn(t, dir)
			if len(entries) != 1 {
				t.Fatalf("partial failure unexpectedly replaced the file: %d files", len(entries))
			}
			info, err := entries[0].Info()
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() != tc.wantCharge {
				t.Errorf("retained %d bytes on disk, want %d", info.Size(), tc.wantCharge)
			}
			assertPayload(t, published, original)
			f.writePartial = 0
			if tc.failUndo {
				other := newTestSession(t, ledger, dir)
				assertDeclineUnread(t, other, next)
			} else {
				assertPayload(t, store(t, s, next), next)
			}
			s.Close()
			if ledger.used != 0 || len(filesIn(t, dir)) != 0 {
				t.Fatal("close retained a reservation or file after a partial failure")
			}
		})
	}
}

func TestSession_IncompleteInputDoesNotPublishOrConsumeBudget(t *testing.T) {
	t.Parallel()
	const size = 64 << 10
	p := bytes.Repeat([]byte("x"), size)
	s := newTestSession(t, &Ledger{limit: size}, t.TempDir())
	if src, err := s.Store(bytes.NewReader(p[:size-1]), size); src != nil || !errors.Is(err, ErrSpillInput) {
		t.Fatalf("short source returned src=%v err=%v, want ErrSpillInput without a handle", src, err)
	}
	assertPayload(t, store(t, s, p), p)
}

type faultyFile struct {
	spillFile
	writePartial  int
	truncateFails bool
}

func (f *faultyFile) WriteAt(p []byte, off int64) (int, error) {
	if f.writePartial != 0 {
		return f.spillFile.WriteAt(p[:f.writePartial], off)
	}
	return f.spillFile.WriteAt(p, off)
}

func (f *faultyFile) Truncate(n int64) error {
	if f.truncateFails {
		return errors.New("synthetic truncate failure")
	}
	return f.spillFile.Truncate(n)
}

func TestSession_ExistingReadersFinishAfterOwnerClose(t *testing.T) {
	t.Parallel()
	p := bytes.Repeat([]byte("abcd"), 16<<10)
	dir := t.TempDir()
	s := newTestSession(t, NewLedger(), dir)
	entered := make(chan struct{}, 2)
	resume := make(chan struct{})
	allowReads := sync.OnceFunc(func() { close(resume) })
	defer allowReads()
	s.create = func() (spillFile, error) {
		f, err := createSpillFile(dir)
		return &blockedFile{spillFile: f, entered: entered, resume: resume}, err
	}
	src := store(t, s, p)
	first, err := src.Open()
	if err != nil {
		t.Fatal(err)
	}
	second, err := src.Open()
	if err != nil {
		_ = first.Close()
		t.Fatal(err)
	}
	for _, r := range []io.ReadCloser{first, second} {
		t.Cleanup(func() { _ = r.Close() })
	}
	results := make(chan error, 2)
	for _, r := range []io.ReadCloser{first, second} {
		go func() {
			got, err := io.ReadAll(r)
			if err == nil && !bytes.Equal(got, p) {
				err = fmt.Errorf("replay got %d bytes different from the original %d bytes", len(got), len(p))
			}
			results <- err
		}()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range 2 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("both independent readers did not reach the read barrier")
		}
	}
	s.Close()
	if late, err := src.Open(); !errors.Is(err, ErrSpillClosed) || late != nil {
		t.Errorf("late open returned reader=%v err=%v, want ErrSpillClosed", late, err)
		if late != nil {
			_ = late.Close()
		}
	}
	if len(filesIn(t, dir)) != 1 {
		t.Error("owner closed the file while two reads were active")
	}
	allowReads()
	for range 2 {
		select {
		case err := <-results:
			if err != nil {
				t.Error(err)
			}
		case <-ctx.Done():
			t.Fatal("a reader did not finish after owner close")
		}
	}
	for range 2 {
		if err := first.Close(); err != nil {
			t.Error(err)
		}
	}
	if len(filesIn(t, dir)) != 1 {
		t.Fatal("duplicate reader close released the other reader's claim")
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if len(filesIn(t, dir)) != 0 {
		t.Fatal("last reader close did not unlink the file")
	}
}

type blockedFile struct {
	spillFile
	entered chan<- struct{}
	resume  <-chan struct{}
}

func (f *blockedFile) ReadAt(p []byte, off int64) (int, error) {
	if off == 0 {
		f.entered <- struct{}{}
		<-f.resume
	}
	return f.spillFile.ReadAt(p, off)
}

func TestSession_UnexpectedSpillEOFIsAReadFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newTestSession(t, NewLedger(), dir)
	src := store(t, s, bytes.Repeat([]byte("x"), 64<<10))
	// Force a premature EOF at the storage boundary, not the end of the section.
	if err := s.file.Truncate(1); err != nil {
		t.Fatal(err)
	}
	r, err := src.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := io.ReadAll(r); !errors.Is(err, ErrSpillRead) {
		t.Errorf("unexpected EOF returned %v, want ErrSpillRead", err)
	}
}

func TestSession_UnlinkFailureDiagnosticIsBoundedAndSanitized(t *testing.T) {
	t.Parallel()
	const payload = "private-fragment"
	p := bytes.Repeat([]byte(payload), (64<<10)/len(payload)+1)
	dir := t.TempDir()
	s := newTestSession(t, NewLedger(), dir)
	var logs bytes.Buffer
	s.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	const raw = "private-filesystem-error"
	removed := 0
	var attemptedPath string
	src := store(t, s, p)
	file := s.file
	s.remove = func(path string) error {
		removed++
		attemptedPath = path
		var probe [1]byte
		if _, err := file.ReadAt(probe[:], 0); !errors.Is(err, os.ErrClosed) {
			t.Error("the file handle must be closed before unlink, including on Windows")
		}
		return &os.PathError{Op: "remove", Path: path, Err: errors.New(raw)}
	}
	r, err := src.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	s.Close()
	if removed != 0 {
		t.Fatal("attempted removal while a reader still owned its reference")
	}
	if err := r.Close(); err != nil {
		t.Fatalf("cleanup failure must not escape to the reader: %v", err)
	}
	s.Close()
	log := logs.String()
	if removed != 1 || strings.Count(log, "\n") != 1 || !strings.Contains(log, `"reason":"spill_remove_failed"`) || len(log) > 256 {
		t.Errorf("want one removal attempt and one bounded reason, got %d attempts and %s", removed, log)
	}
	for _, secret := range []string{dir, filepath.Base(attemptedPath), payload, raw} {
		if strings.Contains(log, secret) || strings.Contains(fmt.Sprintf("%v %#v %v %#v %v %#v", s, s, src, src, r, r), secret) {
			t.Error("spill diagnostics exposed private data")
		}
	}
	if err := os.Remove(attemptedPath); err != nil {
		t.Fatal(err)
	}
}

func newTestSession(t *testing.T, ledger *Ledger, dir string) *Session {
	t.Helper()
	s := NewSession(ledger, nil)
	s.create = func() (spillFile, error) { return createSpillFile(dir) }
	t.Cleanup(s.Close)
	return s
}

func filesIn(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func store(t *testing.T, s *Session, p []byte) aipapi.BlobSource {
	t.Helper()
	src, err := s.Store(bytes.NewReader(p), int64(len(p)))
	if err != nil || src == nil {
		t.Fatalf("eligible payload of %d bytes did not spill: src=%v err=%v", len(p), src, err)
	}
	return src
}

func assertPayload(t *testing.T, src aipapi.BlobSource, want []byte) {
	t.Helper()
	r, err := src.Open()
	if err != nil {
		t.Fatal(err)
	}
	got, readErr := io.ReadAll(r)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if readErr != nil || !bytes.Equal(got, want) {
		t.Errorf("bad replay: got %d bytes, want %d, err=%v", len(got), len(want), readErr)
	}
}
