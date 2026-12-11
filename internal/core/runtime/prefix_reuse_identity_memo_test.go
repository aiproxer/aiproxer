package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type identityMemoSnapReader struct {
	snap conversationprojection.Snapshot
}

func (r identityMemoSnapReader) Snapshot(context.Context, string) (conversationprojection.Snapshot, error) {
	return r.snap, nil
}

// The executor must thread the request memo into early projection once the
// actual scope is confirmed, while the projection output stays identical to
// the cold path.
func TestPrefixReuse_IdentityMemoThreadedIntoProjection(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, 2*time.Minute)
	budget, err := prefixreuse.NewBudget(1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	cfg := prefixreuse.Config{Generation: 1, Bytes: 1 << 20, Entries: 8, IdleTTL: time.Minute, Now: func() time.Time { return f.now }}
	store, bind, err := f.e.NewPrefixReuseStore(budget, cfg, func(_ context.Context) bool { return true })
	if err != nil || store == nil {
		t.Fatalf("store=%v err=%v", store, err)
	}
	if !store.Start(t.Context()) {
		t.Fatal("store start refused")
	}
	t.Cleanup(store.Close)

	unrelated, err := conversationprojection.MessageIdentityOf(aipapi.Message{
		Role:  aipapi.RoleUser,
		Parts: []aipapi.Part{aipapi.TextPart("unrelated-tag-content")},
	})
	if err != nil {
		t.Fatal(err)
	}
	snap := conversationprojection.Snapshot{
		StateRevision: 1,
		NeverBackend:  []conversationprojection.Tag{{Identity: unrelated}},
	}
	f.e.ConversationViewReader = identityMemoSnapReader{snap: snap}

	// Turn 1: execute, collect the projection's derived atom items, stage
	// and publish them post-decode under the confirmed actual scope.
	ctx1, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind refused")
	}
	stream, err := f.e.Execute(ctx1, prefixCall(f.session, prefixReferenceSelector))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = aipapi.Collect(ctx1, stream); err != nil {
		t.Fatal(err)
	}
	collect := conversationprojection.NewIdentityMemo(ctx1, nil, true)
	if _, _, err := conversationprojection.ProjectWithMemo(collect, *prefixCall(f.session, prefixReferenceSelector), snap); err != nil {
		t.Fatal(err)
	}
	items := collect.DerivedItems()
	if len(items) != 1 || !items[0].HasAtom {
		t.Fatalf("derived items=%+v", items)
	}
	stored := make([]prefixreuse.DerivedItem, len(items))
	for i, item := range items {
		stored[i].Format = conversationprojection.AtomMemoFormat
		stored[i].Exact = item.Frame
		if item.HasAtom {
			stored[i].Values = prefixreuse.ItemValues{
				Atom: prefixreuse.AtomValue{Identity: []byte(string(item.Identity))}, HasAtom: true,
			}
		}
	}
	cand, ok := prefixRequest(ctx1).stageDerivedItems(ctx1, stored)
	if !ok {
		t.Fatal("post-decode staging refused after actual-scope confirmation")
	}
	if !store.Publish(ctx1, cand) {
		t.Fatal("post-decode publication refused")
	}

	// Turn 2: the memo is available under the confirmed scope and the
	// executor's early projection (threaded) equals the cold projection.
	ctx2, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind2 refused")
	}
	im, release, ok := prefixIdentityMemo(ctx2)
	if !ok || im == nil {
		t.Fatal("turn-2 identity memo refused")
	}
	release()

	gotSnap, _, got, err := f.e.snapshotAndProjectViews(ctx2, "leg", *prefixCall(f.session, prefixReferenceSelector), nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotSnap.StateRevision != snap.StateRevision {
		t.Fatalf("snapshot revision=%d want %d", gotSnap.StateRevision, snap.StateRevision)
	}
	want, _, wantErr := conversationprojection.Project(*prefixCall(f.session, prefixReferenceSelector), snap)
	if wantErr != nil {
		t.Fatal(wantErr)
	}
	if got.Items == nil || len(got.Items) != len(want.Items) {
		t.Fatalf("threaded projection items=%v want %v", got.Items, want.Items)
	}
	for i := range want.Items {
		if got.Items[i].Kind != want.Items[i].Kind || got.Items[i].Role != want.Items[i].Role ||
			len(got.Items[i].Content) != len(want.Items[i].Content) ||
			got.Items[i].Content[0].Text != want.Items[i].Content[0].Text {
			t.Fatalf("threaded projection differs at %d: %+v vs %+v", i, got.Items[i], want.Items[i])
		}
	}
}
