// Terminal decision chokepoint: all-paths dispatch, continuation, evidence, and observability.

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	coreterm "github.com/aiproxer/aiproxer/internal/core/terminal"
	usagelimit "github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/internal/infra/conversationview"
	"github.com/aiproxer/aiproxer/internal/infra/conversationview/sdkadapter"
	schedulekit "github.com/aiproxer/aiproxer/internal/testkit/terminaldecision"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/controltool"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/steering"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/terminaldecision"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// RED contract: every non-authoritative terminal candidate must be able to
// hand a provider Continue result to the same core transaction that publishes
// B2. These tests deliberately use the existing retry/attempt/steering owners;
// they do not add a second transaction fixture or owner.
func TestTerminalDecisionAllPathsContinueEOFPublishesDistinctB2(t *testing.T) {
	_, stream, b1, authority, provider, opens := newTask91TerminalPathHarness(t, 1)

	_, _ = testRecvEOF(context.Background(), stream)

	assertTask91PublishedB2(t, stream, b1, authority, provider, opens)
}

func TestTerminalDecisionAllPathsContinueSurfacedFailurePublishesDistinctB2(t *testing.T) {
	_, stream, b1, authority, provider, opens := newTask91TerminalPathHarness(t, 1)

	_, _ = testRecvError(context.Background(), stream, errors.New("transport failure"))

	assertTask91PublishedB2(t, stream, b1, authority, provider, opens)
}

func TestTerminalDecisionAllPathsContinuePartialFailurePublishesDistinctB2(t *testing.T) {
	_, stream, b1, authority, provider, opens := newTask91TerminalPathHarness(t, 1)
	stream.responsePipeline.bus = hooks.New(hooks.Config{
		ResponsePartHooks: []sdkhooks.ResponsePartHook{
			failingResponsePartHookStub{err: errors.New("response hook failure")},
		},
	})

	testStoreInner(stream, &task91SingleEventStream{event: aipapi.Event{
		Kind:  aipapi.EventTextDelta,
		Delta: "partial output",
	}})
	_, _ = stream.Recv(context.Background())

	assertTask91PublishedB2(t, stream, b1, authority, provider, opens)
}

func TestTerminalDecisionAllPathsPrePublicationFailureFinalizesOriginalB1(t *testing.T) {
	terminal, stream, b1, authority, provider, opens := newTask91TerminalPathHarness(t, 1)
	stream.recovery.opener = func(context.Context, replacementOpenRequest) (replacementOpenResult, error) {
		opens.Add(1)
		return replacementOpenResult{}, errors.New("B2 admission unavailable")
	}

	_, _ = testRecvEOF(context.Background(), stream)

	if current := stream.attempt.snapshot(); current != b1 {
		t.Fatalf("pre-publication failure replaced B1 with %p", current)
	}
	if stream.terminal.requestTerminal().Owner().State() == sdkterminal.StateOpen {
		t.Fatal("pre-publication failure left the A-side request open")
	}
	if authority.settleCalls.Load() != 0 {
		t.Fatalf("pre-publication failure settled B1 %d times, want zero", authority.settleCalls.Load())
	}
	if provider.calls.Load() == 0 || opens.Load() != 1 {
		t.Fatalf("pre-publication path calls=%d opens=%d, want provider evaluation and one attempted B2", provider.calls.Load(), opens.Load())
	}
	outcome, _ := terminal.requestTerminal().Owner().Outcome()
	if outcome.Command == sdkterminal.CommandCancel {
		t.Fatal("transport EOF was misclassified as cancellation")
	}
}

func TestTerminalDecisionAllPathsTimeoutAndCancellationBypassProvider(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(*turnTerminal, requestTerminalFacts, *attemptSession, *responsePipeline)
	}{
		{name: "timeout", call: func(terminal *turnTerminal, request requestTerminalFacts, attempt *attemptSession, p *responsePipeline) {
			terminal.terminalizeTimeout(context.Background(), request, attempt, p)
		}},
		{name: "cancellation", call: func(terminal *turnTerminal, request requestTerminalFacts, attempt *attemptSession, p *responsePipeline) {
			terminal.terminalizeCancellation(context.Background(), request, attempt, p, "client canceled", false)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			terminal, stream, _, _, provider, _ := newTask91TerminalPathHarness(t, 1)
			tc.call(terminal, stream.facts.terminalFacts(), stream.attempt.require(), stream.responsePipeline)
			if provider.calls.Load() != 0 {
				t.Fatalf("authoritative %s invoked provider %d times", tc.name, provider.calls.Load())
			}
			if terminal.requestTerminal().Owner().State() == sdkterminal.StateOpen {
				t.Fatalf("authoritative %s left request terminal open", tc.name)
			}
		})
	}
}

func TestTerminalDecisionAllPathsGateReplacementIsAuthoritative(t *testing.T) {
	terminal, stream, _, authority, provider, _ := newTask91TerminalPathHarness(t, 1)

	err := terminal.terminalizeGateReplacement(context.Background(), stream.facts.terminalFacts(), stream.attempt.require(), stream.responsePipeline)
	if err == nil {
		t.Fatal("mandatory post-output recorder failure was converted to provider continuation")
	}
	if provider.calls.Load() != 0 {
		t.Fatalf("mandatory post-output recorder failure invoked provider %d times", provider.calls.Load())
	}
	if authority.settleCalls.Load() != 1 {
		t.Fatalf("gate replacement settled B1 %d times, want exactly once", authority.settleCalls.Load())
	}
}

func TestTerminalDecisionPlatformStopsAlwaysContinueProviderAtBoundedAttempt(t *testing.T) {
	provider := &task91TerminalDecisionProvider{continueThrough: -1}
	input := terminalDecisionInput(terminaldecision.CandidateCauseNormal, true)
	input.Policy.MaxContinuationAttempts = 2

	for attempt := range uint8(3) {
		input.Continuation.Attempt = attempt
		outcome := evaluateTerminalDecision(context.Background(), provider, input)
		if attempt < 2 && outcome.Decision.Kind != terminaldecision.DecisionContinue {
			t.Fatalf("attempt %d outcome = %#v, want Continue", attempt, outcome)
		}
		if attempt == 2 && (outcome.Decision.Kind != terminaldecision.DecisionAllowStop || outcome.Decision.Continue != nil) {
			t.Fatalf("attempt %d outcome = %#v, want bounded AllowStop", attempt, outcome)
		}
	}
	if got := provider.calls.Load(); got != 2 {
		t.Fatalf("provider calls = %d, want two calls before platform budget stop", got)
	}
}

func TestSelectedWithdrawal_BufferedFinishCannotContinue(t *testing.T) {
	terminal, stream, b1, authority, _, opens := newTask91TerminalPathHarness(t, 1)
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg(b1.bleg.ALegID, false, leglifecycle.LiveFacts{})
	defer a.End()
	b1.aScope = a
	terminal.aLegEndAuthority = &aLegEndAuthority{scope: a, mode: aLegEndBase}
	_, permit, err := a.BeginBLegLaunch(t.Context(), b1.bleg.BLegID)
	if err != nil {
		t.Fatal(err)
	}
	b1.bindLaunchPermit(permit)
	if _, err := permit.Commit(b1.lifecycleHandle()); err != nil {
		t.Fatal(err)
	}
	if !permit.TryMarkBridged() {
		t.Fatal("bridge refused")
	}
	usage := aipapi.Event{Kind: aipapi.EventUsageDelta, InputTokens: 7, OutputTokens: 3, UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true}, Accounting: aipapi.UsageAccountingMetadata{Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported, Authority: aipapi.UsageAuthorityAuthoritative}}
	b1.storeInner(aipapi.NewFixedEventStream([]aipapi.Event{usage, {Kind: aipapi.EventTextDelta, Delta: "already released"}, {Kind: aipapi.EventResponseFinished}}))
	ev, err := stream.Recv(t.Context())
	if err != nil || ev.InputTokens != 7 || ev.OutputTokens != 3 {
		t.Fatalf("provider usage: %+v %v", ev, err)
	}
	ev, err = stream.Recv(t.Context())
	if err != nil || ev.Delta != "already released" {
		t.Fatalf("content: %+v %v", ev, err)
	}
	var calls atomic.Int32
	terminal.terminalDecisionProvider = terminalDecisionProviderFunc{id: terminal.terminalDecisionProviderID, fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
		calls.Add(1)
		result, withdrawErr := c.TerminateBLeg(t.Context(), b1.bleg.ALegID, b1.bleg.BLegID)
		if withdrawErr != nil || !result.Accepted {
			return terminaldecision.Decision{}, errors.New("test withdrawal refused")
		}
		return task91ContinueDecision(), nil
	}}
	ev, err = stream.Recv(t.Context())
	if !errors.Is(err, leglifecycle.ErrOperatorTerminated) || ev.Kind != "" {
		t.Fatalf("finish escaped: %+v %v", ev, err)
	}
	if calls.Load() != 1 || opens.Load() != 0 || stream.attempt.snapshot() != b1 {
		t.Fatalf("provider=%d continuation opens=%d", calls.Load(), opens.Load())
	}
	if got := stream.responsePipeline.operatorUsageForFinalize(); got.InputTokens != 7 || got.OutputTokens != 3 {
		t.Fatalf("available usage lost: %+v", got)
	}
	if authority.settleCalls.Load() != 1 {
		t.Fatalf("settlements=%d", authority.settleCalls.Load())
	}
	if !terminal.finished() || a.Err() != nil {
		t.Fatalf("terminal=%v shared scope=%v", terminal.finished(), a.Err())
	}
	if _, err := stream.Recv(t.Context()); !errors.Is(err, leglifecycle.ErrOperatorTerminated) {
		t.Fatalf("repeat terminal: %v", err)
	}
	if authority.settleCalls.Load() != 1 || opens.Load() != 0 {
		t.Fatal("terminal effects repeated")
	}
}

func TestSelectedWithdrawal_ErrorDecisionCannotContinue(t *testing.T) {
	terminal, stream, b1, authority, _, opens := newTask91TerminalPathHarness(t, 1)
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := c.StartObservedALeg(b1.bleg.ALegID, false, leglifecycle.LiveFacts{})
	defer a.End()
	b1.aScope = a
	terminal.aLegEndAuthority = &aLegEndAuthority{scope: a, mode: aLegEndBase}
	_, permit, err := a.BeginBLegLaunch(t.Context(), b1.bleg.BLegID)
	if err != nil {
		t.Fatal(err)
	}
	b1.bindLaunchPermit(permit)
	if _, err := permit.Commit(b1.lifecycleHandle()); err != nil {
		t.Fatal(err)
	}
	if !permit.TryMarkBridged() {
		t.Fatal("bridge refused")
	}
	terminal.terminalDecisionProvider = terminalDecisionProviderFunc{id: terminal.terminalDecisionProviderID, fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
		_, err := c.TerminateBLeg(t.Context(), b1.bleg.ALegID, b1.bleg.BLegID)
		return task91ContinueDecision(), err
	}}
	terminal.continuationTransaction = func(context.Context, terminaldecision.ContinuationIntent) (bool, error) {
		opens.Add(1)
		return true, nil
	}
	b1.storeInner(&attemptSessionReplacementResourceStream{recvErr: errors.New("upstream failure")})
	ev, err := stream.Recv(t.Context())
	if !errors.Is(err, leglifecycle.ErrOperatorTerminated) || ev.Kind != "" {
		t.Fatalf("failure: %+v %v", ev, err)
	}
	if opens.Load() != 0 || !terminal.finished() || authority.settleCalls.Load() != 1 {
		t.Fatalf("continuation=%d finished=%v settlements=%d", opens.Load(), terminal.finished(), authority.settleCalls.Load())
	}
}

func newTask91TerminalPathHarness(t *testing.T, continueThrough int32) (*turnTerminal, *retryRecvStream, *attemptSession, *recordingAuthorityService, *task91TerminalDecisionProvider, *atomic.Int32) {
	t.Helper()
	terminal, stream, b1, authority, _ := newContinuationRedHarness(t, nil)
	provider := &task91TerminalDecisionProvider{continueThrough: continueThrough}
	terminal.terminalDecisionProvider = provider
	terminal.terminalDecisionProviderID = provider.ID()
	terminal.terminalDecisionProviderHasID = true
	terminal.continuationTransaction = func(ctx context.Context, intent terminaldecision.ContinuationIntent) (bool, error) {
		return runContinuationTransaction(ctx, terminal, stream, intent)
	}
	var opens atomic.Int32
	opener := stream.recovery.opener
	stream.recovery.opener = func(ctx context.Context, req replacementOpenRequest) (replacementOpenResult, error) {
		opens.Add(1)
		return opener(ctx, req)
	}
	return terminal, stream, b1, authority, provider, &opens
}

func assertTask91PublishedB2(t *testing.T, stream *retryRecvStream, b1 *attemptSession, authority *recordingAuthorityService, provider *task91TerminalDecisionProvider, opens *atomic.Int32) {
	t.Helper()
	current := stream.attempt.snapshot()
	if current == nil || current == b1 {
		t.Fatalf("current attempt = %p, want distinct published B2", current)
	}
	if opens.Load() != 1 {
		t.Fatalf("B2 opener calls = %d, want exactly one", opens.Load())
	}
	if provider.calls.Load() < 1 {
		t.Fatal("candidate did not invoke terminal decision provider")
	}
	if authority.settleCalls.Load() != 1 {
		t.Fatalf("B1 settlement calls = %d, want exactly one", authority.settleCalls.Load())
	}
}

type task91TerminalDecisionProvider struct {
	calls           atomic.Int32
	continueThrough int32
}

func (*task91TerminalDecisionProvider) ID() string { return "task91-red-provider" }

func (p *task91TerminalDecisionProvider) Decide(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
	call := p.calls.Add(1)
	if p.continueThrough < 0 || call <= p.continueThrough {
		return task91ContinueDecision(), nil
	}
	return terminaldecision.Decision{Kind: terminaldecision.DecisionAllowStop, ReasonCode: "bounded-stop"}, nil
}

func task91ContinueDecision() terminaldecision.Decision {
	return terminaldecision.Decision{
		Kind:       terminaldecision.DecisionContinue,
		ReasonCode: "continue",
		Continue: &terminaldecision.ContinuationIntent{
			TrajectoryRef: "trajectory-task91",
			Instruction:   "continue the already accepted work",
			Provenance:    "internal-control",
			ReasonCode:    "continue",
		},
	}
}

type task91SingleEventStream struct {
	event aipapi.Event
	done  bool
}

func (s *task91SingleEventStream) Recv(context.Context) (aipapi.Event, error) {
	if s.done {
		return aipapi.Event{}, errors.New("task91: stream exhausted")
	}
	s.done = true
	return s.event, nil
}

