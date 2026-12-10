package prefixreuse

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

// A retained-read failure during Verify must retire only the affected entry:
// the current request replays cold from independent bytes, and later acquires
// must not be handed the unverifiable entry again.
func TestLease_VerifyRetainedReadFailureRetiresEntry(t *testing.T) {
	ledger := retainedLedger(t, 0)
	f := setupRetained(t, 32<<20, 32<<20, ledger, 8, time.Minute)
	f.start(t)
	raw := bigItemJSON(100_000)
	view := testView(raw)
	seedDecoded(t, f, view, []DecodedItem{messageItem(0, strings.Repeat("x", 100_000))})

	l := f.acquire(t, 2)
	seg := l.entry.segs[0]
	if seg.group == nil {
		t.Fatal("fixture did not bind a cache-owned extent group")
	}
	// Corrupt the cache side terminally: the sealed group is closed, so every
	// retained read fails while the current capture stays intact.
	if err := seg.group.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := l.Verify(t.Context(), input(2), view)
	if err == nil || len(got.Items) != 0 {
		t.Fatalf("unverifiable retained bytes produced a prefix: %+v err=%v", got, err)
	}
	l.Release()
	if _, ok := f.s.Acquire(t.Context(), input(3)); ok {
		t.Fatal("entry with failed verification was handed out again")
	}
	if stats := f.s.Stats(); stats.Entries != 0 {
		t.Fatalf("retired entry still charged: %+v", stats)
	}
}

// A current-capture read failure during Verify likewise discards the whole
// prefix and retires the affected entry; the caller replays cold.
func TestLease_VerifyCurrentReadFailureRetiresEntry(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	view := testView(`{"a":1}`, `{"b":2}`)
	seedDecoded(t, f, view, []DecodedItem{messageItem(0, "a"), messageItem(1, "b")})

	l := f.acquire(t, 2)
	base := view.Source
	view.Source = readAtFunc(func(p []byte, off int64) (int, error) {
		if off >= view.Spans[1].Offset {
			return 0, io.ErrUnexpectedEOF
		}
		return base.ReadAt(p, off)
	})
	got, err := l.Verify(t.Context(), input(2), view)
	if err == nil || len(got.Items) != 0 {
		t.Fatalf("failed verification produced a partial prefix: %+v err=%v", got, err)
	}
	l.Release()
	if _, ok := f.s.Acquire(t.Context(), input(3)); ok {
		t.Fatal("entry with failed verification was handed out again")
	}
}

// Cancellation mid-verification is not a retained-integrity failure: the entry
// stays indexed for the next request while this request replays cold.
func TestLease_VerifyCancelDoesNotRetireEntry(t *testing.T) {
	f := setup(t, nil, 1<<20, 8, time.Minute)
	f.start(t)
	view := testView(`{"a":1}`, `{"b":2}`)
	seedDecoded(t, f, view, []DecodedItem{messageItem(0, "a"), messageItem(1, "b")})

	l := f.acquire(t, 2)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	base := view.Source
	view.Source = readAtFunc(func(p []byte, off int64) (int, error) {
		if off >= view.Spans[1].Offset {
			cancel()
		}
		return base.ReadAt(p, off)
	})
	if got, err := l.Verify(ctx, input(2), view); err == nil || len(got.Items) != 0 {
		t.Fatalf("cancelled verification produced a prefix: %+v err=%v", got, err)
	}
	l.Release()
	again, ok := f.s.Acquire(t.Context(), input(3))
	if !ok {
		t.Fatal("cancelled verification retired a healthy entry")
	}
	again.Release()
}

// Byte corruption inside the cache-owned retained group cuts the verified
// prefix off at the corrupted item (or yields none), never reusing bytes
// beyond equality with the independent current capture. Mere divergence is
// not integrity failure, so the entry stays indexed.
func TestRetainedGroup_CorruptCacheBytesCutOffPrefix(t *testing.T) {
	seed := func(t *testing.T, f *fixture, raws []string, items []DecodedItem) HistoryView {
		t.Helper()
		view := testView(raws...)
		seedDecoded(t, f, view, items)
		return view
	}
	for _, tc := range []struct {
		name string
		off  int64
		want int
	}{
		{"first item", 10, 0},
		{"second item", int64(len(bigItemJSON(1000))) + 10, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := retainedLedger(t, 0)
			f := setupRetained(t, 32<<20, 32<<20, ledger, 8, time.Minute)
			f.start(t)
			raw0, raw1 := bigItemJSON(1000), bigItemJSON(2000)
			view := seed(t, f, []string{raw0, raw1}, []DecodedItem{
				messageItem(0, strings.Repeat("x", 1000)),
				messageItem(1, strings.Repeat("x", 2000)),
			})
			l := f.acquire(t, 2)
			seg := l.entry.segs[0]
			if seg.group == nil {
				t.Fatal("fixture did not bind a cache-owned extent group")
			}
			err := seg.group.WithSpan(tc.off, 1, func(span []byte) error {
				if len(span) != 1 {
					t.Fatalf("span len=%d", len(span))
				}
				span[0] ^= 0xff
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			got, err := l.Verify(t.Context(), input(2), view)
			if err != nil {
				t.Fatalf("corruption must surface as divergence, not error: %v", err)
			}
			if len(got.Items) != tc.want {
				t.Fatalf("matched=%d want %d after cache corruption", len(got.Items), tc.want)
			}
			if tc.want == 1 && got.Items[0].Message.Parts[0].Text != strings.Repeat("x", 1000) {
				t.Fatal("verified prefix item changed under cache corruption in a later item")
			}
			l.Release()
			// Divergence alone does not retire: a later request presenting the
			// original history can still acquire the entry.
			again, ok := f.s.Acquire(t.Context(), input(3))
			if !ok {
				t.Fatal("divergence retired the entry; only verification failure may")
			}
			again.Release()
		})
	}
}
