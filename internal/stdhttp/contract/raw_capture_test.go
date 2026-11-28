package contract

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
)

type rawCaptureProbe struct {
	write func([]byte) error
}

func (p *rawCaptureProbe) WriteRaw(_ context.Context, _ traffic.Leg, _ traffic.CaptureMeta, payload []byte) error {
	return p.write(payload)
}

func TestComposeRawCapture(t *testing.T) {
	t.Parallel()
	payload := []byte("original backing")
	var calls []string
	newSink := func(name string, err error) *rawCaptureProbe {
		return &rawCaptureProbe{write: func(got []byte) error {
			calls = append(calls, name)
			if !slices.Equal(got, payload) || &got[0] != &payload[0] {
				t.Errorf("%s: sink did not receive the original payload backing", name)
			}
			return err
		}}
	}
	firstErr, secondErr := errors.New("first capture error"), errors.New("second capture error")
	first := CopyingRawCapture(newSink("first", firstErr))
	second := CopyingRawCapture(newSink("second", secondErr))
	custom := newSink("custom", secondErr)
	disabled := traffic.DisabledRawCapture{}
	var typedNil *rawCaptureProbe

	for _, tc := range []struct {
		name      string
		sinks     []traffic.RawCaptureSink
		proven    bool
		identity  traffic.RawCaptureSink
		wantCalls []string
		wantErr   error
	}{
		{name: "empty", proven: true, identity: disabled, wantErr: traffic.ErrNotConfigured},
		{name: "nil and disabled", sinks: []traffic.RawCaptureSink{nil, disabled, nil}, proven: true, identity: disabled, wantErr: traffic.ErrNotConfigured},
		{name: "marked single", sinks: []traffic.RawCaptureSink{nil, first, disabled}, proven: true, identity: first, wantCalls: []string{"first"}, wantErr: firstErr},
		{name: "custom single", sinks: []traffic.RawCaptureSink{disabled, custom, nil}, identity: custom, wantCalls: []string{"custom"}, wantErr: secondErr},
		{name: "all proven", sinks: []traffic.RawCaptureSink{first, nil, disabled, second}, proven: true, wantCalls: []string{"first", "second"}},
		{name: "mixed fanout", sinks: []traffic.RawCaptureSink{first, nil, custom, disabled, second}, wantCalls: []string{"first", "custom", "second"}},
		{name: "typed nil is not filtered or proven", sinks: []traffic.RawCaptureSink{typedNil, nil}, identity: typedNil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = nil
			got := ComposeRawCapture(tc.sinks)
			if proven := RawCaptureEndsAtReturn(got); proven != tc.proven {
				t.Fatalf("classified=%t, want %t", proven, tc.proven)
			}
			if tc.identity != nil && got != tc.identity {
				t.Fatalf("sink identity changed: got %T, want %T", got, tc.identity)
			}
			if got == traffic.RawCaptureSink(typedNil) {
				return
			}
			if err := got.WriteRaw(t.Context(), traffic.LegCTP, traffic.CaptureMeta{}, payload); err != tc.wantErr {
				t.Fatalf("WriteRaw error = %v, want exact error %v", err, tc.wantErr)
			}
			if !slices.Equal(calls, tc.wantCalls) {
				t.Fatalf("calls = %v, want %v", calls, tc.wantCalls)
			}
		})
	}
}