func (*task91SingleEventStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{}
}

func (*task91SingleEventStream) Close() error { return nil }

type terminalDecisionAuxiliaryProjectionClient struct{ id string }

func (terminalDecisionAuxiliaryProjectionClient) Collect(context.Context, auxiliary.Request) (aipapi.Collected, error) {
	return aipapi.Collected{}, nil
}

func (terminalDecisionAuxiliaryProjectionClient) Stream(context.Context, auxiliary.Request) (aipapi.EventStream, error) {
	return nil, nil
}

func TestTerminalDecisionInput_CapturesImmutableAuxiliaryClientAndCopiesToChild(t *testing.T) {
	t.Parallel()

	parentAux := terminalDecisionAuxiliaryProjectionClient{id: "parent"}
	replacementAux := terminalDecisionAuxiliaryProjectionClient{id: "replacement"}
	parentSnapshot := extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{Aux: parentAux})
	replacementSnapshot := extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{Aux: replacementAux})
	executor := &Executor{ExtensionRuntime: ExtensionRuntime{RuntimeSnapshot: parentSnapshot}}
	parent := newTurnTerminal()
	bindTurnTerminalRuntime(parent, executor)

	request := requestTerminalFacts{call: aipapi.Call{ID: "request"}, traceID: "trace", aLegID: "a-leg"}
	input := mustTerminalDecisionInput(t, parent, sdkterminal.CommandNormalFinish, request, nil, nil, coreterm.NewAccumulatorSnapshot(nil, false))
	if input.Auxiliary != parentAux {
		t.Fatalf("input auxiliary=%T/%v, want parent snapshot client", input.Auxiliary, input.Auxiliary)
	}

	executor.RuntimeSnapshot = replacementSnapshot
	inputAfterReload := mustTerminalDecisionInput(t, parent, sdkterminal.CommandNormalFinish, request, nil, nil, coreterm.NewAccumulatorSnapshot(nil, false))
	if inputAfterReload.Auxiliary != parentAux {
		t.Fatalf("input auxiliary changed after snapshot replacement: %T/%v", inputAfterReload.Auxiliary, inputAfterReload.Auxiliary)
	}

	child := newTurnTerminalWithSharedALeg(parent)
	bindTurnTerminalRuntime(child, executor)
	childInput := mustTerminalDecisionInput(t, child, sdkterminal.CommandNormalFinish, request, nil, nil, coreterm.NewAccumulatorSnapshot(nil, false))
	if childInput.Auxiliary != parentAux {
		t.Fatalf("child input auxiliary=%T/%v, want parent snapshot client", childInput.Auxiliary, childInput.Auxiliary)
	}
}

// RED contract: evaluateTerminalDecision is the one bounded runtime evaluator.
// Its production return type is a small normalized outcome retaining
// OutputCommitted and Decision, with no retry or failover classification.
type terminalDecisionProviderFunc struct {
	id string
	fn func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error)
}

func (p terminalDecisionProviderFunc) ID() string { return p.id }

func (p terminalDecisionProviderFunc) Decide(ctx context.Context, in terminaldecision.Input) (terminaldecision.Decision, error) {
	return p.fn(ctx, in)
}

func TestTerminalDecisionChokepointNilProviderPassesThroughWithoutCall(t *testing.T) {
	t.Parallel()
	got := evaluateTerminalDecision(context.Background(), nil, terminalDecisionInput(terminaldecision.CandidateCauseNormal, false))
	if got.Decision.Kind != terminaldecision.DecisionAllowStop || got.Decision.Continue != nil {
		t.Fatalf("nil provider outcome = %#v, want allow-stop without continuation", got)
	}
	if got.OutputCommitted {
		t.Fatal("nil provider changed output commitment")
	}
}

func TestTerminalDecisionChokepointCandidateCausesUseOneSeam(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		cause    terminaldecision.CandidateCause
		wantKind terminaldecision.DecisionKind
	}{
		{name: "normal", cause: terminaldecision.CandidateCauseNormal, wantKind: terminaldecision.DecisionContinue},
		{name: "transport", cause: terminaldecision.CandidateCauseTransport, wantKind: terminaldecision.DecisionContinue},
		{name: "limit", cause: terminaldecision.CandidateCauseLimit, wantKind: terminaldecision.DecisionContinue},
		{name: "provider error seam", cause: terminaldecision.CandidateCauseProviderError, wantKind: terminaldecision.DecisionContinue},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := terminalDecisionProviderFunc{id: "candidate-provider", fn: func(_ context.Context, in terminaldecision.Input) (terminaldecision.Decision, error) {
				if in.Candidate.Cause != tc.cause {
					t.Fatalf("provider saw cause %v, want %v", in.Candidate.Cause, tc.cause)
				}
				return continueDecision(), nil
			}}
			got := evaluateTerminalDecision(context.Background(), provider, terminalDecisionInput(tc.cause, false))
			if got.Decision.Kind != tc.wantKind {
				t.Fatalf("cause %v outcome = %#v, want kind %q", tc.cause, got, tc.wantKind)
			}
			if tc.wantKind == terminaldecision.DecisionContinue && got.Decision.Continue == nil {
				t.Fatalf("cause %v lost continuation intent", tc.cause)
			}
			if tc.wantKind != terminaldecision.DecisionContinue && got.Decision.Continue != nil {
				t.Fatalf("cause %v continued despite authoritative stop", tc.cause)
			}
		})
	}
}

func TestTerminalDecisionChokepointCommandCandidateCauseMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		command sdkterminal.Command
		want    terminaldecision.CandidateCause
	}{
		{command: sdkterminal.CommandNormalFinish, want: terminaldecision.CandidateCauseNormal},
		{command: sdkterminal.CommandEOF, want: terminaldecision.CandidateCauseTransport},
		{command: sdkterminal.CommandCancel, want: terminaldecision.CandidateCauseCancellation},
		{command: sdkterminal.CommandClose, want: terminaldecision.CandidateCauseCancellation},
		{command: sdkterminal.CommandTimeout, want: terminaldecision.CandidateCauseCancellation},
		{command: sdkterminal.CommandPartialError, want: terminaldecision.CandidateCauseProviderError},
	}
	for _, tc := range cases {
		t.Run(string(tc.command), func(t *testing.T) {
			t.Parallel()
			if got := decisionCandidateCause(tc.command); got != tc.want {
				t.Fatalf("command %q candidate cause = %q, want %q", tc.command, got, tc.want)
			}
		})
	}
}

func TestTerminalDecisionChokepointProviderErrorPanicMalformedUnknownNormalizeBoundedAllowStop(t *testing.T) {
	t.Parallel()
	const attackerText = "attacker-controlled-provider-detail-should-not-escape"
	cases := []struct {
		name string
		fn   func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error)
	}{
		{name: "provider error", fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
			return terminaldecision.Decision{}, errors.New(attackerText)
		}},
		{name: "provider panic", fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
			panic(attackerText)
		}},
		{name: "malformed", fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
			return terminaldecision.Decision{Kind: terminaldecision.DecisionContinue, ReasonCode: "malformed"}, nil
		}},
		{name: "unknown", fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
			return terminaldecision.Decision{Kind: terminaldecision.DecisionKind(strings.Repeat("unknown-", 1024)), ReasonCode: "unknown"}, nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			provider := terminalDecisionProviderFunc{id: "failure-provider", fn: func(ctx context.Context, in terminaldecision.Input) (terminaldecision.Decision, error) {
				calls.Add(1)
				return tc.fn(ctx, in)
			}}
			got := evaluateTerminalDecision(context.Background(), provider, terminalDecisionInput(terminaldecision.CandidateCauseNormal, true))
			if calls.Load() != 1 {
				t.Fatalf("%s provider calls = %d, want exactly one", tc.name, calls.Load())
			}
			if got.Decision.Kind != terminaldecision.DecisionAllowStop || got.Decision.Continue != nil {
				t.Fatalf("%s outcome = %#v, want bounded allow-stop", tc.name, got)
			}
			if !got.OutputCommitted {
				t.Fatal("failure normalization dropped committed-output evidence")
			}
			if len(got.Decision.ReasonCode) > terminaldecision.MaxReasonCodeBytes {
				t.Fatalf("%s reason code exceeds bound", tc.name)
			}
			if strings.Contains(got.Decision.ReasonCode, attackerText) || strings.Contains(got.Decision.ReasonCode, "unknown-") {
				t.Fatalf("%s leaked attacker text in reason code %q", tc.name, got.Decision.ReasonCode)
			}
		})
	}
}

func TestTerminalDecisionChokepointCancellationIsAuthoritativeBeforeProvider(t *testing.T) {
	t.Parallel()
	for _, cause := range []terminaldecision.CandidateCause{
		terminaldecision.CandidateCauseRefusal,
		terminaldecision.CandidateCauseContentFilter,
		terminaldecision.CandidateCauseCancellation,
		terminaldecision.CandidateCauseAuthorityDenied,
	} {
		t.Run(string(cause), func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			turn := newTurnTerminal()
			attempt, _ := newAuthorityTerminalDecisionAttempt(t)
			provider := terminalDecisionProviderFunc{id: "cancellation-provider", fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
				calls.Add(1)
				return continueDecision(), nil
			}}
			result := turn.terminalizeTurnWithDecision(context.Background(), provider, terminalDecisionInput(cause, false), sdkterminal.CommandCancel, attempt)
			if !result.Won || result.Outcome.Command != sdkterminal.CommandCancel || result.Outcome.Code == "" || calls.Load() != 0 {
				t.Fatalf("cause %v result = %#v, provider calls = %d, want cancel winner with no provider call", cause, result, calls.Load())
			}
			if result.Outcome.Snapshot.OutputCommitted() && result.Outcome.Command == sdkterminal.CommandCancel {
				t.Fatal("cancellation unexpectedly published continuation evidence")
			}
		})
	}
}

func TestTerminalDecisionChokepointBlockedProviderPreventsTerminalClaim(t *testing.T) {
	turn := newTurnTerminal()
	attempt, auth := newAuthorityTerminalDecisionAttempt(t)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan coreterm.Result, 1)
	ctx, cancel := context.WithCancel(context.Background())
	var releaseOnce sync.Once
	releaseProvider := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseProvider)
	var wg sync.WaitGroup
	wg.Add(1)
	t.Cleanup(func() { cancel(); releaseProvider(); waitTerminalGoroutines(&wg) })
	provider := terminalDecisionProviderFunc{id: "blocking-provider", fn: func(ctx context.Context, _ terminaldecision.Input) (terminaldecision.Decision, error) {
		close(started)
		select {
		case <-release:
			return terminaldecision.Decision{Kind: terminaldecision.DecisionAllowStop, ReasonCode: "complete"}, nil
		case <-ctx.Done():
			return terminaldecision.Decision{}, ctx.Err()
		}
	}}
	go func() {
		defer wg.Done()
		done <- turn.terminalizeTurnWithDecision(ctx, provider, terminalDecisionInput(terminaldecision.CandidateCauseNormal, false), sdkterminal.CommandEOF, attempt)
	}()
	awaitSignal(t, started)
	if turn.requestTerminal().Owner().State() != sdkterminal.StateOpen || attempt.terminal.Owner().State() != sdkterminal.StateOpen {
		t.Fatal("terminal owner claimed while provider decision was blocked")
	}
	select {
	case <-done:
		t.Fatal("terminal integration returned while provider decision was blocked")
	default:
	}
	releaseProvider()
	result := awaitTerminalResult(t, done)
	if !result.Won || turn.requestTerminal().Owner().State() == sdkterminal.StateOpen || attempt.terminal.Owner().State() == sdkterminal.StateOpen {
		t.Fatalf("terminal integration result = %#v, want one settled A/B terminal", result)
	}
	requestOutcome, requestClaimed := turn.requestTerminal().Owner().Outcome()
	attemptOutcome, attemptClaimed := attempt.terminal.Owner().Outcome()
	if !requestClaimed || requestOutcome.Scope != sdkterminal.ScopeRequest || !attemptClaimed || attemptOutcome.Scope != sdkterminal.ScopeAttempt {
		t.Fatalf("terminal outcomes = request(%#v,%t) attempt(%#v,%t), want exactly one A and one B settlement", requestOutcome, requestClaimed, attemptOutcome, attemptClaimed)
	}
	if auth.settleCalls.Load() != 1 {
		t.Fatalf("attempt authority settlements = %d, want exactly one", auth.settleCalls.Load())
	}
}

func TestTerminalDecisionChokepointCommittedOutputPreservesContinueWithoutRetryOrFailover(t *testing.T) {
	t.Parallel()
	input := terminalDecisionInput(terminaldecision.CandidateCauseTransport, true)
	got := evaluateTerminalDecision(context.Background(), terminalDecisionProviderFunc{id: "post-output-provider", fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
		return continueDecision(), nil
	}}, input)
	if got.Decision.Kind != terminaldecision.DecisionContinue || got.Decision.Continue == nil {
		t.Fatalf("committed-output outcome = %#v, want valid continue", got)
	}
	if !got.OutputCommitted {
		t.Fatal("committed-output evidence was not retained")
	}
	// The normalized outcome intentionally has no retry/failover classification.
}

func TestTerminalDecisionChokepointFinalDecisionIsSharedAcrossCandidateKeys(t *testing.T) {
	var calls atomic.Int32
	provider := terminalDecisionProviderFunc{id: "shared-final-provider", fn: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
		calls.Add(1)
		return terminaldecision.Decision{Kind: terminaldecision.DecisionAllowStop, ReasonCode: "complete"}, nil
	}}
	turn := newTurnTerminal()
	attempt, _ := newAuthorityTerminalDecisionAttempt(t)
	firstInput := terminalDecisionInput(terminaldecision.CandidateCauseNormal, false)
	firstInput.Candidate.Reference = "candidate-1"
	secondInput := firstInput
	secondInput.Candidate.Reference = "candidate-2"
	first := turn.terminalizeTurnWithDecision(context.Background(), provider, firstInput, sdkterminal.CommandEOF, attempt)
	second := turn.terminalizeTurnWithDecision(context.Background(), provider, secondInput, sdkterminal.CommandEOF, attempt)
	if !first.Won || second.Won {
		t.Fatalf("terminal results = %#v, %#v, want one winner", first, second)
	}
	if calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want one shared final evaluation", calls.Load())
	}
}

