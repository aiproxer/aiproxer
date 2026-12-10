package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func derivedRuntimeItems() []prefixreuse.DerivedItem {
	exact := func(text string) []byte {
		return prefixreuse.FrameExactInput(
			prefixreuse.ExactField{Present: true, Data: []byte("user")},
			prefixreuse.ExactField{Present: true, Data: []byte(text)},
		)
	}
	return []prefixreuse.DerivedItem{
		{Format: "runtime-test/v1", Exact: exact("alpha"), Values: prefixreuse.ItemValues{
			Leaf: prefixreuse.LeafValue{Length: 5}, HasLeaf: true,
			Atom: prefixreuse.AtomValue{Identity: []byte("atom-alpha")}, HasAtom: true,
		}},
		{Format: "runtime-test/v1", Exact: exact("bravo"), Values: prefixreuse.ItemValues{
			Atom: prefixreuse.AtomValue{Identity: []byte("atom-bravo")}, HasAtom: true,
		}},
	}
}

func TestPrefixReuse_DerivedMemoPostDecodeLifecycle(t *testing.T) {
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
	items := derivedRuntimeItems()

	// Turn 1 over a valid resume session: no memo before confirmation, the
	// entry is seeded post-decode and published only via the turn receipt.
	ctx1, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind refused")
	}
	if _, release, ok := prefixDerivedMemo(ctx1); ok {
		release()
		t.Fatal("memo available before any confirmed entry")
	}
	stream, err := f.e.Execute(ctx1, prefixCall(f.session, prefixReferenceSelector))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = aipapi.Collect(ctx1, stream); err != nil {
		t.Fatal(err)
	}
	cand, ok := prefixRequest(ctx1).stageDerivedItems(ctx1, items)
	if !ok {
		t.Fatal("post-decode staging refused after actual-scope confirmation")
	}
	if !store.Publish(ctx1, cand) {
		t.Fatal("post-decode publication refused")
	}
	memo, release, ok := prefixDerivedMemo(ctx1)
	if !ok {
		t.Fatal("post-decode memo refused in the seeding turn")
	}
	if _, ok := memo.MatchItem(ctx1, prefixreuse.CurrentItemView{Index: 0, Format: items[0].Format, Exact: items[0].Exact}); !ok {
		t.Fatal("post-decode memo missed its seeded item")
	}
	release()

	// Turn 2 (new request, same actual scope): exact hit through the normal
	// pre-decode proof; mutated input and wrong route miss.
	ctx2, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind2 refused")
	}
	memo2, release2, ok := prefixDerivedMemo(ctx2)
	if !ok {
		t.Fatal("turn-2 memo refused")
	}
	defer release2()
	got, ok := memo2.ValuesFor(ctx2, prefixreuse.CurrentItemView{Index: 1, Format: items[1].Format, Exact: items[1].Exact})
	if !ok || string(got.Atom.Identity) != "atom-bravo" {
		t.Fatalf("turn-2 values=%+v ok=%v", got, ok)
	}
	mutated := prefixreuse.FrameExactInput(
		prefixreuse.ExactField{Present: true, Data: []byte("user")},
		prefixreuse.ExactField{Present: true, Data: []byte("BRAVO")},
	)
	if _, ok := memo2.MatchItem(ctx2, prefixreuse.CurrentItemView{Index: 1, Format: items[1].Format, Exact: mutated}); ok {
		t.Fatal("mutated turn-2 input matched")
	}

	// Wrong selector: distinct storage scope, memo must miss.
	ctx3, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", f.session, "capacity:other")
	if !ok {
		t.Fatal("bind3 refused")
	}
	if memo3, release3, ok := prefixDerivedMemo(ctx3); ok {
		release3()
		_ = memo3
		t.Fatal("cross-route memo hit")
	}

	// Wrong tenant: authority scope differs, memo must miss.
	tenantCtx := scope.WithScope(f.ctx, func() scope.PrincipalScopeView {
		v := localSyntheticScopeForRuntime()
		v.TenantID = scope.Known("other-tenant")
		return v
	}())
	ctx4, _, ok := bind(tenantCtx, "legacy-instance", "chat.completions", f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind4 refused")
	}
	if memo4, release4, ok := prefixDerivedMemo(ctx4); ok {
		release4()
		_ = memo4
		t.Fatal("cross-tenant memo hit")
	}
}

func TestPrefixReuse_DerivedMemoActualScopeWithoutPreDecodeProof(t *testing.T) {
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
	items := derivedRuntimeItems()

	// First turn: empty wire session cannot probe pre-decode, but the normal
	// turn establishes the actual scope. Seeding and lookup in the same turn
	// must use that actual scope only.
	ctx1, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", aipapi.SessionRef{}, prefixReferenceSelector)
	if !ok {
		t.Fatal("bind refused")
	}
	if _, release, ok := prefixDerivedMemo(ctx1); ok {
		release()
		t.Fatal("memo available before actual-scope confirmation")
	}
	stream, err := f.e.Execute(ctx1, prefixCall(aipapi.SessionRef{}, prefixReferenceSelector))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = aipapi.Collect(ctx1, stream); err != nil {
		t.Fatal(err)
	}
	cand, ok := prefixRequest(ctx1).stageDerivedItems(ctx1, items)
	if !ok {
		t.Fatal("actual-scope staging refused")
	}
	if !store.Publish(ctx1, cand) {
		t.Fatal("actual-scope publication refused")
	}
	memo, release, ok := prefixDerivedMemo(ctx1)
	if !ok {
		t.Fatal("actual-scope memo refused after Begin confirmation")
	}
	defer release()
	if _, ok := memo.MatchItem(ctx1, prefixreuse.CurrentItemView{Index: 0, Format: items[0].Format, Exact: items[0].Exact}); !ok {
		t.Fatal("actual-scope memo missed its seeded item")
	}
	// A different request context must not inherit this memo.
	otherCtx, _, ok := bind(f.ctx, "legacy-instance", "chat.completions", aipapi.SessionRef{}, prefixReferenceSelector)
	if !ok {
		t.Fatal("other bind refused")
	}
	if m2, rel2, ok := prefixDerivedMemo(otherCtx); ok {
		rel2()
		_ = m2
		t.Fatal("memo leaked to an unconfirmed request")
	}
	_ = cand
}
