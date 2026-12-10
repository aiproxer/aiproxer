package runtime_test

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/compactiondetect"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/stretchr/testify/require"
)

// reuseTrackingDetector decorates the base detector by holding it as a field,
// not by embedding: embedding would promote the optional ForTurn method and
// bypass this wrapper's reuse instrumentation.
type reuseTrackingDetector struct {
	detector          *compactiondetect.Detector
	previewed, opened int
}

func (d *reuseTrackingDetector) PreviewRequest(meta compaction.PreservationMeta, call aipapi.Call) compaction.RequestPreview {
	return d.detector.PreviewRequest(meta, call)
}

func (d *reuseTrackingDetector) RequestOpened(meta compaction.PreservationMeta, call aipapi.Call) []compaction.Event {
	return d.detector.RequestOpened(meta, call)
}

func (d *reuseTrackingDetector) PreviewResponse(meta compaction.PreservationMeta, ev aipapi.Event) compaction.ResponsePreview {
	return d.detector.PreviewResponse(meta, ev)
}

func (d *reuseTrackingDetector) ResponseReleased(meta compaction.PreservationMeta, ev aipapi.Event) []compaction.Event {
	return d.detector.ResponseReleased(meta, ev)
}

func (d *reuseTrackingDetector) PreviewRequestWithReuse(meta compaction.PreservationMeta, call aipapi.Call) (compaction.RequestPreview, func(compaction.PreservationMeta, aipapi.Call) []compaction.Event) {
	d.previewed++
	preview, open := d.detector.PreviewRequestWithReuse(meta, call)
	return preview, func(meta compaction.PreservationMeta, call aipapi.Call) []compaction.Event {
		d.opened++
		return open(meta, call)
	}
}

type beforeRequestMutator struct {
	spyBeforeRequestPreserver
	mutate bool
}

func (p *beforeRequestMutator) BeforeRequest(_ context.Context, call *aipapi.Call, _ compaction.RequestPreview, _ compaction.PreservationMeta, _ compaction.Services) error {
	if p.mutate {
		call.Items[0].Content[0].Text = "ordinary turn"
	}
	return nil
}

func TestCompactionBeforeRequestCarriesReuseThroughOpen(t *testing.T) {
	for _, mutate := range []bool{false, true} {
		name := "unchanged"
		if mutate {
			name = "preserver mutation"
		}
		t.Run(name, func(t *testing.T) {
			detector := &reuseTrackingDetector{detector: compactiondetect.New(compactiondetect.Config{})}
			observer := &recordingCompactionObserver{}
			ex := configureRuntimeCompactionPreserver(t, detector, observer, &beforeRequestMutator{mutate: mutate}, nil, nil)
			ex.Backends = stubBeforeRequestBackend()
			stream, err := ex.Execute(t.Context(), compactCall("reuse-"+name, bigItems("CONTEXT CHECKPOINT COMPACTION")))
			require.NoError(t, err)
			drain(t, stream)
			require.Equal(t, 1, detector.previewed)
			require.Equal(t, 1, detector.opened)
			if mutate {
				require.Empty(t, observer.snapshot())
			} else {
				require.Len(t, observer.snapshot(), 1)
			}
		})
	}
}