func TestTerminalDecisionChokepointCancellationBarrierHasOneTerminalWinner(t *testing.T) {
	turn := newTurnTerminal()
	attempt, auth := newAuthorityTerminalDecisionAttempt(t)
	started := make(chan struct{})
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var releaseOnce sync.Once
	releaseProvider := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseProvider)
	var startedOnce sync.Once
	var providerCalls atomic.Int32
	provider := terminalDecisionProviderFunc{id: "barrier-provider", fn: func(ctx context.Context, _ terminaldecision.Input) (terminaldecision.Decision, error) {
		providerCalls.Add(1)
		startedOnce.Do(func() { close(started) })
		select {
		case <-release:
			return continueDecision(), nil
		case <-ctx.Done():
			return continueDecision(), nil
		}
	}}
	results := make(chan coreterm.Result, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	t.Cleanup(func() { cancel(); releaseProvider(); waitTerminalGoroutines(&wg) })
	for range 2 {
		go func() {
			defer wg.Done()
			results <- turn.terminalizeTurnWithDecision(ctx, provider, terminalDecisionInput(terminaldecision.CandidateCauseNormal, false), sdkterminal.CommandCancel, attempt)
		}()
	}
	awaitSignal(t, started)
	cancel()
	releaseProvider()
	first := awaitTerminalResult(t, results)
	second := awaitTerminalResult(t, results)
	if first.Won == second.Won {
		t.Fatalf("terminal claim results = %#v, %#v, want one winner and one loser", first, second)
	}
	if turn.requestTerminal().Owner().State() == sdkterminal.StateOpen || attempt.terminal.Owner().State() == sdkterminal.StateOpen {
		t.Fatal("cancellation barrier did not settle both terminal owners")
	}
	requestOutcome, requestClaimed := turn.requestTerminal().Owner().Outcome()
	if !requestClaimed || requestOutcome.Command != sdkterminal.CommandCancel {
		t.Fatalf("request outcome = %#v (claimed=%t), want cancellation winner", requestOutcome, requestClaimed)
	}
	if auth.settleCalls.Load() != 1 {
		t.Fatalf("attempt authority settlements = %d, want exactly one", auth.settleCalls.Load())
	}
	if providerCalls.Load() != 1 {
		t.Fatalf("provider calls = %d, want one shared evaluation", providerCalls.Load())
	}
}

func TestTerminalDecisionChokepointTimeoutNormalizesWithoutAttackerText(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	started := make(chan struct{})
	var calls atomic.Int32
	resultCh := make(chan coreterm.Result, 1)
	turn := newTurnTerminal()
	attempt, _ := newAuthorityTerminalDecisionAttempt(t)
	var wg sync.WaitGroup
	wg.Add(1)
	t.Cleanup(func() { waitTerminalGoroutines(&wg) })
	go func() {
		defer wg.Done()
		resultCh <- turn.terminalizeTurnWithDecision(ctx, terminalDecisionProviderFunc{id: "timeout-provider", fn: func(_ context.Context, _ terminaldecision.Input) (terminaldecision.Decision, error) {
			calls.Add(1)
			close(started)
			return terminaldecision.Decision{}, context.DeadlineExceeded
		}}, terminalDecisionInput(terminaldecision.CandidateCauseNormal, false), sdkterminal.CommandCancel, attempt)
	}()
	awaitSignal(t, started)
	got := awaitTerminalResult(t, resultCh)
	if calls.Load() != 1 {
		t.Fatalf("timeout provider calls = %d, want exactly one", calls.Load())
	}
	if !got.Won || got.Outcome.Command != sdkterminal.CommandCancel {
		t.Fatalf("timeout outcome = %#v, want bounded cancellation", got)
	}
	if got.Err != nil && strings.Contains(got.Err.Error(), "context deadline exceeded") {
		t.Fatalf("timeout leaked raw provider error: %v", got.Err)
	}
}

func TestTerminalDecisionChokepointExpiredInputDeadlineCannotBlockProvider(t *testing.T) {
	const attackerText = "raw-deadline-provider-detail"
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseProvider := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseProvider)
	var wg sync.WaitGroup
	wg.Add(1)
	t.Cleanup(func() { releaseProvider(); waitTerminalGoroutines(&wg) })
	var calls atomic.Int32
	resultCh := make(chan terminaldecision.Decision, 1)
	input := terminalDecisionInput(terminaldecision.CandidateCauseNormal, false)
	input.Deadline = time.Now().Add(-time.Minute)
	go func() {
		defer wg.Done()
		outcome := evaluateTerminalDecision(context.Background(), terminalDecisionProviderFunc{id: "deadline-provider", fn: func(ctx context.Context, _ terminaldecision.Input) (terminaldecision.Decision, error) {
			calls.Add(1)
			select {
			case <-release:
				return terminaldecision.Decision{}, errors.New(attackerText)
			case <-ctx.Done():
				return terminaldecision.Decision{}, ctx.Err()
			}
		}}, input)
		resultCh <- outcome.Decision
	}()
	var got terminaldecision.Decision
	select {
	case got = <-resultCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expired input deadline allowed evaluator/provider to block")
	}
	if calls.Load() > 1 {
		t.Fatalf("deadline provider calls = %d, want zero or one", calls.Load())
	}
	if got.Kind != terminaldecision.DecisionAllowStop || got.Continue != nil {
		t.Fatalf("expired deadline outcome = %#v, want allow-stop without continuation", got)
	}
	if len(got.ReasonCode) > terminaldecision.MaxReasonCodeBytes || strings.Contains(got.ReasonCode, attackerText) || strings.Contains(got.ReasonCode, "context deadline") {
		t.Fatalf("expired deadline leaked unbounded/raw reason: %q", got.ReasonCode)
	}
}

func terminalDecisionInput(cause terminaldecision.CandidateCause, outputCommitted bool) terminaldecision.Input {
	return terminaldecision.Input{
		Candidate:    terminaldecision.CanonicalTerminalCandidate{Cause: cause, Reference: "candidate-1", OutputCommitted: outputCommitted},
		Request:      terminaldecision.RequestIdentity{RequestID: "request-1", TraceID: "trace-1", ALegID: "a-leg-1", BLegID: "b-leg-1"},
		Policy:       terminaldecision.PolicySnapshot{Revision: "policy-1", MaxContinuationAttempts: 2},
		Continuation: terminaldecision.ContinuationEvidence{TrajectoryRef: "trajectory-1", Attempt: 1},
		Deadline:     time.Now().Add(time.Minute),
	}
}

func continueDecision() terminaldecision.Decision {
	return terminaldecision.Decision{Kind: terminaldecision.DecisionContinue, ReasonCode: "continue", Continue: &terminaldecision.ContinuationIntent{TrajectoryRef: "trajectory-1", ControlRef: "control-1", Provenance: "internal-control", ReasonCode: "continue"}}
}

func awaitSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	t.Cleanup(func() { timer.Stop() })
	select {
	case <-signal:
	case <-timer.C:
		t.Fatal("timed out waiting for provider barrier")
	}
}

func awaitTerminalResult(t *testing.T, results <-chan coreterm.Result) coreterm.Result {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	t.Cleanup(func() { timer.Stop() })
	select {
	case result := <-results:
		return result
	case <-timer.C:
		t.Fatal("timed out waiting for terminal decision result")
		return coreterm.Result{}
	}
}

func waitTerminalGoroutines(wg *sync.WaitGroup) {
	joined := make(chan struct{})
	go func() {
		wg.Wait()
		close(joined)
	}()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-joined:
	case <-timer.C:
	}
}

func newAuthorityTerminalDecisionAttempt(t *testing.T) (*attemptSession, *recordingAuthorityService) {
	t.Helper()
	auth := &recordingAuthorityService{
		admitResult: usagelimit.AdmissionResult{
			Allowed: true, Reserved: true, ReservationID: "terminal-decision-reservation",
			ReservedAmount: authorityInputAmount(7),
		},
		status: controlplane.AccountingAuthorityStatus{State: controlplane.AccountingAuthorityReady},
	}
	ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
	lifecycle := testAuthorityLifecycle(ex, attemptAuthorityState{
		admissionInput: testAuthorityAdmissionInput(7), admissionResult: auth.admitResult,
	}, authorityCandidate())
	return newAttemptSession(attemptSessionInput{
		bleg: b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, cand: authorityCandidate(), authority: lifecycle,
	}), auth
}

func TestContinuationTransactionCancellationWinsAndJoinsOpenedWork(t *testing.T) {
	schedule := schedulekit.CancellationRaceSchedule()
	terminalOwner, stream, b1, authority, store := newContinuationRedHarness(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	started := make(chan struct{})
	var startOnce sync.Once
	var opened *continuationCountingManagedStream
	stream.recovery.opener = func(ctx context.Context, _ replacementOpenRequest) (replacementOpenResult, error) {
		startOnce.Do(func() { close(started) })
		opened = &continuationCountingManagedStream{}
		b2 := continuationOpenResult(t, b1)
		b2.ready.session.storeInner(opened)
		// Cancellation wins between open and publication. The transaction must
		// dispose the prepared B2 and deactivate partial steering before return.
		<-ctx.Done()
		return b2, nil
	}
	result := make(chan struct {
		published bool
		err       error
	}, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		published, err := runContinuationTransaction(ctx, terminalOwner, stream, continuationIntent())
		result <- struct {
			published bool
			err       error
		}{published: published, err: err}
	})
	awaitSignal(t, started)
	schedule.Cancel.Arrive()
	cancel()
	out := <-result
	wg.Wait()
	if out.published {
		t.Fatalf("cancellation published B2: err=%v", out.err)
	}
	if !errors.Is(out.err, context.Canceled) && out.err == nil {
		t.Fatal("cancellation did not produce a bounded cancellation outcome")
	}
	if stream.attempt.snapshot() != b1 {
		t.Fatal("cancellation replaced current B1")
	}
	if authority.settleCalls.Load() != 0 {
		t.Fatalf("B1 settlement calls = %d, want zero when cancellation wins before publication", authority.settleCalls.Load())
	}
	if opened == nil || opened.cancelCalls.Load() != 1 || opened.closeCalls.Load() != 1 {
		t.Fatalf("opened B2 cleanup = %+v, want one Cancel and one Close", opened)
	}
	if store.deactivateCalls.Load() != 1 {
		t.Fatalf("partial overlay deactivation calls = %d, want one", store.deactivateCalls.Load())
	}
	if terminalOwner.requestTerminal().Owner().State() == sdkterminal.StateOpen {
		t.Fatal("cancellation left the A-side terminal open")
	}
}

func TestContinuationTransactionDoesNotReplayCompletedToolEffects(t *testing.T) {
	terminalOwner, stream, b1, _, _ := newContinuationRedHarness(t, nil)
	completed := []aipapi.Event{
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "tool-1", ToolName: "read"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "tool-1", Delta: `{"path":"already-read"}`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "tool-1"},
	}
	for _, event := range completed {
		stream.responsePipeline.rememberClientEvent(event)
	}
	want := stream.responsePipeline.committedToolEventsSnapshot()
	if len(want) != len(completed) {
		t.Fatalf("completed tool evidence = %d, want %d", len(want), len(completed))
	}
	var openerCalls atomic.Int32
	stream.recovery.opener = func(_ context.Context, req replacementOpenRequest) (replacementOpenResult, error) {
		openerCalls.Add(1)
		if got := countToolEvents(req.pinnedFacts.baseline); got != 0 {
			t.Fatalf("completed tool effects were replayed into B2 input: %d tool items", got)
		}
		return continuationOpenResult(t, b1), nil
	}
	published, err := runContinuationTransaction(context.Background(), terminalOwner, stream, continuationIntent())
	if err != nil || !published {
		t.Fatalf("continuation with completed tool effects = published %v, err %v", published, err)
	}
	if got := len(stream.responsePipeline.committedToolEventsSnapshot()); got != len(want) {
		t.Fatalf("completed tool evidence count after continuation = %d, want %d", got, len(want))
	}
	if openerCalls.Load() != 1 {
		t.Fatalf("B2 opener calls = %d, want one; completed tool effect was not re-executed", openerCalls.Load())
	}
}

func TestContinuationTransactionFinalOverlayCleanupIsIdempotent(t *testing.T) {
	terminalOwner, stream, b1, _, store := newContinuationRedHarness(t, nil)
	stream.recovery.opener = func(_ context.Context, _ replacementOpenRequest) (replacementOpenResult, error) {
		return continuationOpenResult(t, b1), nil
	}
	published, err := runContinuationTransaction(context.Background(), terminalOwner, stream, continuationIntent())
	if err != nil || !published {
		t.Fatalf("continuation = published %v, err %v", published, err)
	}
	if err := deactivateContinuationOverlay(context.Background(), terminalOwner, b1.bleg.ALegID); err != nil {
		t.Fatalf("first final overlay deactivation: %v", err)
	}
	if err := deactivateContinuationOverlay(context.Background(), terminalOwner, b1.bleg.ALegID); err != nil {
		t.Fatalf("repeated final overlay deactivation: %v", err)
	}
	snap, err := store.Snapshot(context.Background(), b1.bleg.ALegID)
	if err != nil {
		t.Fatalf("conversation snapshot: %v", err)
	}
	if len(snap.Steering) != 0 {
		t.Fatalf("final continuation left active overlays: %+v", snap.Steering)
	}
	if store.deactivateCalls.Load() != 2 {
		t.Fatalf("overlay deactivation calls = %d, want exactly two idempotent calls", store.deactivateCalls.Load())
	}
}

func TestContinuationTransactionSourceUsesCanonicalWriterAndNoDirectCallAppend(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var source strings.Builder
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		data, readErr := os.ReadFile(entry.Name())
		if readErr != nil {
			t.Fatal(readErr)
		}
		if strings.Contains(string(data), "runContinuationTransaction") {
			source.Write(data)
		}
	}
	src := source.String()
	if src == "" {
		t.Fatal("missing Task 4.2 runContinuationTransaction implementation")
	}
	if !strings.Contains(src, "sdkadapter.NewWriter") && !strings.Contains(src, "NewWriterWithObserver") && !strings.Contains(src, "steeringWriterFactory") {
		t.Fatal("continuation transaction does not use the canonical steering writer")
	}
	for _, forbidden := range []string{
		"Call.Messages = append",
		"Call.Items = append",
		"Messages = append",
		"Items = append",
	} {
		if strings.Contains(src, forbidden) {
			t.Fatalf("continuation transaction directly appends hidden content with %q", forbidden)
		}
	}
}

func countToolEvents(call aipapi.Call) int {
	count := 0
	for _, item := range call.Items {
		if item.Kind == aipapi.ItemKindToolCall || item.Kind == aipapi.ItemKindToolResult {
			count++
		}
	}
	return count
}

type continuationCountingManagedStream struct {
	closeCalls  atomic.Int32
	cancelCalls atomic.Int32
}

func (s *continuationCountingManagedStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if ctx == nil {
		return aipapi.Event{}, context.Canceled
	}
	<-ctx.Done()
	return aipapi.Event{}, ctx.Err()
}

