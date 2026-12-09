package runtime

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// parallelLateOutputStream is a provider stream that ignores its receive
// context until the first output is ready. It models the adapter class that
// hands the runtime an already-buffered first output after the arm's TTFT
// bound: the winning event must be rejected rather than served late.
type parallelLateOutputStream struct {
	delay time.Duration
	idx   int
}

func (s *parallelLateOutputStream) Recv(context.Context) (aipapi.Event, error) {
	if s.idx == 0 {
		<-time.After(s.delay)
	}
	events := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "late-ok"},
		{Kind: aipapi.EventResponseFinished},
	}
	if s.idx >= len(events) {
		return aipapi.Event{}, io.EOF
	}
	ev := events[s.idx]
	s.idx++
	return ev, nil
}

func (s *parallelLateOutputStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{}
}

func (s *parallelLateOutputStream) Close() error { return nil }

// TestExecutor_ParallelWinnerRejectedAfterTTFTBound proves a parallel arm whose
// first output arrives after its pre-commit TTFT bound cannot win. The late arm
// reports the same pre-output timeout as a blocked receive, so the request
// fails with the TTFT error instead of serving the late answer.
func TestExecutor_ParallelWinnerRejectedAfterTTFTBound(t *testing.T) {
	t.Parallel()

	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)
	transport := aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
		Operation: aipapi.OperationOpenAIChatCompletions,
		Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming, aipapi.TransportModeNonStreaming},
	})
	backends := map[string]execbackend.Backend{
		"late": {
			Caps: caps, TransportCaps: transport,
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return &parallelLateOutputStream{delay: 1200 * time.Millisecond}, nil
			},
		},
		"silent": {
			Caps: caps, TransportCaps: transport,
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.NewFixedEventStream(nil), nil
			},
		},
	}

	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	ex.Backends = backends

	call := &aipapi.Call{
		Route: aipapi.RouteIntent{Selector: "{ttft_timeout=1}late:m!silent:m"},
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("plan this")},
		}},
		Invocation: aipapi.Invocation{
			Operation:    aipapi.OperationOpenAIChatCompletions,
			DeliveryMode: aipapi.DeliveryModeStreaming,
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream, execErr := ex.Execute(ctx, call)
	if execErr == nil {
		if stream != nil {
			collected, collectErr := aipapi.Collect(ctx, stream)
			_ = stream.Close()
			t.Fatalf("a parallel first output after the TTFT bound was served: text=%q collect_err=%v", collected.Text.String(), collectErr)
		}
		t.Fatal("Execute returned neither an error nor a stream")
	}
	if !errors.Is(execErr, aipapi.ErrTTFTTimeout) {
		t.Fatalf("Execute error = %v, want the arm's TTFT timeout", execErr)
	}
}
