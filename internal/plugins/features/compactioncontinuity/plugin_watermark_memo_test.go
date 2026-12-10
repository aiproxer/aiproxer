package compactioncontinuity

import (
	"context"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/source"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/stretchr/testify/require"
)

type watermarkMemoSink struct {
	mu         sync.Mutex
	collectors []func() []prefixreuse.DerivedItem
}

// RegisterWatermarkCollector implements blobread.WatermarkCollectorRegistry,
// converting collected watermark items to DerivedItems exactly like the
// runtime bridge, so the sink harvests the sets the plugin registers.
func (s *watermarkMemoSink) RegisterWatermarkCollector(fn func() []blobread.CollectedWatermarkItem) {
	s.RegisterDerivedCollector(func() []prefixreuse.DerivedItem {
		items := fn()
		out := make([]prefixreuse.DerivedItem, len(items))
		for i, item := range items {
			if !item.HasWatermark {
				continue
			}
			out[i] = prefixreuse.DerivedItem{
				Format: blobread.WatermarkSlotFormat, Exact: item.Frame,
				Values: prefixreuse.ItemValues{
					Watermark: prefixreuse.WatermarkValue{State: item.State, Sum: item.Sum}, HasWatermark: true,
				},
			}
		}
		return out
	})
}

func (s *watermarkMemoSink) RegisterDerivedCollector(fn func() []prefixreuse.DerivedItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.collectors = append(s.collectors, fn)
}

func (s *watermarkMemoSink) DerivedItemSets() [][]prefixreuse.DerivedItem {
	s.mu.Lock()
	fns := append([]func() []prefixreuse.DerivedItem(nil), s.collectors...)
	s.mu.Unlock()
	var sets [][]prefixreuse.DerivedItem
	for _, fn := range fns {
		if items := fn(); len(items) > 0 {
			sets = append(sets, items)
		}
	}
	return sets
}

type missWatermarkLookup struct{}

func (missWatermarkLookup) WatermarkState(context.Context, int, []byte) ([]byte, [32]byte, bool) {
	return nil, [32]byte{}, false
}

// The post-open RequestOpened path must collect watermark midstates at the
// actual Prepare invocation and register them for attachment to the turn's
// single decoded candidate. With collect disconnected the sink harvests
// nothing and turn-2 midstate reuse can never seed.
func TestRequestOpened_CollectsWatermarkMidstatesForAttachment(t *testing.T) {
	t.Parallel()
	plugin, _, background := openFixture(t)
	sink := &watermarkMemoSink{}
	ctx := prefixreuse.WithDerivedItemsSource(context.Background(), sink)
	ctx = source.WithWatermarkMemoLookup(ctx, missWatermarkLookup{})
	ctx = blobread.WithWatermarkCollectorRegistry(ctx, sink)

	err := plugin.RequestOpened(ctx, openCall(), openEvent(), openMeta(), compaction.Services{BackgroundAux: background})
	require.NoError(t, err)

	sets := sink.DerivedItemSets()
	require.NotEmpty(t, sets, "post-open Prepare registered no derived collector")
	found := false
	for _, set := range sets {
		for _, item := range set {
			if item.Format != source.WatermarkMemoFormat {
				continue
			}
			found = true
			require.True(t, item.Values.HasWatermark, "collected watermark item carries no midstate")
			require.NotEmpty(t, item.Exact, "collected watermark item carries no frame")
			require.NotEmpty(t, item.Values.Watermark.State, "collected watermark item carries no state")
		}
	}
	require.True(t, found, "no watermark-format items harvested from post-open Prepare")
}

// Without a bound derived source the post-open path stays the ordinary
// cold computation (registration is a no-op, outcomes unchanged).
func TestRequestOpened_WatermarkCollectWithoutSourceStaysCold(t *testing.T) {
	t.Parallel()
	plugin, parent, background := openFixture(t)
	ctx := source.WithWatermarkMemoLookup(context.Background(), missWatermarkLookup{})

	err := plugin.RequestOpened(ctx, openCall(), openEvent(), openMeta(), compaction.Services{BackgroundAux: background})
	require.NoError(t, err)
	require.Equal(t, "capture,snapshot,source,capsule,record", joinParentOrder(parent.order))
}

func joinParentOrder(order []string) string {
	out := ""
	for i, entry := range order {
		if i > 0 {
			out += ","
		}
		out += entry
	}
	return out
}