func (s *continuationCountingManagedStream) Close() error {
	s.closeCalls.Add(1)
	return nil
}

func (s *continuationCountingManagedStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	s.cancelCalls.Add(1)
	return aipapi.CancelResult{Mode: aipapi.CancelModeCloseOnly}
}

var _ aipapi.ManagedEventStream = (*continuationCountingManagedStream)(nil)

func TestContinuationCarriesProviderIntentMetadataToB2TerminalDecisionInput(t *testing.T) {
	terminalOwner, stream, b1, _, _ := newContinuationRedHarness(t, nil)
	intent := continuationIntent()
	intent.TrajectoryRef = "provider-trajectory"
	intent.ControlRef = "provider-control"

	var pinned requestTerminalFacts
	var b2 *attemptSession
	stream.recovery.opener = func(_ context.Context, req replacementOpenRequest) (replacementOpenResult, error) {
		pinned = req.pinnedFacts.terminalFacts()
		out := continuationOpenResult(t, b1)
		b2 = out.ready.session
		return out, nil
	}

	published, err := runContinuationTransaction(context.Background(), terminalOwner, stream, intent)
	if err != nil || !published {
		t.Fatalf("continuation = published %v, err %v", published, err)
	}
	if !pinned.continuationIntent.set {
		t.Fatal("B2 pinned facts did not retain provider continuation metadata")
	}

	input := mustTerminalDecisionInput(t, terminalOwner,
		sdkterminal.CommandNormalFinish,
		pinned,
		b2,
		stream.responsePipeline,
		coreterm.NewAccumulatorSnapshot(nil, true),
	)
	wantAttempt := uint8(b1.bleg.Seq + 1)
	if input.Continuation.TrajectoryRef != intent.TrajectoryRef {
		t.Fatalf("continuation trajectory = %q, want %q", input.Continuation.TrajectoryRef, intent.TrajectoryRef)
	}
	if input.Evidence.Lineage.ProgressRef != intent.ControlRef {
		t.Fatalf("evidence progress ref = %q, want %q", input.Evidence.Lineage.ProgressRef, intent.ControlRef)
	}
	if input.Continuation.Attempt != wantAttempt || input.Evidence.Lineage.Attempt != wantAttempt {
		t.Fatalf("semantic attempt = continuation %d/evidence %d, want %d", input.Continuation.Attempt, input.Evidence.Lineage.Attempt, wantAttempt)
	}
}

// RED contract for Task 4.2:
//
//	runContinuationTransaction is the one private continuation boundary. It
//	uses the existing request terminal, current-attempt slot, attempt/session
//	authority, and conversation-view owner. It must publish B2 before it asks
//	the existing B1 owner to settle. A false result is a pre-publication
//	failure; an error after publication is diagnostic only and must not undo B2.
func TestContinuationTransactionPublishesB2BeforeB1Settlement(t *testing.T) {
	schedule := schedulekit.B2PublishedSettlementSchedule()
	terminal, stream, b1, authority, store := newContinuationRedHarness(t, nil)
	var openerCalls atomic.Int32
	var b1SettledInOpen atomic.Bool
	stream.recovery.opener = func(ctx context.Context, req replacementOpenRequest) (replacementOpenResult, error) {
		openerCalls.Add(1)
		if authority.settleCalls.Load() != 0 || b1.authority.Settled() {
			b1SettledInOpen.Store(true)
		}
		schedule.B2Admission.Arrive()
		if req.isRetryPath {
			t.Fatalf("continuation opener was marked retry/replacement")
		}
		return continuationOpenResult(t, b1), nil
	}

	published, err := runContinuationTransaction(context.Background(), terminal, stream, continuationIntent())
	if err != nil {
		t.Fatalf("continuation transaction: %v", err)
	}
	if !published {
		t.Fatal("continuation transaction did not publish B2")
	}
	if b1SettledInOpen.Load() {
		t.Fatal("B1 settled before the B2 opener returned")
	}
	if openerCalls.Load() != 1 {
		t.Fatalf("B2 opener calls = %d, want exactly one", openerCalls.Load())
	}
	current := stream.attempt.snapshot()
	if current == nil || current == b1 {
		t.Fatalf("current attempt = %p, want a distinct published B2", current)
	}
	schedule.B2Publication.Arrive()
	if authority.settleCalls.Load() != 1 {
		t.Fatalf("B1 authority settlement calls = %d, want exactly one after publication", authority.settleCalls.Load())
	}
	if current != stream.attempt.snapshot() {
		t.Fatal("B2 was rolled back after B1 settlement")
	}

	// A successful transaction leaves the fixed platform overlay active for the
	// newly published B2; final terminal ownership deactivates it later.
	snap, err := store.Snapshot(context.Background(), b1.bleg.ALegID)
	if err != nil {
		t.Fatalf("conversation snapshot: %v", err)
	}
	if len(snap.Steering) != 1 || snap.Steering[0].OverlayID != "terminal-decision-continuation" {
		t.Fatalf("active continuation overlay = %+v, want fixed platform continuation overlay", snap.Steering)
	}
	if authority.settleCalls.Load() != 1 {
		t.Fatal("B1 was settled more than once")
	}
	if terminal.requestTerminal().Owner().State() != sdkterminal.StateOpen {
		// The request remains open only after B2 publication; no intermediate
		// A-side terminal is legal here.
		t.Fatalf("request terminal state = %s, want open while B2 continues", terminal.requestTerminal().Owner().State())
	}
}

func TestContinuationTransactionPrePublicationFailureLeavesB1UnsettledAndFinalizesOriginal(t *testing.T) {
	openErr := errors.New("backend open unavailable")
	cases := []struct {
		name       string
		configure  func(*turnTerminal, *retryRecvStream, *continuationSteeringProbe)
		wantOpens  int32
		wantReason string
	}{
		{
			name: "materialization validation",
			configure: func(_ *turnTerminal, _ *retryRecvStream, _ *continuationSteeringProbe) {
				// The bounded intent validator must reject this before any
				// steering, admission, or backend side effect.
			},
			wantReason: "invalid intent",
		},
		{
			name: "protocol capability",
			configure: func(terminal *turnTerminal, _ *retryRecvStream, _ *continuationSteeringProbe) {
				terminal.supportsContinuation = false
			},
			wantReason: "unsupported continuation",
		},
		{
			name: "steering persistence failure",
			configure: func(_ *turnTerminal, _ *retryRecvStream, store *continuationSteeringProbe) {
				store.putErr = errors.New("steering persistence unavailable")
			},
			wantReason: "steering persistence unavailable",
			wantOpens:  0,
		},
		{
			name: "authority admission failure",
			configure: func(_ *turnTerminal, stream *retryRecvStream, _ *continuationSteeringProbe) {
				stream.recovery.opener = func(context.Context, replacementOpenRequest) (replacementOpenResult, error) {
					return replacementOpenResult{}, errors.New("authority admission denied")
				}
			},
			wantReason: "authority admission denied",
			wantOpens:  1,
		},
		{
			name: "backend open failure",
			configure: func(_ *turnTerminal, stream *retryRecvStream, _ *continuationSteeringProbe) {
				stream.recovery.opener = func(context.Context, replacementOpenRequest) (replacementOpenResult, error) {
					return replacementOpenResult{}, openErr
				}
			},
			wantReason: "backend open unavailable",
			wantOpens:  1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			terminal, stream, b1, authority, store := newContinuationRedHarness(t, nil)
			if tc.configure != nil {
				tc.configure(terminal, stream, store)
			}
			var openerCalls atomic.Int32
			originalOpener := stream.recovery.opener
			stream.recovery.opener = func(ctx context.Context, req replacementOpenRequest) (replacementOpenResult, error) {
				openerCalls.Add(1)
				return originalOpener(ctx, req)
			}
			if tc.name == "materialization validation" {
				intent := continuationIntent()
				intent.Instruction = strings.Repeat("x", 1<<20)
				published, err := runContinuationTransaction(context.Background(), terminal, stream, intent)
				assertPrePublicationFailure(t, published, err, tc.wantReason, terminal, stream, b1, authority, store)
				if got := openerCalls.Load(); got != 0 {
					t.Fatalf("opener calls = %d, want zero for materialization rejection", got)
				}
				return
			}
			published, err := runContinuationTransaction(context.Background(), terminal, stream, continuationIntent())
			assertPrePublicationFailure(t, published, err, tc.wantReason, terminal, stream, b1, authority, store)
			if got := openerCalls.Load(); got != int32(tc.wantOpens) {
				t.Fatalf("opener calls = %d, want %d", got, tc.wantOpens)
			}
		})
	}
}

func TestSelectedWithdrawal_UnpublishedContinuationFinalizesOriginal(t *testing.T) {
	terminal, stream, b1, authority, store := newContinuationRedHarness(t, nil)
	coord := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	a := coord.StartObservedALeg(b1.bleg.ALegID, false, leglifecycle.LiveFacts{})
	defer a.End()
	terminal.aLegEndAuthority = &aLegEndAuthority{scope: a, mode: aLegEndBase}
	b1.aScope = a
	_, permit, err := a.BeginBLegLaunch(t.Context(), b1.bleg.BLegID)
	if err != nil {
		t.Fatal(err)
	}
	b1.bindLaunchPermit(permit)
	if _, err := permit.Commit(b1.lifecycleHandle()); err != nil || !permit.TryMarkBridged() {
		t.Fatalf("original bridge: %v", err)
	}
	var opens int
	stream.recovery.opener = func(ctx context.Context, _ replacementOpenRequest) (replacementOpenResult, error) {
		opens++
		out := continuationOpenResult(t, b1)
		b2 := out.ready.boundSess
		b2.aScope = a
		_, permit, err := a.BeginBLegLaunch(ctx, b2.bleg.BLegID)
		if err != nil {
			t.Fatal(err)
		}
		b2.bindLaunchPermit(permit)
		if _, err := permit.Commit(out.ready.lifecycleHandle()); err != nil {
			t.Fatal(err)
		}
		out.registered = true
		result, err := coord.TerminateBLeg(ctx, b2.bleg.ALegID, b2.bleg.BLegID)
		if err != nil || !result.Accepted {
			t.Fatalf("withdraw unpublished continuation: %+v %v", result, err)
		}
		return out, nil
	}
	published, err := runContinuationTransaction(t.Context(), terminal, stream, continuationIntent())
	assertPrePublicationFailure(t, published, err, "withdrawn B2", terminal, stream, b1, authority, store)
	if opens != 1 || a.Err() != nil {
		t.Fatalf("continuation opens=%d shared A-leg=%v", opens, a.Err())
	}
}

func TestContinuationTransactionPostPublicationSettlementFailureRetainsB2WithoutRollback(t *testing.T) {
	const rawSettlementDetail = "secret-settlement-detail"
	schedule := schedulekit.B2PublishedSettlementSchedule()
	terminal, stream, b1, authority, _ := newContinuationRedHarness(t, nil)
	authority.settleErr = errors.New(rawSettlementDetail)
	stream.recovery.opener = func(_ context.Context, req replacementOpenRequest) (replacementOpenResult, error) {
		schedule.B2Admission.Arrive()
		if authority.settleCalls.Load() != 0 || b1.authority.Settled() {
			t.Fatal("B1 was settled before B2 publication")
		}
		if req.isRetryPath {
			t.Fatal("continuation was opened through retry/replacement mode")
		}
		return continuationOpenResult(t, b1), nil
	}

	published, err := runContinuationTransaction(context.Background(), terminal, stream, continuationIntent())
	if !published {
		t.Fatalf("B2 was not published before B1 settlement failure: err=%v", err)
	}
	if err == nil {
		t.Fatal("post-publication B1 settlement loss was not surfaced as a diagnostic")
	}
	if strings.Contains(err.Error(), rawSettlementDetail) || len(err.Error()) > 256 {
		t.Fatalf("settlement diagnostic leaked/unbounded upstream detail: %v", err)
	}
	current := stream.attempt.snapshot()
	if current == nil || current == b1 {
		t.Fatal("B2 was rolled back after a post-publication settlement failure")
	}
	if authority.settleCalls.Load() != 1 {
		t.Fatalf("B1 settlement calls = %d, want exactly one", authority.settleCalls.Load())
	}
	if schedule.Expected.Terminal != schedulekit.TerminalContinued {
		t.Fatalf("post-publication schedule terminal = %q, want continued", schedule.Expected.Terminal)
	}
}

func assertPrePublicationFailure(t *testing.T, published bool, err error, wantReason string, terminal *turnTerminal, stream *retryRecvStream, b1 *attemptSession, authority *recordingAuthorityService, store *continuationSteeringProbe) {
	t.Helper()
	if published {
		t.Fatalf("published B2 on pre-publication failure (%s), err=%v", wantReason, err)
	}
	if terminal.requestTerminal().Owner().State() == sdkterminal.StateOpen {
		t.Fatalf("original request remained open after %s", wantReason)
	}
	outcome, claimed := terminal.requestTerminal().Owner().Outcome()
	if !claimed || outcome.Command != sdkterminal.CommandNormalFinish {
		t.Fatalf("original request outcome = %#v (claimed=%t), want normal finish after %s", outcome, claimed, wantReason)
	}
	if stream.attempt.snapshot() != b1 {
		t.Fatal("pre-publication failure replaced current B1")
	}
	if authority.settleCalls.Load() != 0 {
		t.Fatalf("B1 settlement calls = %d, want zero before publication", authority.settleCalls.Load())
	}
	if store.deactivateCalls.Load() != 1 {
		t.Fatalf("partial overlay deactivation calls = %d, want exactly one", store.deactivateCalls.Load())
	}
	if err == nil || len(err.Error()) > 256 {
		t.Fatalf("pre-publication error = %v, want bounded diagnostic", err)
	}
}

func continuationIntent() terminaldecision.ContinuationIntent {
	return terminaldecision.ContinuationIntent{
		TrajectoryRef: "trajectory-1",
		ControlRef:    "control-1",
		Instruction:   "continue the already accepted work",
		Provenance:    "internal-control",
		ReasonCode:    "continue",
	}
}

