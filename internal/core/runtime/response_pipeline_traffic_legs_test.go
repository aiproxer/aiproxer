package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	sdktraffic "github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/stretchr/testify/require"
)

// mutatingRawSink records a copy of each payload as received and then
// mutates the received slice in place. A traffic leg must marshal its own
// payload: if the BTP and PTC legs shared one marshaled body, this sink's
// BTP mutation would corrupt the PTC payload.
type mutatingRawSink struct {
	legs     []sdktraffic.Leg
	payloads [][]byte
}

func (s *mutatingRawSink) WriteRaw(_ context.Context, leg sdktraffic.Leg, _ sdktraffic.CaptureMeta, payload []byte) error {
	s.legs = append(s.legs, leg)
	s.payloads = append(s.payloads, append([]byte(nil), payload...))
	for i := range payload {
		payload[i] = 'X'
	}
	return nil
}

// TestTrafficLegs_BTPMutationDoesNotReachPTC pins that each traffic leg
// marshals its own payload: a raw sink that mutates the bytes it receives
// on the BTP leg cannot corrupt what the PTC leg emits for the same event.
func TestTrafficLegs_BTPMutationDoesNotReachPTC(t *testing.T) {
	t.Parallel()
	sink := &mutatingRawSink{}
	p := newResponsePipeline()
	p.runtimeSnapshot = extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{
		RawCapture: sink,
	})
	attempt := &attemptSession{}
	ev := aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "hello"}
	pm := sdk.PartMeta{TraceID: "trace", ALegID: "a", BLegID: "b", AttemptSeq: 1}

	p.emitTraffic(context.Background(), attempt, sdktraffic.LegBTP, ev, pm)
	_, _, err := p.emitTrafficPTCFinal(context.Background(), responseRequestEvidence{}, attempt, ev, pm, false)
	require.NoError(t, err)

	require.Equal(t, []sdktraffic.Leg{sdktraffic.LegBTP, sdktraffic.LegPTC}, sink.legs)
	want, err := jsoncodec.Marshal(ev)
	require.NoError(t, err)
	require.Equal(t, want, sink.payloads[0], "BTP payload must be the event JSON as received")
	require.Equal(t, want, sink.payloads[1], "PTC payload must be the event JSON, uncorrupted by the BTP sink")
}
