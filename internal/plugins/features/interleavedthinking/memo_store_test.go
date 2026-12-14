package interleavedthinking

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/interleavedthinking/state"
)

func newTestMemoState(body string) state.MemoState {
	return state.MemoState{
		Memo:                  body,
		SourceSelector:        "openai-responses:gpt-4o[thinker]",
		Backend:               "openai-responses",
		Model:                 "gpt-4o",
		RequestID:             "req-1",
		RegularTurnsRemaining: 2,
		ExtractionSource:      "block",
	}
}

func canceledCtx() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestMemoStore_PutGetRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoStore(4096)
	st := newTestMemoState("plan A")

	ref, err := store.Put(ctx, "session-1", st)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if ref.Key == "" || ref.Version == 0 {
		t.Fatalf("put returned invalid ref %+v", ref)
	}
	got, ok, err := store.Get(ctx, "session-1", ref)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !ok {
		t.Fatal("expected memo to be found")
	}
	if got.Memo != "plan A" || got.SourceSelector != st.SourceSelector {
		t.Fatalf("get returned wrong state: %+v", got)
	}
	if got.InjectedCount != 0 {
		t.Fatalf("expected injected count 0, got %d", got.InjectedCount)
	}
}

func TestMemoStore_GetMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoStore(4096)
	if _, ok, err := store.Get(ctx, "session-1", state.MemoRef{Key: "nope"}); err != nil {
		t.Fatalf("get missing: %v", err)
	} else if ok {
		t.Fatal("expected not found for missing key")
	}
}

func TestMemoStore_Update(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoStore(4096)
	ref, err := store.Put(ctx, "session-1", newTestMemoState("plan A"))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	updated := newTestMemoState("plan B")
	gotRef, err := store.Update(ctx, "session-1", ref, updated)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if gotRef.Key != ref.Key {
		t.Fatalf("update returned wrong key: %q want %q", gotRef.Key, ref.Key)
	}
	if gotRef.Version != ref.Version+1 {
		t.Fatalf("update must bump version: got %d want %d", gotRef.Version, ref.Version+1)
	}
	got, ok, err := store.Get(ctx, "session-1", ref)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !ok || got.Memo != "plan B" {
		t.Fatalf("update did not persist: %+v", got)
	}
}

func TestMemoStore_UpdateMissingFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoStore(4096)
	_, err := store.Update(ctx, "session-1", state.MemoRef{Key: "nope"}, newTestMemoState("b"))
	if !errors.Is(err, ErrMemoNotFound) {
		t.Fatalf("expected ErrMemoNotFound, got %v", err)
	}
}

func TestMemoStore_Delete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoStore(4096)
	ref, err := store.Put(ctx, "session-1", newTestMemoState("plan A"))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := store.Delete(ctx, "session-1", ref); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok, err := store.Get(ctx, "session-1", ref); err != nil {
		t.Fatalf("get after delete: %v", err)
	} else if ok {
		t.Fatal("expected memo to be deleted")
	}
}

func TestMemoStore_DeleteMissingIsNoOp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoStore(4096)
	if err := store.Delete(ctx, "session-1", state.MemoRef{Key: "nope"}); err != nil {
		t.Fatalf("delete missing should succeed, got %v", err)
	}
}

func TestMemoStore_ScopeIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoStore(4096)
	ref, err := store.Put(ctx, "session-1", newTestMemoState("plan A"))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, ok, err := store.Get(ctx, "session-2", ref); err != nil {
		t.Fatalf("get other scope: %v", err)
	} else if ok {
		t.Fatal("memo from session-1 must not be visible in session-2")
	}
}

func TestMemoStore_SizeLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoStore(10)
	tooLarge := newTestMemoState(strings.Repeat("a", 20))
	if _, err := store.Put(ctx, "session-1", tooLarge); !errors.Is(err, ErrMemoTooLarge) {
		t.Fatalf("put expected ErrMemoTooLarge, got %v", err)
	}
	ref, err := store.Put(ctx, "session-1", newTestMemoState("short"))
	if err != nil {
		t.Fatalf("put short: %v", err)
	}
	if _, err := store.Update(ctx, "session-1", ref, tooLarge); !errors.Is(err, ErrMemoTooLarge) {
		t.Fatalf("update expected ErrMemoTooLarge, got %v", err)
	}
}

func TestMemoStore_ContextCanceled(t *testing.T) {
	t.Parallel()
	ctx := canceledCtx()
	store := NewMemoStore(4096)
	st := newTestMemoState("plan")
	ref := state.MemoRef{Key: "k1"}

	if _, err := store.Put(ctx, "s1", st); !errors.Is(err, context.Canceled) {
		t.Fatalf("put ctx: got %v want context.Canceled", err)
	}
	if _, _, err := store.Get(ctx, "s1", ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("get ctx: got %v want context.Canceled", err)
	}
	if _, err := store.Update(ctx, "s1", ref, st); !errors.Is(err, context.Canceled) {
		t.Fatalf("update ctx: got %v want context.Canceled", err)
	}
	if err := store.Delete(ctx, "s1", ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("delete ctx: got %v want context.Canceled", err)
	}
}