func newContinuationRedHarness(t *testing.T, opener func(context.Context, replacementOpenRequest) (replacementOpenResult, error)) (*turnTerminal, *retryRecvStream, *attemptSession, *recordingAuthorityService, *continuationSteeringProbe) {
	t.Helper()
	b1, authority := newAuthorityTerminalDecisionAttempt(t)
	b1.bleg.ALegID = "a-leg-continuation-red"
	b1.bleg.BLegID = "b1-continuation-red"
	store := &continuationSteeringProbe{ReferenceStore: conversationview.NewReferenceStore()}
	if err := store.CreateALeg(context.Background(), b1.bleg.ALegID); err != nil {
		t.Fatalf("create conversation A-leg: %v", err)
	}
	terminal := newTurnTerminal()
	terminal.supportsContinuation = true
	terminal.markCommitted(nil)
	terminal.steeringWriterFactory = func(ctx context.Context, aLegID string, resolver SteeringWriterResolver) (steering.Writer, error) {
		var trajResolver sdkadapter.TrajectoryResolver
		if resolver != nil {
			trajResolver = sdkadapter.TrajectoryResolver(resolver)
		}
		return sdkadapter.NewWriterWithObserver(store, aLegID, trajResolver, nil)
	}
	terminal.conversationReader = store
	if opener == nil {
		opener = func(context.Context, replacementOpenRequest) (replacementOpenResult, error) {
			return continuationOpenResult(t, b1), nil
		}
	}
	stream := &retryRecvStream{
		facts: testRecvTurnFacts(recvTurnFacts{
			traceID:     "trace-continuation-red",
			aLegID:      b1.bleg.ALegID,
			baseline:    continuationUserCall(),
			ingressCall: continuationUserCall(),
		}),
		responsePipeline: newResponsePipeline(),
		terminal:         terminal,
		attempt:          attemptSlot{current: b1},
		recovery:         &recoveryController{opener: opener},
	}
	return terminal, stream, b1, authority, store
}

func continuationOpenResult(t *testing.T, b1 *attemptSession) replacementOpenResult {
	t.Helper()
	b2, _ := newAuthorityTerminalDecisionAttempt(t)
	b2.bleg = b2bua.BLegRecord{ALegID: b1.bleg.ALegID, BLegID: "b2-continuation-red", Seq: b1.bleg.Seq + 1}
	b2.storeInner(aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseFinished}}))
	ready := newReadyAttempt(b2, pendingSelectionEffects{})
	ready.state = readyStatePrepared
	return replacementOpenResult{opened: true, ready: ready, bleg: b2.bleg, cand: b2.cand}
}

func continuationUserCall() aipapi.Call {
	return aipapi.Call{
		ID: "request-continuation-red",
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "accepted user task"}},
		}},
	}
}

type continuationSteeringProbe struct {
	*conversationview.ReferenceStore
	putErr          error
	deactivateErr   error
	putCalls        atomic.Int32
	deactivateCalls atomic.Int32
}

func (s *continuationSteeringProbe) PutSteering(ctx context.Context, aLegID string, req conversationview.PutSteeringRequest) (conversationview.SteeringState, error) {
	s.putCalls.Add(1)
	if s.putErr != nil {
		return conversationview.SteeringState{}, s.putErr
	}
	return s.ReferenceStore.PutSteering(ctx, aLegID, req)
}

func (s *continuationSteeringProbe) DeactivateSteering(ctx context.Context, aLegID, overlayID string) (conversationview.SteeringState, error) {
	s.deactivateCalls.Add(1)
	if s.deactivateErr != nil {
		return conversationview.SteeringState{}, s.deactivateErr
	}
	return s.ReferenceStore.DeactivateSteering(ctx, aLegID, overlayID)
}

const (
	expectToolName    = "attempt_completion"
	expectToolDesc    = "Call this only when the work the user requested for this task is complete."
	expectInstruction = "Call attempt_completion only when the requested work is complete."
	expectSchema      = `{"type":"object","properties":{"result":{"type":"string"}},"required":["result"],"additionalProperties":false}`
	expectArgs        = `{"result":"migration complete"}`
	expectResultText  = "the migration is complete"
)

// expectSpec is the documented completion protocol contract of design Handler
// Semantics: exactly one required string `result`, no `command`, additional
// properties rejected.
func expectSpec(maxArgs int) controltool.Spec {
	return controltool.Spec{
		Tool: aipapi.ToolDef{
			Name:        expectToolName,
			Description: expectToolDesc,
			Parameters:  json.RawMessage(expectSchema),
		},
		Instruction:  controltool.Instruction{Role: aipapi.RoleSystem, Text: expectInstruction},
		MaxArgsBytes: maxArgs,
	}
}

// expectClientCall is one ordinary client candidate call the completion
// protocol may legitimately be projected onto.
func expectClientCall() aipapi.Call {
	return aipapi.Call{
		ID:    "expect-attempt",
		Items: []aipapi.Item{textMessageItem(aipapi.RoleUser, "finish the migration")},
		Tools: []aipapi.ToolDef{{Name: interceptOrdinary, Parameters: json.RawMessage(`{"type":"object"}`)}},
	}
}

// expectActiveCompletionActivation freezes the real completion contract onto an
// eligible candidate, exactly as the request path does, so the active cases
// drive the real proxy-owned tool name.
func expectActiveCompletionActivation(t *testing.T, provider controltool.Provider) *controlToolActivation {
	t.Helper()
	spec := expectSpec(controltool.DefaultMaxArgsBytes)
	require.NoError(t, controltool.ValidateSpec(spec), "the evidence fixture must be a valid control spec")
	_, projection, err := controltool.Project(expectClientCall(), spec, aipapi.NewBackendCaps(aipapi.CapabilityTools))
	require.NoError(t, err)
	require.True(t, projection.Active(), "the active evidence fixture must be eligible for the completion protocol")
	require.Equal(t, expectToolName, projection.ToolName(),
		"the frozen projection is the only source of the proxy-owned tool name")
	return &controlToolActivation{
		providerID: interceptProviderID,
		provider:   provider,
		projection: projection,
		meta: controltool.Meta{
			TraceID:      "trace-expect-1",
			ALegID:       "aleg-expect-1",
			BLegID:       "bleg-expect-1",
			CandidateKey: "openai:gpt-4",
			AttemptSeq:   1,
		},
	}
}

// expectIneligibleActivation freezes a real, ineligible projection exactly like
// the request path does, so the eligibility matrix binds to real projection
// semantics instead of a hand-made inactive activation. wantReason must be the
// bounded reason the projection actually reports, so a silently eligible case
// fails here instead of passing vacuously.
func expectIneligibleActivation(t *testing.T, provider controltool.Provider, call aipapi.Call, caps aipapi.BackendCaps, wantReason string) *controlToolActivation {
	t.Helper()
	spec := expectSpec(controltool.DefaultMaxArgsBytes)
	require.NoError(t, controltool.ValidateSpec(spec), "the evidence fixture must be a valid control spec")
	_, projection, err := controltool.Project(call, spec, caps)
	require.NoError(t, err)
	require.False(t, projection.Active(), "this fixture must freeze an ineligible projection")
	require.Equal(t, wantReason, projection.Reason(), "the fixture must freeze the intended ineligibility reason")
	return &controlToolActivation{
		providerID: interceptProviderID,
		provider:   provider,
		projection: projection,
		meta: controltool.Meta{
			TraceID:      "trace-expect-1",
			ALegID:       "aleg-expect-1",
			BLegID:       "bleg-expect-1",
			CandidateKey: "openai:gpt-4",
			AttemptSeq:   1,
		},
	}
}

// expectRequest is the canonical request the terminal owner projects. Native
// completion items are passed in explicitly so the native and proxy facts stay
// separable.
func expectRequest(items ...aipapi.Item) requestTerminalFacts {
	return requestTerminalFacts{
		call:    aipapi.Call{ID: "request-expect", Items: items},
		traceID: "trace-expect-1",
		aLegID:  "aleg-expect-1",
	}
}

// expectRequestWithUnresolvedOrdinaryTool adds an ordinary client tool call that
// is still in progress on the request trajectory.
//
// That unresolved state is exactly what a later terminal policy must be able to
// see and gate on, so task 5.1 must project it unchanged and must not let a
// private proxy completion hide it or substitute for it.
func expectRequestWithUnresolvedOrdinaryTool() requestTerminalFacts {
	return expectRequest(
		expectUserItem(),
		aipapi.Item{
			Kind:     aipapi.ItemKindToolCall,
			ID:       "item-ordinary-open",
			Status:   aipapi.ItemStatusInProgress,
			ToolCall: &aipapi.ToolCallItem{CallID: "ordinary-open", Name: interceptOrdinary},
		},
	)
}

// expectUserItem is the ordinary objective carrier every case shares.
func expectUserItem() aipapi.Item {
	return aipapi.Item{
		Kind:    aipapi.ItemKindMessage,
		ID:      "user-expect",
		Status:  aipapi.ItemStatusCompleted,
		Role:    aipapi.RoleUser,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "finish the migration"}},
	}
}

// expectNativeCompletionItems is a client/harness-owned completion that already
// ran through the ordinary client tool-result path (requirements 3.3, 3.4, 9.3).
func expectNativeCompletionItems() []aipapi.Item {
	return []aipapi.Item{
		expectUserItem(),
		{
			Kind:     aipapi.ItemKindToolCall,
			ID:       "item-native-call",
			Status:   aipapi.ItemStatusCompleted,
			ToolCall: toolCallFixture("call-native", expectToolName, json.RawMessage(expectArgs)),
		},
		{
			Kind:       aipapi.ItemKindToolResult,
			ID:         "item-native-result",
			Status:     aipapi.ItemStatusCompleted,
			ToolResult: &aipapi.ToolResultItem{CallID: "call-native", Name: expectToolName, Output: "native harness output"},
		},
	}
}

func expectCompleteOutcome() controltool.Outcome {
	return controltool.Outcome{Kind: controltool.OutcomeComplete, ResultText: expectResultText, ReasonCode: "control_complete"}
}

// driveExpectStream runs one real event stream through the response seam and
// then through the same client-facing observation the receive loop performs,
// returning the events actually released to the client.
//
// Reproducing that observation is what makes the pipeline's released seen-event
// copy real: the terminal evidence projection later reads that copy, so a
// swallowed private control lifecycle is provably absent from it while ordinary
// traffic is provably present.
func driveExpectStream(t *testing.T, rig *interceptRig, stream ...aipapi.Event) []aipapi.Event {
	t.Helper()
	ctx := context.Background()
	var released []aipapi.Event
	for i, ev := range stream {
		got, err := rig.drive(ctx, ev)
		require.NoError(t, err, "stream event[%d] (%s) must not fail the response", i, ev.Kind)
		released = append(released, got...)
		drained, err := rig.drain(ctx)
		require.NoError(t, err, "draining after stream event[%d] must not fail the response", i)
		released = append(released, drained...)
		for _, out := range got {
			rig.p.rememberClientEvent(out)
		}
		for _, out := range drained {
			rig.p.rememberClientEvent(out)
		}
	}
	return released
}

// driveExpectCompletion runs one real proxy-owned completion lifecycle and
// asserts the pinned provider was invoked exactly once for it.
func driveExpectCompletion(t *testing.T, rig *interceptRig, provider *interceptProvider, stream ...aipapi.Event) []aipapi.Event {
	t.Helper()
	released := driveExpectStream(t, rig, stream...)
	require.Equal(t, 1, provider.handleCount(),
		"the pinned provider must be invoked exactly once for the one completion")
	return released
}

// releasedToolNames lists every tool name that actually reached the client, so a
// case can assert about a real release rather than about event labels that carry
// only a call identity.
func releasedToolNames(released []aipapi.Event) []string {
	var names []string
	for _, ev := range released {
		if ev.ToolName != "" {
			names = append(names, ev.ToolName)
		}
		if ev.Item != nil && ev.Item.ToolCall != nil && ev.Item.ToolCall.Name != "" {
			names = append(names, ev.Item.ToolCall.Name)
		}
		if ev.Item != nil && ev.Item.ToolResult != nil && ev.Item.ToolResult.Name != "" {
			names = append(names, ev.Item.ToolResult.Name)
		}
	}
	return names
}

// evidenceActionNames projects the bounded action names the provider may read.
func evidenceActionNames(evidence terminaldecision.Evidence) []string {
	names := make([]string, 0, evidence.ActionCount)
	for _, action := range evidence.Actions[:evidence.ActionCount] {
		if action.Name != "" {
			names = append(names, action.Name)
		}
	}
	return names
}

// TestProjectTerminalDecisionEvidence_ExpectationRequiresSuccessfulActivation pins
// that the expectation is derived only from a successfully active proxy-owned
// control protocol (requirements 3.2, 4.1-4.4, 7.6).
//
// The ineligibility rows are frozen through real projections, so a case cannot
// pass by asserting against an activation that was never approved: an absent
// attempt, an attempt with no activation, a hand-made inactive activation, and
// the backend-tools, tool-choice, allowed-tools, and tool-name-collision
// projections all project neither an expectation nor an observation.
func TestProjectTerminalDecisionEvidence_ExpectationRequiresSuccessfulActivation(t *testing.T) {
	t.Parallel()

	provider := &interceptProvider{outcome: expectCompleteOutcome()}

	t.Run("no_attempt", func(t *testing.T) {
		t.Parallel()
		pipeline := newResponsePipeline()
		pipeline.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "candidate output"})

		evidence := mustProjectTerminalDecisionEvidence(t, expectRequest(expectUserItem()), nil, pipeline)
		assert.False(t, evidence.ExplicitCompletionExpected,
			"a response with no attempt cannot have had an active proxy-owned control protocol")
		assert.False(t, evidence.ExplicitCompletion, "no attempt and no native signal must observe nothing")
	})

	t.Run("activation_absent", func(t *testing.T) {
		t.Parallel()
		attempt := &attemptSession{}
		require.Nil(t, attempt.controlCapture, "an attempt with no activation owns no capture")

		evidence := mustProjectTerminalDecisionEvidence(t, expectRequest(expectUserItem()), attempt, newResponsePipeline())
		assert.False(t, evidence.ExplicitCompletionExpected,
			"an attempt with no activation cannot expect an explicit completion")
		assert.False(t, evidence.ExplicitCompletion, "an attempt with no activation must observe nothing")
	})

	t.Run("activation_inactive", func(t *testing.T) {
		t.Parallel()
		rig := newInterceptRigWithActivation(t, &controlToolActivation{})
		require.Nil(t, rig.attempt.controlCapture, "an inactive activation owns no capture")

		evidence := mustProjectTerminalDecisionEvidence(t, expectRequest(expectUserItem()), rig.attempt, rig.p)
		assert.False(t, evidence.ExplicitCompletionExpected,
			"an inactive activation must not expect an explicit completion")
		assert.False(t, evidence.ExplicitCompletion, "an inactive activation must not observe a completion")
	})

	for _, tc := range []struct {
		name       string
		call       aipapi.Call
		caps       aipapi.BackendCaps
		wantReason string
	}{
		{
			name:       "backend_tools_unsupported",
			call:       expectClientCall(),
			caps:       aipapi.NewBackendCaps(),
			wantReason: controltool.ReasonBackendToolsUnsupported,
		},
		{
			name: "tool_choice_none",
			call: func() aipapi.Call {
				call := expectClientCall()
				call.ToolChoice = aipapi.ToolChoice{Mode: aipapi.ToolChoiceNone}
				return call
			}(),
			caps:       aipapi.NewBackendCaps(aipapi.CapabilityTools),
			wantReason: controltool.ReasonToolChoiceNone,
		},
		{
			name: "tool_choice_required_named_client_tool",
			call: func() aipapi.Call {
				call := expectClientCall()
				call.ToolChoice = aipapi.ToolChoice{Mode: aipapi.ToolChoiceRequired, Name: interceptOrdinary}
				return call
			}(),
			caps:       aipapi.NewBackendCaps(aipapi.CapabilityTools),
			wantReason: controltool.ReasonToolChoiceRequired,
		},
		{
			name: "allowed_tools_constrained",
			call: func() aipapi.Call {
				call := expectClientCall()
				call.ToolChoice = aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto, AllowedTools: []string{interceptOrdinary}}
				return call
			}(),
			caps:       aipapi.NewBackendCaps(aipapi.CapabilityTools),
			wantReason: controltool.ReasonAllowedToolsConstrained,
		},
		{
			name: "tool_name_collision",
			call: func() aipapi.Call {
				call := expectClientCall()
				call.Tools = append(call.Tools, aipapi.ToolDef{
					Name:       expectToolName,
					Parameters: json.RawMessage(expectSchema),
				})
				return call
			}(),
			caps:       aipapi.NewBackendCaps(aipapi.CapabilityTools),
			wantReason: controltool.ReasonToolNameCollision,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			activation := expectIneligibleActivation(t, provider, tc.call, tc.caps, tc.wantReason)
			rig := newInterceptRigWithActivation(t, activation)
			require.Nil(t, rig.attempt.controlCapture,
				"an ineligible projection must never obtain a private capture")

			evidence := mustProjectTerminalDecisionEvidence(t, expectRequest(expectUserItem()), rig.attempt, rig.p)
			assert.False(t, evidence.ExplicitCompletionExpected,
				"an ineligible protocol activation must not expect an explicit completion (reason %q)", tc.wantReason)
			assert.False(t, evidence.ExplicitCompletion,
				"an ineligible protocol activation must not observe a proxy completion (reason %q)", tc.wantReason)
		})
	}
}

