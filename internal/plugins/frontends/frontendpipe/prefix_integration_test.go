package frontendpipe

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

type fakeDerivedSource struct{ sets [][]prefixreuse.DerivedItem }

func (s fakeDerivedSource) DerivedItemSets() [][]prefixreuse.DerivedItem { return s.sets }

func integrationDerivedSets() [][]prefixreuse.DerivedItem {
	exact := prefixreuse.FrameExactInput(prefixreuse.ExactField{Present: true, Data: []byte("alpha")})
	return [][]prefixreuse.DerivedItem{
		{{Format: "test/atom/v1", Exact: exact, Values: prefixreuse.ItemValues{
			Atom: prefixreuse.AtomValue{Identity: []byte("atom-alpha")}, HasAtom: true,
		}}},
		{{Format: "test/leaf/v1", Exact: exact, Values: prefixreuse.ItemValues{
			Leaf: prefixreuse.LeafValue{Length: 5, Sum: [32]byte{1, 2, 3}}, HasLeaf: true,
		}}},
	}
}

// The unified publish must attach the bound context's harvested derived
// sets to the one decoded candidate before publishing: without the attach,
// the published entry would carry no derived values and turn 2 would miss.
func TestPrefixHTTPRequest_PublishAttachesDerivedToDecodedCandidate(t *testing.T) {
	store := stageTestStore(t)
	mount := httpcontract.PrefixReuseMount{PrefixReuse: httpcontract.PrefixReuse{Store: store}}
	in := prefixreuse.ProbeInput{Request: prefixreuse.RequestID{2}}
	view := stageTestView("alpha")
	items := stageTestItems("alpha")

	p := &prefixHTTPRequest{}
	decoded := &Decoded{Call: &aipapi.Call{Session: aipapi.SessionRef{ALegID: "leg"}}}
	ctx := t.Context()
	p.stage(ctx, mount, in, view, decoded, items, prefixreuse.VerifiedPrefix{}, nil)
	require.NotNil(t, p.candidate, "decoded staging produced no candidate")

	ctx = prefixreuse.WithDerivedItemsSource(ctx, fakeDerivedSource{sets: integrationDerivedSets()})
	ctx = context.WithValue(ctx, prefixConsumptionKey{}, p)
	NotePrefixConsumption(ctx, "completed")
	p.publish(ctx)

	lease, ok := store.Acquire(ctx, in)
	require.True(t, ok, "published unified entry not acquirable")
	memo, ok := lease.RequestMemo(ctx, in)
	require.True(t, ok, "request memo refused on unified entry")
	for format, want := range map[string]prefixreuse.ItemValues{
		"test/atom/v1": {Atom: prefixreuse.AtomValue{Identity: []byte("atom-alpha")}, HasAtom: true},
		"test/leaf/v1": {Leaf: prefixreuse.LeafValue{Length: 5, Sum: [32]byte{1, 2, 3}}, HasLeaf: true},
	} {
		exact := prefixreuse.FrameExactInput(prefixreuse.ExactField{Present: true, Data: []byte("alpha")})
		got, ok := memo.ValuesFor(ctx, prefixreuse.CurrentItemView{Index: 0, Format: format, Exact: exact})
		require.True(t, ok, "turn-2 lookup missed attached %s", format)
		require.Equal(t, want, got)
	}
	memo.Close()
	lease.Release()
}

// Without terminal consumption the publish gate must publish nothing, so no
// derived values (and no decoded history) reach the store.
func TestPrefixHTTPRequest_PublishWithoutConsumptionPublishesNothing(t *testing.T) {
	store := stageTestStore(t)
	mount := httpcontract.PrefixReuseMount{PrefixReuse: httpcontract.PrefixReuse{Store: store}}
	in := prefixreuse.ProbeInput{Request: prefixreuse.RequestID{3}}
	view := stageTestView("alpha")
	items := stageTestItems("alpha")

	p := &prefixHTTPRequest{}
	defer p.discard()
	decoded := &Decoded{Call: &aipapi.Call{Session: aipapi.SessionRef{ALegID: "leg"}}}
	ctx := t.Context()
	p.stage(ctx, mount, in, view, decoded, items, prefixreuse.VerifiedPrefix{}, nil)
	require.NotNil(t, p.candidate)

	ctx = prefixreuse.WithDerivedItemsSource(ctx, fakeDerivedSource{sets: integrationDerivedSets()})
	p.publish(ctx) // consumed is false: must be a no-op

	_, ok := store.Acquire(ctx, in)
	require.False(t, ok, "unconsumed turn published an entry")
}

// A cancelled publish context publishes nothing either.
func TestPrefixHTTPRequest_PublishCancelledPublishesNothing(t *testing.T) {
	store := stageTestStore(t)
	mount := httpcontract.PrefixReuseMount{PrefixReuse: httpcontract.PrefixReuse{Store: store}}
	in := prefixreuse.ProbeInput{Request: prefixreuse.RequestID{4}}
	view := stageTestView("alpha")
	items := stageTestItems("alpha")

	p := &prefixHTTPRequest{}
	defer p.discard()
	decoded := &Decoded{Call: &aipapi.Call{Session: aipapi.SessionRef{ALegID: "leg"}}}
	ctx := prefixreuse.WithDerivedItemsSource(t.Context(), fakeDerivedSource{sets: integrationDerivedSets()})
	p.stage(ctx, mount, in, view, decoded, items, prefixreuse.VerifiedPrefix{}, nil)
	require.NotNil(t, p.candidate)

	ctx = context.WithValue(ctx, prefixConsumptionKey{}, p)
	NotePrefixConsumption(ctx, "completed")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	p.publish(cancelled)

	_, ok := store.Acquire(t.Context(), in)
	require.False(t, ok, "cancelled turn published an entry")
}
