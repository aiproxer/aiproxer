package runtime

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	accountingstream "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/streamusage"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/stretchr/testify/require"
)

// commitGateStream holds the stream open after the backend's first committed
// output: the finished event is delivered only once the gate opens. It proves
// spill residency inside the still-open HTTP response, not after it.
type commitGateStream struct {
	inner aipapi.ManagedEventStream
	gate  chan struct{}
	gated bool
}

func (s *commitGateStream) Recv(ctx context.Context) (aipapi.Event, error) {
	ev, err := s.inner.Recv(ctx)
	if err == nil && ev.Kind == aipapi.EventResponseFinished && !s.gated {
		s.gated = true
		select {
		case <-s.gate:
		case <-ctx.Done():
			return aipapi.Event{}, ctx.Err()
		}
	}
	return ev, err
}

func (s *commitGateStream) Close() error { return s.inner.Close() }

func (s *commitGateStream) Cancel(ctx context.Context, cause aipapi.CancelCause) aipapi.CancelResult {
	return s.inner.Cancel(ctx, cause)
}

func spillReleaseFixture(t *testing.T, gated *commitGateStream) (*Executor, context.Context, *spill.Ledger, *aipapi.ContentBlob, string) {
	t.Helper()
	ledger := spill.NewLedger()
	session := spill.NewSession(ledger, nil)
	t.Cleanup(session.Close)
	prompt := strings.Repeat("q", spill.Threshold)
	source, err := session.Store(strings.NewReader(prompt), int64(len(prompt)))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	ctx := spill.WithReleaseCallback(context.Background(), session.Close)
	ex, _, _ := newAuthorityRuntimeTestExecutor(t, nil)
	backend := ex.Backends["backend-1"]
	backend.Caps = aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools)
	backend.Open = func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		return gated, nil
	}
	ex.Backends["backend-1"] = backend
	return ex, ctx, ledger, blob, prompt
}

func waitForLedgerUsed(t *testing.T, ledger *spill.Ledger, zero bool) {
	t.Helper()
	require.Eventually(t, func() bool {
		used := ledger.UsedBytes()
		if zero {
			return used == 0
		}
		return used > 0
	}, 2*time.Second, 5*time.Millisecond)
}

func drainToFinished(ctx context.Context, t *testing.T, rs aipapi.EventStream) {
	t.Helper()
	for {
		ev, err := rs.Recv(ctx)
		if err != nil {
			if err == io.EOF {
				return
			}
			t.Fatal(err)
		}
		if ev.Kind == aipapi.EventResponseFinished {
			return
		}
	}
}

func TestExecutorReleasesSpillSessionAtFirstVisibleCommit(t *testing.T) {
	t.Parallel()
	gated := &commitGateStream{inner: testExecutorTextStream("answer"), gate: make(chan struct{})}
	ex, ctx, ledger, blob, _ := spillReleaseFixture(t, gated)
	call := &aipapi.Call{
		ID:         "spill-commit-release",
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: aipapi.DeliveryModeStreaming},
		Route:      aipapi.RouteIntent{Selector: "backend-1:model-1"},
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}},
	}
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	rs, ok := stream.(*retryRecvStream)
	if !ok {
		t.Fatalf("expected a canonical receive stream, got %T", stream)
	}
	waitForLedgerUsed(t, ledger, false)
	recvPayloadCommit(ctx, t, rs)
	// The backend has committed but the response is still open (gate shut):
	// the spill session must already be released.
	waitForLedgerUsed(t, ledger, true)
	close(gated.gate)
	drainToFinished(ctx, t, rs)
	if err := rs.Close(); err != nil {
		t.Fatal(err)
	}
	waitForLedgerUsed(t, ledger, true)
}

func TestExecutorRetainsSpillSessionWithConfiguredUsageUntilClose(t *testing.T) {
	t.Parallel()
	gated := &commitGateStream{inner: testExecutorTextStream("answer"), gate: make(chan struct{})}
	ex, ctx, ledger, blob, prompt := spillReleaseFixture(t, gated)
	_ = prompt
	counter := &payloadLifetimeCounter{blob: blob}
	ex.Bus = hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{inlinePayloadSubmitHook{}}})
	ex.StreamUsage = accountingstream.New(counter, accountingstream.Config{})
	call := &aipapi.Call{
		ID:         "spill-usage-retention",
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: aipapi.DeliveryModeStreaming},
		Route:      aipapi.RouteIntent{Selector: "backend-1:model-1"},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartText, Text: "before-submit"}, {Kind: aipapi.ContentPartText, TextBlob: blob},
		}}},
	}
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	rs, ok := stream.(*retryRecvStream)
	if !ok {
		t.Fatalf("expected a canonical receive stream, got %T", stream)
	}
	recvPayloadCommit(ctx, t, rs)
	// Stream-usage accounting reads the request at terminal time, so the
	// session stays charged past commit while the response is still open.
	waitForLedgerUsed(t, ledger, false)
	close(gated.gate)
	drainToFinished(ctx, t, rs)
	if !counter.prepared || !counter.customer || counter.invalid {
		t.Fatalf("terminal CountCall: prepared=%v customer=%v invalid=%v", counter.prepared, counter.customer, counter.invalid)
	}
	if err := rs.Close(); err != nil {
		t.Fatal(err)
	}
	waitForLedgerUsed(t, ledger, true)
}