// TestProjectTerminalDecisionEvidence_ActiveWithoutSignalExpectsButDoesNotObserve
// pins requirement 7.1's precondition in isolation: the protocol was active, so
// the expectation is reported, and no completion was observed, so the observation
// stays false. It proves the two flags are independent facts rather than one
// derived from the other.
func TestProjectTerminalDecisionEvidence_ActiveWithoutSignalExpectsButDoesNotObserve(t *testing.T) {
	t.Parallel()

	provider := &interceptProvider{outcome: expectCompleteOutcome()}
	rig := newInterceptRig(t, provider, expectActiveCompletionActivation(t, provider))

	// Ordinary traffic and an ordinary client tool only; the proxy-owned
	// completion tool is never called.
	driveExpectStream(t, rig,
		aipapi.Event{Kind: aipapi.EventResponseStarted},
		aipapi.Event{Kind: aipapi.EventMessageStarted},
		aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "inspecting the repository"},
		interceptStart("ordinary-1", interceptOrdinary),
		interceptArgsDelta("ordinary-1", interceptOrdinaryArg),
		interceptFinish("ordinary-1"),
		aipapi.Event{Kind: aipapi.EventResponseFinished},
	)
	require.Zero(t, provider.handleCount(), "an unclaimed response must never invoke the control provider")

	evidence := mustProjectTerminalDecisionEvidence(t, expectRequest(expectUserItem()), rig.attempt, rig.p)
	assert.True(t, evidence.ExplicitCompletionExpected,
		"an active proxy-owned control protocol must be reported as expected")
	assert.False(t, evidence.ExplicitCompletion,
		"an active protocol with no completion signal must not report an observation")
}

// TestProjectTerminalDecisionEvidence_ValidProxyCompletionIsObserved pins
// requirements 6.1, 6.2, and 9.3 for the proxy path: a real captured, validated
// OutcomeComplete becomes a trusted observed fact alongside the expectation.
//
// It also pins that the completion stays private. The result text and the control
// call identity never reach the client action facts or the candidate text, and
// the swallowed lifecycle never enters the released seen-event copy the
// projection reads (requirements 3.5, 5.4).
func TestProjectTerminalDecisionEvidence_ValidProxyCompletionIsObserved(t *testing.T) {
	t.Parallel()

	provider := &interceptProvider{outcome: expectCompleteOutcome()}
	rig := newInterceptRig(t, provider, expectActiveCompletionActivation(t, provider))

	released := driveExpectCompletion(t, rig, provider,
		aipapi.Event{Kind: aipapi.EventResponseStarted},
		aipapi.Event{Kind: aipapi.EventMessageStarted},
		aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "inspecting the repository"},
		interceptStart("ordinary-1", interceptOrdinary),
		interceptArgsDelta("ordinary-1", interceptOrdinaryArg),
		interceptFinish("ordinary-1"),
		interceptStart("control-1", expectToolName),
		interceptArgsDelta("control-1", expectArgs),
		interceptFinish("control-1"),
		aipapi.Event{Kind: aipapi.EventResponseFinished},
	)

	require.NotNil(t, rig.attempt.controlOutcome, "the fixture must first produce a real validated completion")
	require.Equal(t, controltool.OutcomeComplete, rig.attempt.controlOutcome.Kind)

	evidence := mustProjectTerminalDecisionEvidence(t, expectRequest(expectUserItem()), rig.attempt, rig.p)
	assert.True(t, evidence.ExplicitCompletionExpected,
		"an active proxy-owned control protocol must be reported as expected")
	assert.True(t, evidence.ExplicitCompletion,
		"a valid proxy control completion must be reported as an observed trusted signal")

	// The completion is evidence only: it publishes no synthetic client
	// ToolCall/ToolResult pair and no result text (requirement 6.2; task 5.2
	// owns any later publication).
	for _, name := range evidenceActionNames(evidence) {
		assert.NotEqual(t, expectToolName, name,
			"the private proxy control call must not appear in ordinary client action facts")
		assert.NotEqual(t, "control-1", name,
			"the private proxy control call ID must not appear in ordinary client action facts")
	}
	for i, action := range evidence.Actions[:evidence.ActionCount] {
		assert.NotEqual(t, "control-1", action.CallID,
			"the private proxy control call ID must not appear in ordinary client action facts; action[%d]=%+v", i, action)
	}
	assert.NotContains(t, evidence.CandidateText, expectResultText,
		"the private completion result must not reach candidate text")
	assert.NotContains(t, evidence.RecentText, expectResultText,
		"the private completion result must not reach canonical trajectory text")
	assert.NotContains(t, evidence.Objective, expectResultText,
		"the private completion result must not reach the objective")
	assert.NotContains(t, evidence.CandidateText, expectArgs,
		"the private control arguments must not reach candidate text")

	assert.Zero(t, countContaining(releasedToolNames(released), expectToolName),
		"the private control tool name must never reach the client; names=%v", releasedToolNames(released))
	for _, ev := range rig.p.seenEventsCopy() {
		assert.NotEqual(t, expectToolName, ev.ToolName,
			"a swallowed control lifecycle must not enter the released seen-event copy")
		if ev.Item != nil && ev.Item.ToolCall != nil {
			assert.NotEqual(t, expectToolName, ev.Item.ToolCall.Name,
				"a swallowed control call must not enter the released seen-event copy")
		}
	}
}

// TestProjectTerminalDecisionEvidence_OrdinaryToolsStayOrdinaryEvidence pins that
// an ordinary client tool remains ordinary action evidence next to a private
// proxy completion, including an unresolved ordinary call that stays visible to
// the provider.
//
// Task 5.1 deliberately implements no policy here: whether an unresolved ordinary
// action blocks terminal authority belongs to the preferred terminal policy, and
// this case proves only that the projection neither hides the unresolved action
// nor invents completion from it.
func TestProjectTerminalDecisionEvidence_OrdinaryToolsStayOrdinaryEvidence(t *testing.T) {
	t.Parallel()

	provider := &interceptProvider{outcome: expectCompleteOutcome()}
	rig := newInterceptRig(t, provider, expectActiveCompletionActivation(t, provider))

	released := driveExpectCompletion(t, rig, provider,
		aipapi.Event{Kind: aipapi.EventResponseStarted},
		aipapi.Event{Kind: aipapi.EventMessageStarted},
		aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "inspecting the repository"},
		// A completed ordinary client tool in the same response as the private
		// control completion.
		interceptStart("ordinary-1", interceptOrdinary),
		interceptArgsDelta("ordinary-1", interceptOrdinaryArg),
		interceptFinish("ordinary-1"),
		interceptStart("control-1", expectToolName),
		interceptArgsDelta("control-1", expectArgs),
		interceptFinish("control-1"),
	)

	require.NotEmpty(t, released, "ordinary traffic must still be released to the client")
	assert.Positive(t, countContaining(interceptReleasedLabels(released), "ordinary-1"),
		"the ordinary client tool lifecycle must still reach the client; released=%v", interceptReleasedLabels(released))
	assert.Zero(t, countContaining(interceptReleasedLabels(released), "control-1"),
		"the private control call must still never reach the client; released=%v", interceptReleasedLabels(released))
	assert.Zero(t, countContaining(releasedToolNames(released), expectToolName),
		"the private control tool name must still never reach the client; names=%v", releasedToolNames(released))
	assert.Contains(t, releasedToolNames(released), interceptOrdinary,
		"the ordinary client tool name must still reach the client; names=%v", releasedToolNames(released))

	evidence := mustProjectTerminalDecisionEvidence(t, expectRequestWithUnresolvedOrdinaryTool(), rig.attempt, rig.p)
	assert.True(t, evidence.ExplicitCompletion, "the private valid completion is still the observed fact")

	names := evidenceActionNames(evidence)
	assert.Contains(t, names, interceptOrdinary,
		"an ordinary client tool must remain ordinary action evidence")
	assert.NotContains(t, names, expectToolName,
		"the private control call must not appear among ordinary client action facts")

	unresolved := 0
	for _, action := range evidence.Actions[:evidence.ActionCount] {
		if action.CallID == "ordinary-open" && action.Status == aipapi.ItemStatusInProgress {
			unresolved++
		}
	}
	assert.Equal(t, 1, unresolved,
		"an unresolved ordinary client tool must remain visible evidence for later policy; actions=%+v",
		evidence.Actions[:evidence.ActionCount])
}

// TestProjectTerminalDecisionEvidence_NonCompletionOutcomesDoNotObserve walks the
// negative completion matrix of design Handler Semantics and Capture State.
//
// Only a validated OutcomeComplete observes. An invalid outcome, a provider
// error, an isolated handler panic, an unknown outcome kind, an unfinished call,
// a duplicate start, and a malformed sequence that revokes an earlier valid
// completion all leave the observation false while the expectation stays true, so
// a provider can never mistake a failure for a completion.
func TestProjectTerminalDecisionEvidence_NonCompletionOutcomesDoNotObserve(t *testing.T) {
	t.Parallel()

	controlLifecycle := func(name string, args string, tail ...aipapi.Event) []aipapi.Event {
		stream := []aipapi.Event{
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventMessageStarted},
			interceptStart("control-1", name),
		}
		if args != "" {
			stream = append(stream, interceptArgsDelta("control-1", args))
		}
		return append(stream, tail...)
	}

	for _, tc := range []struct {
		name    string
		arm     func(p *interceptProvider)
		stream  []aipapi.Event
		wantErr bool
	}{
		{
			name: "invalid_outcome",
			arm: func(p *interceptProvider) {
				p.outcome = controltool.Outcome{Kind: controltool.OutcomeInvalid, ReasonCode: "model_mistake"}
			},
			stream: controlLifecycle(expectToolName, expectArgs, interceptFinish("control-1")),
		},
		{
			name:    "provider_error",
			arm:     func(p *interceptProvider) { p.err = errWithSecret(interceptReasonSecret) },
			stream:  controlLifecycle(expectToolName, expectArgs, interceptFinish("control-1")),
			wantErr: true,
		},
		{
			name:    "handler_panic",
			arm:     func(p *interceptProvider) { p.panicV = "panic payload " + interceptResultSecret },
			stream:  controlLifecycle(expectToolName, expectArgs, interceptFinish("control-1")),
			wantErr: true,
		},
		{
			name: "unknown_outcome_kind",
			arm: func(p *interceptProvider) {
				p.outcome = controltool.Outcome{Kind: controltool.OutcomeKind(11), ReasonCode: "weird"}
			},
			stream:  controlLifecycle(expectToolName, expectArgs, interceptFinish("control-1")),
			wantErr: true,
		},
		{
			name:   "incomplete_call",
			arm:    func(p *interceptProvider) { p.outcome = expectCompleteOutcome() },
			stream: controlLifecycle(expectToolName, `{"result":`, aipapi.Event{Kind: aipapi.EventResponseFinished}),
		},
		{
			name: "duplicate_start",
			arm:  func(p *interceptProvider) { p.outcome = expectCompleteOutcome() },
			stream: []aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventMessageStarted},
				interceptStart("control-1", expectToolName),
				interceptStart("control-2", expectToolName),
				interceptArgsDelta("control-1", expectArgs),
				interceptFinish("control-1"),
			},
		},
		{
			name: "malformed_sequence_revokes_valid_completion",
			arm:  func(p *interceptProvider) { p.outcome = expectCompleteOutcome() },
			stream: controlLifecycle(expectToolName, expectArgs,
				interceptFinish("control-1"),
				interceptFinish("control-1"),
			),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			provider := &interceptProvider{}
			tc.arm(provider)
			rig := newInterceptRig(t, provider, expectActiveCompletionActivation(t, provider))

			var gotErr error
			for _, ev := range tc.stream {
				if _, err := rig.drive(context.Background(), ev); err != nil {
					gotErr = err
					break
				}
			}
			if tc.wantErr {
				require.Error(t, gotErr, "this case must fail the response with the bounded control-handle sentinel")
				assert.ErrorIs(t, gotErr, extensions.ErrControlHandleFailed,
					"the response must fail with the static, content-free sentinel; err=%v", gotErr)
			} else {
				require.NoError(t, gotErr, "a swallowed malformed control lifecycle must not fail the response")
			}

			evidence := mustProjectTerminalDecisionEvidence(t, expectRequest(expectUserItem()), rig.attempt, rig.p)
			assert.True(t, evidence.ExplicitCompletionExpected,
				"an active proxy-owned control protocol is still expected whatever the completion outcome was")
			assert.False(t, evidence.ExplicitCompletion,
				"%s must not invent an observed completion", tc.name)
		})
	}
}

