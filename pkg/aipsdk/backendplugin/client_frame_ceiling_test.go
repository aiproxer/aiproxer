package backendplugin_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func clientStartFrameWithText(instanceID, text string) backendplugin.ClientFrame {
	return backendplugin.ClientFrame{
		Kind:       backendplugin.ClientFrameStart,
		InstanceID: instanceID,
		Invocation: &backendplugin.Invocation{
			RequestID: "r", AttemptID: "a", ALegID: "aleg", BLegID: "bleg", CanonicalModelID: "m",
			Items:   []backendplugin.InvocationItem{{Kind: string(aipapi.ItemKindMessage), ID: "m1", Status: string(aipapi.ItemStatusCompleted), Role: backendplugin.RoleUser, Content: []backendplugin.InvocationContentPart{{Kind: backendplugin.PartKindText, Text: &text}}}},
			Options: backendplugin.GenerationOptions{ResponseSchemaJSON: backendplugin.RawJSONAbsentValue()},
		},
	}
}

func TestRuntimePolicy_ClientFrameCeiling(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		policy backendplugin.RuntimePolicy
		want   uint64
	}{
		{
			name:   "unset keeps the ABI message default",
			policy: backendplugin.RuntimePolicy{},
			want:   backendplugin.DefaultMaxMessageBytes,
		},
		{
			name:   "declared request cap bounds the start frame",
			policy: backendplugin.RuntimePolicy{MaxRequestBytes: 32 << 20},
			want:   32 << 20,
		},
		{
			name:   "stream frame bound never lowers the start ceiling",
			policy: backendplugin.RuntimePolicy{MaxStreamFrameBytes: 1 << 20},
			want:   backendplugin.DefaultMaxMessageBytes,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.policy.ClientFrameCeiling(); got != tc.want {
				t.Fatalf("ClientFrameCeiling() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestValidateClientFrameSize_honorsDeclaredCeiling(t *testing.T) {
	t.Parallel()

	// One MiB of text exceeds the ABI stream-frame default but stays below the
	// declared request cap, so the start frame is admissible only under it.
	payload := strings.Repeat("x", int(backendplugin.DefaultMaxStreamFrameBytes)+1024)
	frame := clientStartFrameWithText("i1", payload)

	if err := backendplugin.ValidateClientFrameBounds(frame); !errors.Is(err, backendplugin.ErrOversizedMessage) {
		t.Fatalf("default ceiling err = %v, want ErrOversizedMessage", err)
	}
	if err := backendplugin.ValidateClientFrameSize(frame, 32<<20); err != nil {
		t.Fatalf("declared ceiling rejected an admissible start frame: %v", err)
	}
	if err := backendplugin.ValidateClientFrameSize(frame, backendplugin.DefaultMaxStreamFrameBytes); !errors.Is(err, backendplugin.ErrOversizedMessage) {
		t.Fatalf("declared ceiling err = %v, want ErrOversizedMessage", err)
	}
}

// ceilingStream is a minimal ExecuteStream that optionally declares the client
// frame ceiling its configured policy admits.
type ceilingStream struct {
	start   backendplugin.ClientFrame
	ceiling uint64
	sent    int
}

func (s *ceilingStream) Context() context.Context { return context.Background() }

func (s *ceilingStream) Recv() (backendplugin.ClientFrame, error) {
	if s.sent > 0 {
		return backendplugin.ClientFrame{}, io.EOF
	}
	s.sent++
	return s.start, nil
}

func (s *ceilingStream) Send(backendplugin.ServerFrame) error { return nil }

func (s *ceilingStream) ClientFrameCeiling() uint64 { return s.ceiling }

type undeclaredCeilingStream struct{ *ceilingStream }

func (s undeclaredCeilingStream) ClientFrameCeiling() uint64 {
	return backendplugin.DefaultMaxStreamFrameBytes
}

func TestForwardExecute_boundsStartFrameByDeclaredCeiling(t *testing.T) {
	t.Parallel()

	payload := strings.Repeat("x", int(backendplugin.DefaultMaxStreamFrameBytes)+1024)
	start := clientStartFrameWithText("i1", payload)
	stop := errors.New("stop after admission")

	openCalled := false
	open := func(context.Context, backendplugin.Invocation, aipapi.Call) (aipapi.ManagedEventStream, error) {
		openCalled = true
		return nil, stop
	}

	if err := backendplugin.ForwardExecute(&ceilingStream{start: start, ceiling: backendplugin.DefaultMaxStreamFrameBytes}, open); !errors.Is(err, backendplugin.ErrOversizedMessage) {
		t.Fatalf("undeclared ceiling err = %v, want ErrOversizedMessage", err)
	}
	if openCalled {
		t.Fatal("oversized start frame reached the upstream open callback")
	}

	openCalled = false
	if err := backendplugin.ForwardExecute(&ceilingStream{start: start, ceiling: 32 << 20}, open); !errors.Is(err, stop) {
		t.Fatalf("declared ceiling err = %v, want the post-admission stop", err)
	}
	if !openCalled {
		t.Fatal("admissible start frame did not reach the upstream open callback")
	}
}