func TestMemoStore_EmptyScopeOrRef(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoStore(4096)
	st := newTestMemoState("plan")

	if _, err := store.Put(ctx, "", st); !errors.Is(err, ErrEmptyScope) {
		t.Fatalf("put empty scope: got %v want ErrEmptyScope", err)
	}
	if _, _, err := store.Get(ctx, "", state.MemoRef{Key: "k"}); !errors.Is(err, ErrEmptyScope) {
		t.Fatalf("get empty scope: got %v want ErrEmptyScope", err)
	}
	if _, _, err := store.Get(ctx, "s", state.MemoRef{}); !errors.Is(err, ErrEmptyScope) && !errors.Is(err, ErrEmptyMemoRef) {
		t.Fatalf("get empty ref: got %v want ErrEmptyMemoRef", err)
	}
	if _, err := store.Update(ctx, "", state.MemoRef{Key: "k"}, st); !errors.Is(err, ErrEmptyScope) {
		t.Fatalf("update empty scope: got %v want ErrEmptyScope", err)
	}
	if _, err := store.Update(ctx, "s", state.MemoRef{}, st); !errors.Is(err, ErrEmptyMemoRef) {
		t.Fatalf("update empty ref: got %v want ErrEmptyMemoRef", err)
	}
	if err := store.Delete(ctx, "", state.MemoRef{Key: "k"}); !errors.Is(err, ErrEmptyScope) {
		t.Fatalf("delete empty scope: got %v want ErrEmptyScope", err)
	}
	if err := store.Delete(ctx, "s", state.MemoRef{}); !errors.Is(err, ErrEmptyMemoRef) {
		t.Fatalf("delete empty ref: got %v want ErrEmptyMemoRef", err)
	}
}

func TestMemoStorePutBoundsPerScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoStore(0)
	var refs []state.MemoRef
	for range maxMemosPerScope + 2 {
		ref, err := store.Put(ctx, "session-1", newTestMemoState("plan"))
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, ref)
	}
	if _, ok, err := store.Get(ctx, "session-1", refs[0]); err != nil || ok {
		t.Fatalf("oldest memo ok=%v err=%v, want evicted miss", ok, err)
	}
	if _, ok, err := store.Get(ctx, "session-1", refs[len(refs)-1]); err != nil || !ok {
		t.Fatalf("newest memo ok=%v err=%v, want hit", ok, err)
	}
	if got := len(store.byScope["session-1"].entries); got != maxMemosPerScope {
		t.Fatalf("retained memos = %d, want bound %d", got, maxMemosPerScope)
	}
	// Deleting the last entry of a scope drops the scope itself.
	if err := store.Delete(ctx, "session-1", refs[len(refs)-1]); err != nil {
		t.Fatal(err)
	}
	for _, ref := range refs[1 : len(refs)-1] {
		if err := store.Delete(ctx, "session-1", ref); err != nil {
			t.Fatal(err)
		}
	}
	if _, present := store.byScope["session-1"]; present {
		t.Fatal("empty scope must be dropped")
	}
}

// Distinct scopes are bounded too: scopes whose sessions never return must
// not retain their memo maps for the store lifetime.
func TestMemoStore_ScopeCountBounded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoStore(0)
	var firstRef, lastRef state.MemoRef
	for i := range 1030 {
		ref, err := store.Put(ctx, Scope(fmt.Sprintf("scope-%d", i)), newTestMemoState("plan"))
		if err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
		if i == 0 {
			firstRef = ref
		}
		lastRef = ref
	}
	if _, ok, err := store.Get(ctx, "scope-0", firstRef); err != nil || ok {
		t.Fatalf("oldest scope ok=%v err=%v, want evicted miss", ok, err)
	}
	if _, ok, err := store.Get(ctx, "scope-1029", lastRef); err != nil || !ok {
		t.Fatalf("newest scope ok=%v err=%v, want hit", ok, err)
	}
	if len(store.byScope) > 1024 {
		t.Fatalf("retained scopes = %d, want bound 1024", len(store.byScope))
	}
}

// LatestEntry returns the most recently Put memo, deterministically.
func TestMemoStore_LatestEntryReturnsMostRecentPut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoStore(0)
	var lastRef state.MemoRef
	for i := range maxMemosPerScope {
		ref, err := store.Put(ctx, "session-1", newTestMemoState(fmt.Sprintf("memo-%d", i)))
		if err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
		lastRef = ref
	}
	for range 32 {
		st, ref, ok, err := store.LatestEntry(ctx, "session-1")
		if err != nil || !ok {
			t.Fatalf("LatestEntry ok=%v err=%v, want hit", ok, err)
		}
		if ref != lastRef || st.Memo != fmt.Sprintf("memo-%d", maxMemosPerScope-1) {
			t.Fatalf("LatestEntry = (%v, %q), want most recent Put (%v, %q)", ref, st.Memo, lastRef, fmt.Sprintf("memo-%d", maxMemosPerScope-1))
		}
	}
}