// TestProjectTerminalDecisionEvidence_LifecycleOwnershipDropsObservation pins that
// the observation belongs to the attempt that owns the protocol state.
//
// A valid completion is observed while the attempt owns it, and disappears once
// that attempt's private state is disposed by cancellation, Close, attempt loss,
// or replacement, so a losing attempt cannot contribute completion evidence into
// the winning logical response. The expectation survives disposal, because the
// immutable activation is request/attempt provenance that disposal deliberately
// retains.
func TestProjectTerminalDecisionEvidence_LifecycleOwnershipDropsObservation(t *testing.T) {
	t.Parallel()

	loserProvider := &interceptProvider{outcome: expectCompleteOutcome()}
	winnerProvider := &interceptProvider{outcome: expectCompleteOutcome()}
	loser := newInterceptRig(t, loserProvider, expectActiveCompletionActivation(t, loserProvider))
	winner := newInterceptRig(t, winnerProvider, expectActiveCompletionActivation(t, winnerProvider))

	driveExpectCompletion(t, loser, loserProvider,
		aipapi.Event{Kind: aipapi.EventResponseStarted},
		aipapi.Event{Kind: aipapi.EventMessageStarted},
		interceptStart("control-1", expectToolName),
		interceptArgsDelta("control-1", expectArgs),
		interceptFinish("control-1"),
	)
	driveExpectCompletion(t, winner, winnerProvider,
		aipapi.Event{Kind: aipapi.EventResponseStarted},
		aipapi.Event{Kind: aipapi.EventMessageStarted},
		interceptStart("control-2", expectToolName),
		interceptArgsDelta("control-2", expectArgs),
		interceptFinish("control-2"),
	)

	request := expectRequest(expectUserItem())
	beforeDiscard := mustProjectTerminalDecisionEvidence(t, request, loser.attempt, loser.p)
	require.True(t, beforeDiscard.ExplicitCompletion,
		"the owning attempt must observe its own valid completion before cleanup")

	loser.attempt.discardControlState()
	winner.attempt.discardControlState()

	for _, rig := range []*interceptRig{loser, winner} {
		evidence := mustProjectTerminalDecisionEvidence(t, request, rig.attempt, rig.p)
		assert.False(t, evidence.ExplicitCompletion,
			"a disposed attempt must not contribute an observed completion into any logical response")
		assert.True(t, evidence.ExplicitCompletionExpected,
			"disposal must not erase the immutable activation that proves an active protocol")
	}
}

// TestProjectTerminalDecisionEvidence_NativeCompletionObservesWithoutProxy pins
// requirements 3.4 and 9.3 and the native half of design Completion Evidence: the
// existing correlated harness-owned completion fact keeps working unchanged, with
// no proxy expectation at all, and the OR with a proxy expectation is preserved
// when both facts exist.
func TestProjectTerminalDecisionEvidence_NativeCompletionObservesWithoutProxy(t *testing.T) {
	t.Parallel()

	t.Run("native_only", func(t *testing.T) {
		t.Parallel()
		rig := inertInterceptRig(t)
		require.Nil(t, rig.attempt.controlCapture, "the no-provider case owns no capture")

		evidence := mustProjectTerminalDecisionEvidence(t, expectRequest(expectNativeCompletionItems()...), rig.attempt, rig.p)
		assert.True(t, evidence.ExplicitCompletion,
			"a correlated native completion call and result must remain an observed trusted signal")
		assert.False(t, evidence.ExplicitCompletionExpected,
			"a native completion must not invent a proxy expectation")
	})

	t.Run("native_with_active_protocol_preserves_or", func(t *testing.T) {
		t.Parallel()
		provider := &interceptProvider{outcome: expectCompleteOutcome()}
		rig := newInterceptRig(t, provider, expectActiveCompletionActivation(t, provider))

		evidence := mustProjectTerminalDecisionEvidence(t, expectRequest(expectNativeCompletionItems()...), rig.attempt, rig.p)
		assert.True(t, evidence.ExplicitCompletion,
			"the native observation must survive an active proxy-owned protocol")
		assert.True(t, evidence.ExplicitCompletionExpected,
			"an active proxy-owned protocol must report the expectation alongside a native observation")
	})
}

// TestProjectTerminalDecisionEvidence_ClientOwnedCompletionStaysClientOwned pins
// requirements 3.3 and 4.4 together.
//
// The client independently declares the completion tool name, so the proxy-owned
// protocol activation fails conservatively: no expectation is projected and no
// private capture is opened. The client's own completed execution still observes
// through the ordinary normalized evidence path, with its ownership unchanged and
// no interception.
func TestProjectTerminalDecisionEvidence_ClientOwnedCompletionStaysClientOwned(t *testing.T) {
	t.Parallel()

	provider := &interceptProvider{outcome: expectCompleteOutcome()}
	colliding := expectClientCall()
	colliding.Tools = append(colliding.Tools, aipapi.ToolDef{Name: expectToolName, Parameters: json.RawMessage(expectSchema)})
	activation := expectIneligibleActivation(t, provider, colliding,
		aipapi.NewBackendCaps(aipapi.CapabilityTools), controltool.ReasonToolNameCollision)
	rig := newInterceptRigWithActivation(t, activation)
	require.Nil(t, rig.attempt.controlCapture, "a name collision must never open a private capture")

	evidence := mustProjectTerminalDecisionEvidence(t, expectRequest(expectNativeCompletionItems()...), rig.attempt, rig.p)
	assert.False(t, evidence.ExplicitCompletionExpected,
		"a tool-name collision must disable the proxy-owned protocol, so no completion is expected")
	assert.True(t, evidence.ExplicitCompletion,
		"the client-owned completed execution must still be usable as existing normalized explicit-completion evidence")
	assert.Zero(t, provider.handleCount(),
		"a client-owned completion tool must never be intercepted or re-labeled as proxy-owned")

	// Client ownership is unchanged: the ordinary action facts still carry the
	// client's own call and result, not a synthetic proxy pair.
	assert.Contains(t, evidenceActionNames(evidence), expectToolName,
		"the client-owned completion tool must remain ordinary client action evidence")
}

// TestTerminalDecisionInput_ProjectsCompletionExpectationFlags pins that the
// public provider input carries both booleans and still satisfies the generic SDK
// contract, so a provider observes the expectation and the observation with no
// platform rule relating them.
func TestTerminalDecisionInput_ProjectsCompletionExpectationFlags(t *testing.T) {
	t.Parallel()

	executor := &Executor{ExtensionRuntime: ExtensionRuntime{
		RuntimeSnapshot: extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{}),
	}}
	owner := newTurnTerminal()
	bindTurnTerminalRuntime(owner, executor)

	provider := &interceptProvider{outcome: expectCompleteOutcome()}
	rig := newInterceptRig(t, provider, expectActiveCompletionActivation(t, provider))
	driveExpectCompletion(t, rig, provider,
		aipapi.Event{Kind: aipapi.EventResponseStarted},
		aipapi.Event{Kind: aipapi.EventMessageStarted},
		aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "inspecting the repository"},
		interceptStart("control-1", expectToolName),
		interceptArgsDelta("control-1", expectArgs),
		interceptFinish("control-1"),
		aipapi.Event{Kind: aipapi.EventResponseFinished},
	)

	request := expectRequest(expectUserItem())
	input := mustTerminalDecisionInput(t, owner, sdkterminal.CommandNormalFinish, request, rig.attempt, rig.p,
		coreterm.NewAccumulatorSnapshot(nil, false))
	assert.True(t, input.Evidence.ExplicitCompletionExpected,
		"the public provider input must carry the active-protocol expectation")
	assert.True(t, input.Evidence.ExplicitCompletion,
		"the public provider input must carry the observed completion")
	require.NoError(t, input.Validate(),
		"the projected input must satisfy the generic SDK contract with both flags set")

	inertAttempt := &attemptSession{}
	require.Nil(t, inertAttempt.controlCapture, "an attempt with no activation owns no capture")
	inertInput := mustTerminalDecisionInput(t, owner, sdkterminal.CommandNormalFinish, request, inertAttempt, rig.p,
		coreterm.NewAccumulatorSnapshot(nil, false))
	assert.False(t, inertInput.Evidence.ExplicitCompletionExpected,
		"a response with no active protocol must project the zero expectation")
	require.NoError(t, inertInput.Validate(),
		"the no-provider projection must satisfy the generic SDK contract")
}

// TestTerminalDecisionEvidence_ContinuationSeesAttemptLocalCandidateText is
// the finding-3 regression: the candidate text projected for progress
// detection must cover only the current attempt's own answer. The cumulative
// released text would make identical answers on successive attempts produce
// different fingerprints, so the no-progress breaker could never fire.
//
// The test drives a real continuation transaction and the real evidence
// projection; it does not hand-craft terminaldecision.Input values.
func TestTerminalDecisionEvidence_ContinuationSeesAttemptLocalCandidateText(t *testing.T) {
	terminal, stream, b1, _, _ := newContinuationRedHarness(t, nil)
	stream.recovery.opener = func(_ context.Context, req replacementOpenRequest) (replacementOpenResult, error) {
		return continuationOpenResult(t, b1), nil
	}
	p := stream.responsePipeline

	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "Still working."})
	first := mustProjectTerminalDecisionEvidence(t, stream.facts.terminalFacts(), b1, p)
	if first.CandidateText != "Still working." {
		t.Fatalf("B1 candidate text = %q, want the attempt's own answer", first.CandidateText)
	}

	published, err := runContinuationTransaction(context.Background(), terminal, stream, continuationIntent())
	if err != nil || !published {
		t.Fatalf("continuation = published %v, err %v", published, err)
	}
	b2 := stream.attempt.snapshot()
	if b2 == nil || b2 == b1 {
		t.Fatal("continuation did not publish a distinct B2")
	}

	// The new attempt emits the identical answer.
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "Still working."})
	second := mustProjectTerminalDecisionEvidence(t, stream.facts.terminalFacts(), b2, p)
	if second.CandidateText != first.CandidateText {
		t.Fatalf("B2 candidate text = %q, want the attempt-local answer %q, not the cumulative stream", second.CandidateText, first.CandidateText)
	}

	// Delivery keeps the cumulative view: the projection change must not
	// starve accounting, history, or the client.
	if got := p.releasedOutputText(); got != "Still working.Still working." {
		t.Fatalf("released output text = %q, want the cumulative stream preserved", got)
	}
}

// TestTerminalDecisionEvidence_ContinuationSeesNewAttemptText pins the other
// direction: genuinely new text on the continued attempt is fully visible to
// progress detection.
func TestTerminalDecisionEvidence_ContinuationSeesNewAttemptText(t *testing.T) {
	terminal, stream, b1, _, _ := newContinuationRedHarness(t, nil)
	stream.recovery.opener = func(_ context.Context, req replacementOpenRequest) (replacementOpenResult, error) {
		return continuationOpenResult(t, b1), nil
	}
	p := stream.responsePipeline

	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "Still working."})
	first := mustProjectTerminalDecisionEvidence(t, stream.facts.terminalFacts(), b1, p)

	published, err := runContinuationTransaction(context.Background(), terminal, stream, continuationIntent())
	if err != nil || !published {
		t.Fatalf("continuation = published %v, err %v", published, err)
	}
	b2 := stream.attempt.snapshot()

	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "Backfill verified."})
	second := mustProjectTerminalDecisionEvidence(t, stream.facts.terminalFacts(), b2, p)
	if second.CandidateText != "Backfill verified." {
		t.Fatalf("B2 candidate text = %q, want only the new attempt's answer", second.CandidateText)
	}
	if second.CandidateText == first.CandidateText {
		t.Fatalf("new answer %q must differ from the prior baseline %q", second.CandidateText, first.CandidateText)
	}
}

func TestProjectTerminalDecisionEvidenceUsesCanonicalFacts(t *testing.T) {
	request := requestTerminalFacts{
		call: aipapi.Call{
			ID:                 "request-1",
			PreviousResponseID: "parent-1",
			Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "user-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "finish the migration"}}},
				{Kind: aipapi.ItemKindMessage, ID: "assistant-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "I inspected the repository"}}},
				{Kind: aipapi.ItemKindToolCall, ID: "tool-1", Status: aipapi.ItemStatusInProgress, ToolCall: &aipapi.ToolCallItem{CallID: "call-1", Name: "read_file"}},
				{Kind: aipapi.ItemKindToolCall, ID: "tool-2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call-2", Name: "attempt_completion"}},
				{Kind: aipapi.ItemKindToolResult, ID: "result-2", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call-2", Name: "attempt_completion", Output: "migration complete"}},
			},
		},
		traceID: "trace-1",
		aLegID:  "a-leg-1",
	}
	attempt := &attemptSession{bleg: b2bua.BLegRecord{BLegID: "b-leg-2", ALegID: "a-leg-1", Seq: 2}}
	pipeline := newResponsePipeline()
	pipeline.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "candidate assistant output"})

	evidence := mustProjectTerminalDecisionEvidence(t, request, attempt, pipeline)
	if evidence.Objective != "finish the migration" {
		t.Fatalf("objective = %q", evidence.Objective)
	}
	if !strings.Contains(evidence.RecentText, "I inspected the repository") {
		t.Fatalf("recent text = %q, missing canonical trajectory", evidence.RecentText)
	}
	if strings.Contains(evidence.RecentText, "migration complete") {
		t.Fatalf("recent text leaked raw tool result: %q", evidence.RecentText)
	}
	if evidence.CandidateText != "candidate assistant output" {
		t.Fatalf("candidate text = %q", evidence.CandidateText)
	}
	if !evidence.ExplicitCompletion {
		t.Fatal("explicit completion fact = false, want true")
	}
	if evidence.ActionCount != 5 {
		t.Fatalf("action count = %d, want 5", evidence.ActionCount)
	}
	if evidence.Actions[2].Status != aipapi.ItemStatusInProgress {
		t.Fatalf("partial tool status = %q, want in_progress", evidence.Actions[2].Status)
	}
	if evidence.Actions[3].Status != aipapi.ItemStatusCompleted || evidence.Actions[4].Status != aipapi.ItemStatusCompleted {
		t.Fatalf("completed tool statuses = %q, %q", evidence.Actions[3].Status, evidence.Actions[4].Status)
	}
	if evidence.Lineage.TrajectoryRef != "request-1" || evidence.Lineage.ParentRef != "parent-1" || evidence.Lineage.ProgressRef != "b-leg-2" || evidence.Lineage.Attempt != 2 {
		t.Fatalf("lineage = %+v", evidence.Lineage)
	}

	in := terminaldecision.Input{
		Candidate: terminaldecision.CanonicalTerminalCandidate{Cause: terminaldecision.CandidateCauseNormal},
		Request:   terminaldecision.RequestIdentity{RequestID: request.call.ID},
		Policy:    terminaldecision.PolicySnapshot{Revision: "test-policy"},
		Evidence:  evidence,
		Deadline:  time.Now(),
	}
	if err := in.Validate(); err != nil {
		t.Fatalf("projected evidence does not satisfy SDK contract: %v", err)
	}
}

