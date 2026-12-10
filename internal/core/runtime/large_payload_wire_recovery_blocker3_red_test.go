package runtime

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
)

// failAfterEventsStream emits its events and then returns fail (or io.EOF if fail is nil).
type failAfterEventsStream struct {
	events []aipapi.Event
	fail   error
	idx    int
}

func (s *failAfterEventsStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if s.idx < len(s.events) {
		ev := s.events[s.idx]
		s.idx++
		return ev, nil
	}
	if s.fail != nil {
		return aipapi.Event{}, s.fail
	}
	return aipapi.Event{}, io.EOF
}

func (s *failAfterEventsStream) Close() error { return nil }

func (s *failAfterEventsStream) Cancel(ctx context.Context, cause aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeCloseOnly}
}

var _ aipapi.ManagedEventStream = (*failAfterEventsStream)(nil)

// TestBlocker3_PreOutputRecoverableFailover verifies Requirement 10:
// When backend A emits a non-committing ResponseStarted event and then returns a RecoverablePreOutputError,
// while backend B succeeds with text output:
// A pre-output receive error must fail over to backend B.
func TestBlocker3_PreOutputRecoverableFailover(t *testing.T) {
	respStarted := aipapi.Event{Kind: aipapi.EventResponseStarted}
	textDelta := aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "recovered-on-backend-b"}
	respFinished := aipapi.Event{Kind: aipapi.EventResponseFinished}

	// Verify exact predicates as required by TDD step 1
	require.False(t, aipapi.OutputCommitted(respStarted), "ResponseStarted must not be output-committed")
	require.True(t, aipapi.OutputCommitted(textDelta), "TextDelta must be output-committed")

	recErr := aipapi.RecoverablePreOutputError(errors.New("connection reset by peer before output"))
	require.True(t, aipapi.IsRecoverablePreOutput(recErr), "RecoverablePreOutputError must be recoverable pre-output")

	t.Run("Canonical_FailsOverToBackendB", func(t *testing.T) {
		ex, _, _ := setupTestExecutor(t)

		var opensA, opensB atomic.Int32
		ex.Backends = map[string]execbackend.Backend{
			"backend-a": {
				Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
				Open: func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					opensA.Add(1)
					return &failAfterEventsStream{
						events: []aipapi.Event{respStarted},
						fail:   recErr,
					}, nil
				},
			},
			"backend-b": {
				Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
				Open: func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					opensB.Add(1)
					return &failAfterEventsStream{
						events: []aipapi.Event{respStarted, textDelta, respFinished},
					}, nil
				},
			},
		}

		call := &aipapi.Call{
			Route: aipapi.RouteIntent{Selector: "backend-a:gpt-4o|backend-b:gpt-4o"},
			Messages: []aipapi.Message{{
				Role:  aipapi.RoleUser,
				Parts: []aipapi.Part{aipapi.TextPart("hello")},
			}},
		}

		ctx := execview.WithPrincipal(context.Background(), execview.PrincipalView{ID: "usr-canonical"})
		stream, err := ex.Execute(ctx, call)
		require.NoError(t, err)
		defer func() { _ = stream.Close() }()

		var sawTextDelta bool
		for {
			ev, rerr := stream.Recv(context.Background())
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					break
				}
				if aipapi.IsRecoverablePreOutput(rerr) {
					continue
				}
				require.NoError(t, rerr)
			}
			if ev.Kind == aipapi.EventTextDelta && ev.Delta == "recovered-on-backend-b" {
				sawTextDelta = true
			}
		}

		assert.True(t, sawTextDelta, "canonical execution must receive text from backend B")
		assert.Equal(t, int32(1), opensA.Load(), "backend A must have been opened")
		assert.Equal(t, int32(1), opensB.Load(), "backend B must have been opened via failover")
	})
}