func TestProjectTerminalDecisionEvidenceIsBoundedAndCopied(t *testing.T) {
	items := make([]aipapi.Item, 0, terminaldecision.MaxEvidenceActions+4)
	for i := range terminaldecision.MaxEvidenceActions + 4 {
		items = append(items, aipapi.Item{
			Kind:   aipapi.ItemKindToolCall,
			ID:     "item-" + string(rune('a'+i)),
			Status: aipapi.ItemStatusInProgress,
			ToolCall: &aipapi.ToolCallItem{
				CallID: "call-" + string(rune('a'+i)),
				Name:   "tool-name",
			},
		})
	}
	items[0] = aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "objective", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: strings.Repeat("objective ", terminaldecision.MaxEvidenceTextBytes)}}}
	request := requestTerminalFacts{call: aipapi.Call{ID: "request-bound", Items: items}}
	pipeline := newResponsePipeline()
	pipeline.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: strings.Repeat("candidate ", terminaldecision.MaxEvidenceTextBytes)})

	evidence := mustProjectTerminalDecisionEvidence(t, request, nil, pipeline)
	if len(evidence.Objective) > terminaldecision.MaxEvidenceTextBytes || len(evidence.RecentText) > terminaldecision.MaxEvidenceTextBytes || len(evidence.CandidateText) > terminaldecision.MaxEvidenceTextBytes {
		t.Fatalf("text bounds exceeded: objective=%d recent=%d candidate=%d", len(evidence.Objective), len(evidence.RecentText), len(evidence.CandidateText))
	}
	if evidence.ActionCount != terminaldecision.MaxEvidenceActions {
		t.Fatalf("action count = %d, want %d", evidence.ActionCount, terminaldecision.MaxEvidenceActions)
	}
	if err := (terminaldecision.Input{
		Candidate: terminaldecision.CanonicalTerminalCandidate{Cause: terminaldecision.CandidateCauseNormal},
		Request:   terminaldecision.RequestIdentity{RequestID: request.call.ID},
		Policy:    terminaldecision.PolicySnapshot{Revision: "test-policy"},
		Evidence:  evidence,
		Deadline:  time.Now(),
	}).Validate(); err != nil {
		t.Fatalf("bounded projection rejected by SDK contract: %v", err)
	}

	items[1].ToolCall.Name = "mutated"
	if evidence.Actions[1].Name == "mutated" {
		t.Fatal("projected action aliases canonical item data")
	}
}

func TestTerminalDecisionObservationIsBoundedAndPrivate(t *testing.T) {
	probe := &terminalDecisionObservationProbe{}
	provider := terminalDecisionObservationProvider{
		id: "provider.alpha",
		decide: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
			return terminaldecision.Decision{Kind: terminaldecision.DecisionAllowStop, ReasonCode: "complete"}, nil
		},
	}
	turn := &turnTerminal{
		log:                           slog.New(probe),
		terminalDecisionProviderID:    provider.ID(),
		terminalDecisionProviderHasID: true,
	}
	input := observedTerminalDecisionInput(true)
	input.Candidate.Reference = "candidate-secret"
	input.Request = terminaldecision.RequestIdentity{
		RequestID: "request-secret",
		TraceID:   "trace-secret",
		ALegID:    "a-leg-secret",
		BLegID:    "b-leg-secret",
	}
	input.Evidence.Objective = "prompt-secret"

	turn.sharedTerminalDecision(context.Background(), provider, input)

	records := probe.snapshot()
	if len(records) != 1 {
		t.Fatalf("observations = %d, want exactly one", len(records))
	}
	record := records[0]
	if record.message != "terminal_decision_evaluation" {
		t.Fatalf("message = %q, want terminal_decision_evaluation", record.message)
	}
	wantKeys := map[string]bool{
		"candidate_cause":  true,
		"provider_id":      true,
		"decision_kind":    true,
		"reason_code":      true,
		"output_committed": true,
	}
	if len(record.attrs) != len(wantKeys) {
		t.Fatalf("attribute keys = %#v, want exactly bounded decision fields", record.attrs)
	}
	for key := range record.attrs {
		if !wantKeys[key] {
			t.Fatalf("unexpected observation attribute %q", key)
		}
	}
	if record.attrs["candidate_cause"] != string(terminaldecision.CandidateCauseNormal) {
		t.Fatalf("candidate cause = %#v", record.attrs["candidate_cause"])
	}
	if record.attrs["provider_id"] != "provider.alpha" {
		t.Fatalf("provider id = %#v", record.attrs["provider_id"])
	}
	if record.attrs["decision_kind"] != string(terminaldecision.DecisionAllowStop) {
		t.Fatalf("decision kind = %#v", record.attrs["decision_kind"])
	}
	if record.attrs["reason_code"] != "complete" {
		t.Fatalf("reason code = %#v", record.attrs["reason_code"])
	}
	if committed, ok := record.attrs["output_committed"].(bool); !ok || !committed {
		t.Fatalf("output committed = %#v, want true", record.attrs["output_committed"])
	}
	for _, secret := range []string{"candidate-secret", "request-secret", "trace-secret", "a-leg-secret", "b-leg-secret", "prompt-secret"} {
		if record.contains(secret) {
			t.Fatalf("observation leaked %q: %#v", secret, record)
		}
	}
	reasonCode, ok := record.attrs["reason_code"].(string)
	if !ok {
		t.Fatalf("reason code is not string: %#v", record.attrs["reason_code"])
	}
	if len(reasonCode) > terminaldecision.MaxReasonCodeBytes {
		t.Fatalf("reason code exceeded bound: %d", len(reasonCode))
	}
}

func TestTerminalDecisionObservationCoversNormalizedOutcomes(t *testing.T) {
	const attackerReason = "attacker-provider-detail-that-must-not-become-a-platform-failure"
	cases := []struct {
		name       string
		provider   terminaldecision.Provider
		wantKind   terminaldecision.DecisionKind
		wantReason string
		wantID     string
	}{
		{
			name:       "nil provider",
			wantKind:   terminaldecision.DecisionAllowStop,
			wantReason: "no_provider",
			wantID:     "none",
		},
		{
			name: "invalid provider",
			provider: terminalDecisionObservationProvider{
				id: strings.Repeat("p", terminaldecision.MaxProviderIDBytes+1),
				decide: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
					t.Fatal("invalid provider was called")
					return terminaldecision.Decision{}, nil
				},
			},
			wantKind:   terminaldecision.DecisionAllowStop,
			wantReason: "invalid_provider",
			wantID:     "invalid",
		},
		{
			name: "provider error",
			provider: terminalDecisionObservationProvider{
				id: "provider.error",
				decide: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
					return terminaldecision.Decision{}, errors.New(attackerReason)
				},
			},
			wantKind:   terminaldecision.DecisionAllowStop,
			wantReason: "provider_error",
			wantID:     "provider.error",
		},
		{
			name: "provider panic",
			provider: terminalDecisionObservationProvider{
				id: "provider.panic",
				decide: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
					panic(attackerReason)
				},
			},
			wantKind:   terminaldecision.DecisionAllowStop,
			wantReason: "provider_panic",
			wantID:     "provider.panic",
		},
		{
			name: "provider timeout",
			provider: terminalDecisionObservationProvider{
				id: "provider.timeout",
				decide: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
					return terminaldecision.Decision{}, context.DeadlineExceeded
				},
			},
			wantKind:   terminaldecision.DecisionAllowStop,
			wantReason: "deadline_exceeded",
			wantID:     "provider.timeout",
		},
		{
			name: "continue",
			provider: terminalDecisionObservationProvider{
				id: "provider.continue",
				decide: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
					return terminaldecision.Decision{
						Kind:       terminaldecision.DecisionContinue,
						ReasonCode: "continue",
						Continue: &terminaldecision.ContinuationIntent{
							TrajectoryRef: "trajectory",
							ControlRef:    "control",
							Provenance:    "internal-control",
							ReasonCode:    "continue",
						},
					}, nil
				},
			},
			wantKind:   terminaldecision.DecisionContinue,
			wantReason: "continue",
			wantID:     "provider.continue",
		},
		{
			name: "allow stop",
			provider: terminalDecisionObservationProvider{
				id: "provider.stop",
				decide: func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error) {
					return terminaldecision.Decision{Kind: terminaldecision.DecisionAllowStop, ReasonCode: "done"}, nil
				},
			},
			wantKind:   terminaldecision.DecisionAllowStop,
			wantReason: "done",
			wantID:     "provider.stop",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probe := &terminalDecisionObservationProbe{}
			var provID string
			var hasID bool
			if tc.provider != nil {
				if id, err := terminaldecision.ProviderIdentity(tc.provider); err == nil {
					provID = id
					hasID = true
				}
			}
			turn := &turnTerminal{
				log:                           slog.New(probe),
				terminalDecisionProviderID:    provID,
				terminalDecisionProviderHasID: hasID,
			}
			turn.sharedTerminalDecision(context.Background(), tc.provider, observedTerminalDecisionInput(false))
			records := probe.snapshot()
			if len(records) != 1 {
				t.Fatalf("observations = %d, want one", len(records))
			}
			record := records[0]
			if record.attrs["provider_id"] != tc.wantID {
				t.Fatalf("provider id = %#v, want %q", record.attrs["provider_id"], tc.wantID)
			}
			if record.attrs["decision_kind"] != string(tc.wantKind) {
				t.Fatalf("decision kind = %#v, want %q", record.attrs["decision_kind"], tc.wantKind)
			}
			if record.attrs["reason_code"] != tc.wantReason {
				t.Fatalf("reason code = %#v, want %q", record.attrs["reason_code"], tc.wantReason)
			}
			candidateCause, ok := record.attrs["candidate_cause"].(string)
			if !ok {
				t.Fatalf("candidate cause is not string: %#v", record.attrs["candidate_cause"])
			}
			if len(candidateCause) > terminaldecision.MaxReasonCodeBytes {
				t.Fatalf("candidate cause exceeded bound")
			}
			reasonCode, ok := record.attrs["reason_code"].(string)
			if !ok {
				t.Fatalf("reason code is not string: %#v", record.attrs["reason_code"])
			}
			if len(reasonCode) > terminaldecision.MaxReasonCodeBytes {
				t.Fatalf("reason code exceeded bound")
			}
			if record.contains(attackerReason) {
				t.Fatalf("attacker provider detail leaked: %#v", record)
			}
		})
	}
}

func TestTerminalDecisionObservationExcludesWaiters(t *testing.T) {
	probe := &terminalDecisionObservationProbe{}
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	provider := terminalDecisionObservationProvider{
		id: "provider.shared",
		decide: func(ctx context.Context, _ terminaldecision.Input) (terminaldecision.Decision, error) {
			calls.Add(1)
			close(entered)
			select {
			case <-release:
				return terminaldecision.Decision{Kind: terminaldecision.DecisionAllowStop, ReasonCode: "done"}, nil
			case <-ctx.Done():
				return terminaldecision.Decision{}, ctx.Err()
			}
		},
	}
	turn := &turnTerminal{
		log:                           slog.New(probe),
		terminalDecisionProviderID:    provider.ID(),
		terminalDecisionProviderHasID: true,
	}
	input := observedTerminalDecisionInput(false)
	firstDone := make(chan struct{})
	go func() {
		turn.sharedTerminalDecision(context.Background(), provider, input)
		close(firstDone)
	}()
	<-entered
	secondDone := make(chan struct{})
	go func() {
		turn.sharedTerminalDecision(context.Background(), provider, input)
		close(secondDone)
	}()
	close(release)
	<-firstDone
	<-secondDone

	if got := calls.Load(); got != 1 {
		t.Fatalf("provider evaluations = %d, want one", got)
	}
	if got := len(probe.snapshot()); got != 1 {
		t.Fatalf("observations = %d, want one actual evaluation, not waiter", got)
	}
}

type terminalDecisionObservationProvider struct {
	id     string
	decide func(context.Context, terminaldecision.Input) (terminaldecision.Decision, error)
}

func (p terminalDecisionObservationProvider) ID() string { return p.id }

func (p terminalDecisionObservationProvider) Decide(ctx context.Context, input terminaldecision.Input) (terminaldecision.Decision, error) {
	return p.decide(ctx, input)
}

func observedTerminalDecisionInput(committed bool) terminaldecision.Input {
	return terminaldecision.Input{
		Candidate: terminaldecision.CanonicalTerminalCandidate{
			Cause:           terminaldecision.CandidateCauseNormal,
			Reference:       "candidate-ref",
			OutputCommitted: committed,
		},
		Request: terminaldecision.RequestIdentity{RequestID: "request-id", TraceID: "trace-id", ALegID: "a-leg", BLegID: "b-leg"},
		Policy:  terminaldecision.PolicySnapshot{Revision: "revision"},
		Evidence: terminaldecision.Evidence{
			Objective:     "objective",
			RecentText:    "recent",
			CandidateText: "candidate",
		},
		Deadline: time.Now().Add(time.Second),
	}
}

type terminalDecisionObservationProbe struct {
	mu      sync.Mutex
	records []terminalDecisionObservedRecord
}

type terminalDecisionObservedRecord struct {
	message string
	attrs   map[string]any
}

func (p *terminalDecisionObservationProbe) Enabled(context.Context, slog.Level) bool { return true }

func (p *terminalDecisionObservationProbe) Handle(_ context.Context, record slog.Record) error {
	attrs := make(map[string]any)
	record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value.Any()
		return true
	})
	p.mu.Lock()
	p.records = append(p.records, terminalDecisionObservedRecord{message: record.Message, attrs: attrs})
	p.mu.Unlock()
	return nil
}

func (p *terminalDecisionObservationProbe) WithAttrs([]slog.Attr) slog.Handler { return p }

func (p *terminalDecisionObservationProbe) WithGroup(string) slog.Handler { return p }

func (p *terminalDecisionObservationProbe) snapshot() []terminalDecisionObservedRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]terminalDecisionObservedRecord(nil), p.records...)
}

func (r terminalDecisionObservedRecord) contains(value string) bool {
	if strings.Contains(r.message, value) {
		return true
	}
	for key, attr := range r.attrs {
		if strings.Contains(key, value) || strings.Contains(asObservationString(attr), value) {
			return true
		}
	}
	return false
}

func asObservationString(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}
