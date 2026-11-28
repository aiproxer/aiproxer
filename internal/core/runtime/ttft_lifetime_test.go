package runtime

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
)

// TestTTFTLifetime_CanonicalCommittedWinnerOutlivesTTFTBudget is the canonical
// counterpart: the open is not on the large-body wire lane, so the backend is
// opened under the executor's open-attempt context.
func TestTTFTLifetime_CanonicalCommittedWinnerOutlivesTTFTBudget(t *testing.T) {
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)

	var openCtx context.Context
	ex.Backends = map[string]execbackend.Backend{
		"ttft": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				openCtx = ctx
				return &ctxBoundStream{
					openCtx: ctx,
					events: []aipapi.Event{
						{Kind: aipapi.EventTextDelta, Delta: "token-1"},
						{Kind: aipapi.EventTextDelta, Delta: "token-2"},
						{Kind: aipapi.EventResponseFinished},
					},
				}, nil
			},
		},
	}

	ctx, cancel := context.WithTimeout(execDetachedCtx(context.Background()), 30*time.Second)
	defer cancel()
	stream, err := ex.Execute(ctx, &aipapi.Call{
		Session: aipapi.SessionRef{ContinuityKey: "ttft-lifetime-canonical"},
		Route:   aipapi.RouteIntent{Selector: "{ttft_timeout=1}ttft:m"},
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("hi")},
		}},
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	ev1, err := stream.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv 1 (first output) failed: %v", err)
	}
	if ev1.Delta != "token-1" {
		t.Fatalf("ev1.Delta = %q, want token-1", ev1.Delta)
	}

	time.Sleep(1500 * time.Millisecond)
	if openCtx == nil {
		t.Fatal("backend Open was never reached")
	}
	if err := openCtx.Err(); err != nil {
		t.Fatalf("winner transport context ended after commit: %v", err)
	}
	ev2, err := stream.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv 2 (post-budget, committed winner) failed: %v", err)
	}
	if ev2.Delta != "token-2" {
		t.Fatalf("ev2.Delta = %q, want token-2", ev2.Delta)
	}
}

// TestTTFTLifetime_CommittedWinnerOutlivesTTFTBudget proves that the TTFT
// budget bounds only the wait for the first output. Once the first output is
// committed, the winner's transport must not die when the budget's deadline
// passes: the stream was opened under a context that carried that deadline.
func TestTTFTLifetime_CommittedWinnerOutlivesTTFTBudget(t *testing.T) {
	ex, _, _ := setupTestExecutor(t)
	ex.Now = time.Now
	src := newTestSource(`{"model":"gpt-4o","messages":[{"role":"user","content":"ttft-lifetime"}]}`)
	acc := makeTestAcceptedAssessment(t, "gen-1", "openai-chat", src, true)
	acc.WireRequest.CandidateModel = "{ttft_timeout=1}b1:m1"

	var openCtx context.Context
	ex.Backends = map[string]execbackend.Backend{
		"b1": {
			OpenWire: func(ctx context.Context, req largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
				openCtx = ctx
				return &ctxBoundStream{
					openCtx: ctx,
					events: []aipapi.Event{
						{Kind: aipapi.EventTextDelta, Delta: "token-1"},
						{Kind: aipapi.EventTextDelta, Delta: "token-2"},
						{Kind: aipapi.EventResponseFinished},
					},
				}, nil
			},
		},
	}

	ctx := execview.WithPrincipal(context.Background(), execview.PrincipalView{ID: "usr-ttft-life"})
	ctx = largebody.WithWireIdentity(ctx, "req-ttft-life", "trace-ttft-life")

	res, err := ex.ExecuteLargeBody(ctx, acc, src)
	if err != nil {
		t.Fatalf("ExecuteLargeBody failed: %v", err)
	}
	defer func() { _ = res.Stream.Close() }()

	ev1, err := res.Stream.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv 1 (first output) failed: %v", err)
	}
	if ev1.Delta != "token-1" {
		t.Fatalf("ev1.Delta = %q, want token-1", ev1.Delta)
	}

	// The first output is committed. Outlive the one-second TTFT budget.
	time.Sleep(1500 * time.Millisecond)
	if openCtx == nil {
		t.Fatal("backend Open was never reached")
	}
	if err := openCtx.Err(); err != nil {
		t.Fatalf("winner transport context ended after commit: %v", err)
	}
	ev2, err := res.Stream.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv 2 (post-budget, committed winner) failed: %v", err)
	}
	if ev2.Delta != "token-2" {
		t.Fatalf("ev2.Delta = %q, want token-2", ev2.Delta)
	}
}

// stallingStream never produces output: Recv blocks until the transport it
// was opened on is cancelled, then reports that cancellation.
type stallingStream struct {
	openCtx context.Context
}

func (s *stallingStream) Recv(context.Context) (aipapi.Event, error) {
	<-s.openCtx.Done()
	return aipapi.Event{}, s.openCtx.Err()
}

func (s *stallingStream) Close() error { return nil }

func (s *stallingStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{}
}

// TestTTFTLifetime_CanonicalPreCommitStallStillTimesOut guards the other half of
// the contract: the scope still bounds the wait for first output. A transport
// that stalls before any output commits must end at the TTFT budget, not hang.
func TestTTFTLifetime_CanonicalPreCommitStallStillTimesOut(t *testing.T) {
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	ex.Backends = map[string]execbackend.Backend{
		"ttft": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return &stallingStream{openCtx: ctx}, nil
			},
		},
	}

	ctx, cancel := context.WithTimeout(execDetachedCtx(context.Background()), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		stream, execErr := ex.Execute(ctx, &aipapi.Call{
			Session: aipapi.SessionRef{ContinuityKey: "ttft-stall-canonical"},
			Route:   aipapi.RouteIntent{Selector: "{ttft_timeout=1}ttft:m"},
			Messages: []aipapi.Message{{
				Role:  aipapi.RoleUser,
				Parts: []aipapi.Part{aipapi.TextPart("hi")},
			}},
		})
		if execErr == nil {
			_, execErr = stream.Recv(ctx)
		}
		done <- execErr
	}()

	select {
	case err := <-done:
		if !errors.Is(err, aipapi.ErrTTFTTimeout) {
			t.Fatalf("stalled attempt err = %v, want aipapi.ErrTTFTTimeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stalled attempt before first output never reached the TTFT budget")
	}
}

// TestTTFTLifetime_FinancialControlCommittedWinnerOutlivesTTFTBudget is the FS1
// counterpart of the canonical regression: with a financial control attached,
// the provider transport must still detach from the TTFT budget once the first
// output commits. The financial owner keeps the TTFT child as its parent, so
// registration, authorization and refusal keep the deadline identity; only the
// transport is released at commit.
func TestTTFTLifetime_FinancialControlCommittedWinnerOutlivesTTFTBudget(t *testing.T) {
	control := &bf402Control{}
	rig := newBF402Rig(t, control)
	rig.ex.Now = time.Now
	digest := bf402Digest("ttft-lifetime-financial")
	var openCtx context.Context
	rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		openCtx = ctx
		facts := bf402PreparedFacts(digest, bf402FinalEstimate)
		facts.Model = candidate.Primary.Model
		if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
			return nil, err
		}
		rig.sends.Add(1)
		return &ctxBoundStream{
			openCtx: ctx,
			events: []aipapi.Event{
				{Kind: aipapi.EventTextDelta, Delta: "token-1"},
				{Kind: aipapi.EventTextDelta, Delta: "token-2"},
				{Kind: aipapi.EventResponseFinished},
			},
		}, nil
	})

	ctx, cancel := context.WithTimeout(bf402PrincipalContext(), 30*time.Second)
	defer cancel()

	stream, err := rig.ex.Execute(ctx, canonicalPanicCall("call-bf402", "{ttft_timeout=1}"+bf402BackendID+":"+bf402ModelID))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	ev1, err := stream.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv 1 (first output) failed: %v", err)
	}
	if ev1.Delta != "token-1" {
		t.Fatalf("ev1.Delta = %q, want token-1", ev1.Delta)
	}

	// The first output is committed. Outlive the one-second TTFT budget.
	time.Sleep(1500 * time.Millisecond)
	if openCtx == nil {
		t.Fatal("backend Open was never reached")
	}
	if ctxErr := openCtx.Err(); ctxErr != nil {
		t.Fatalf("financial transport ended after commit: %v", ctxErr)
	}
	ev2, err := stream.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv 2 (post-budget, committed financial winner) failed: %v", err)
	}
	if ev2.Delta != "token-2" {
		t.Fatalf("ev2.Delta = %q, want token-2", ev2.Delta)
	}
	if got := rig.sends.Load(); got != 1 {
		t.Fatalf("provider sends = %d, want 1", got)
	}
}

// TestTTFTLifetime_FinancialControlPreCommitStallStillTimesOut guards the other
// half of the FS1 transport detach: before the first output commits, the budget
// still ends the provider open. The owner keeps the deadline identity, so the
// stalled attempt surfaces as the global TTFT timeout rather than an anonymous
// cancellation.
func TestTTFTLifetime_FinancialControlPreCommitStallStillTimesOut(t *testing.T) {
	control := &bf402Control{}
	rig := newBF402Rig(t, control)
	rig.ex.Now = time.Now
	digest := bf402Digest("ttft-stall-financial")
	rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		facts := bf402PreparedFacts(digest, bf402FinalEstimate)
		facts.Model = candidate.Primary.Model
		if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
			return nil, err
		}
		rig.sends.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	ctx := bf402PrincipalContext()
	_, err := rig.ex.Execute(ctx, canonicalPanicCall("call-bf402", "{ttft_timeout=1}"+bf402BackendID+":"+bf402ModelID))
	if !errors.Is(err, aipapi.ErrTTFTTimeout) {
		t.Fatalf("stalled financial attempt err = %v, want aipapi.ErrTTFTTimeout", err)
	}
	if got := rig.sends.Load(); got != 1 {
		t.Fatalf("provider sends = %d, want 1 (the funded send stays possible liability)", got)
	}
}

// TestTTFTLifetime_FinancialControlFreezeReachesHandedOffStream proves the new
// FS1 transport cancel edge: a registered freeze must reach a handed-off
// canonical stream, mirroring the large-body wire lane. The owner's TTFT child
// is not the transport's ancestor, so the freeze uses the dedicated transport
// cancel instead of relying on the budget.
func TestTTFTLifetime_FinancialControlFreezeReachesHandedOffStream(t *testing.T) {
	control := &bf402Control{}
	rig := newBF402Rig(t, control)
	rig.ex.Now = time.Now
	digest := bf402Digest("ttft-freeze-handoff")
	var adapterCtx context.Context
	rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		adapterCtx = ctx
		facts := bf402PreparedFacts(digest, bf402FinalEstimate)
		facts.Model = candidate.Primary.Model
		if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
			return nil, err
		}
		rig.sends.Add(1)
		return &ctxBoundStream{
			openCtx: ctx,
			events: []aipapi.Event{
				{Kind: aipapi.EventTextDelta, Delta: "first"},
				{Kind: aipapi.EventTextDelta, Delta: "second"},
				{Kind: aipapi.EventResponseFinished},
			},
		}, nil
	})

	ctx := bf402PrincipalContext()
	stream, err := rig.ex.Execute(ctx, canonicalPanicCall("call-bf402", "[ttft_timeout=60]"+bf402BackendID+":"+bf402ModelID))
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	ev1, err := stream.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv 1 failed: %v", err)
	}
	if ev1.Delta != "first" {
		t.Fatalf("ev1.Delta = %q, want first", ev1.Delta)
	}

	control.mu.Lock()
	cancelRegistered := control.cancel
	control.mu.Unlock()
	if cancelRegistered == nil {
		t.Fatal("registration handed no cancel handle to the control")
	}
	cancelRegistered(&billing.FinancialDenial{Code: billing.FinancialAccountFrozen})

	if adapterCtx == nil {
		t.Fatal("backend Open was never reached")
	}
	if ctxErr := adapterCtx.Err(); !errors.Is(ctxErr, context.Canceled) {
		t.Fatalf("handed-off transport err = %v, want context.Canceled", ctxErr)
	}
	if cause := context.Cause(adapterCtx); !errors.Is(cause, billing.ErrAccountFrozen) {
		t.Fatalf("handed-off transport cause = %v, want ErrAccountFrozen", cause)
	}
	ev2, err := stream.Recv(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Recv 2 err = %v, want context.Canceled after the registered freeze", err)
	}
	if ev2.Delta != "" {
		t.Fatalf("ev2.Delta = %q, want empty", ev2.Delta)
	}
	authorizes, dispositions, _, _ := control.snapshot()
	if len(authorizes) != 1 {
		t.Fatalf("authorizes = %d, want 1 (the send was funded before the freeze)", len(authorizes))
	}
	if len(dispositions) != 0 {
		t.Fatalf("dispositions = %d, want 0 (a freeze invents no unpaid disposition)", len(dispositions))
	}
}

// TestTTFTLifetime_ParallelCommittedWinnerOutlivesTTFTBudget proves the parallel
// race arm: the winner's transport is opened on an arm that ends at handoff, so
// it must detach from the arm once the arm hands the stream over. A stream bound
// to its open context must still serve output after the arm goroutine returned
// and after the per-leg TTFT budget expired.
func TestTTFTLifetime_ParallelCommittedWinnerOutlivesTTFTBudget(t *testing.T) {
	ex, _, _ := setupTestExecutor(t)
	ex.Now = time.Now
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)

	var winnerCtx context.Context
	var winnerMu sync.Mutex
	ex.Backends = map[string]execbackend.Backend{
		"winner": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				winnerMu.Lock()
				winnerCtx = ctx
				winnerMu.Unlock()
				return &ctxBoundStream{
					openCtx: ctx,
					events: []aipapi.Event{
						{Kind: aipapi.EventTextDelta, Delta: "token-1"},
						{Kind: aipapi.EventTextDelta, Delta: "token-2"},
						{Kind: aipapi.EventResponseFinished},
					},
				}, nil
			},
		},
		"stalled": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		},
	}

	ctx, cancel := context.WithTimeout(execDetachedCtx(context.Background()), 30*time.Second)
	defer cancel()
	stream, err := ex.Execute(ctx, &aipapi.Call{
		Session: aipapi.SessionRef{ContinuityKey: "ttft-lifetime-parallel"},
		Route:   aipapi.RouteIntent{Selector: "[ttft_timeout=1]winner:m![ttft_timeout=1]stalled:m"},
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("hi")},
		}},
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	ev1, err := stream.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv 1 (first output) failed: %v", err)
	}
	if ev1.Delta != "token-1" {
		t.Fatalf("ev1.Delta = %q, want token-1", ev1.Delta)
	}

	// The arm has handed over and the one-second per-leg TTFT budget has passed.
	time.Sleep(1500 * time.Millisecond)
	winnerMu.Lock()
	openCtx := winnerCtx
	winnerMu.Unlock()
	if openCtx == nil {
		t.Fatal("winning backend Open was never reached")
	}
	if ctxErr := openCtx.Err(); ctxErr != nil {
		t.Fatalf("parallel winner transport ended after handoff: %v", ctxErr)
	}
	ev2, err := stream.Recv(ctx)
	if err != nil {
		t.Fatalf("Recv 2 (post-handoff, committed parallel winner) failed: %v", err)
	}
	if ev2.Delta != "token-2" {
		t.Fatalf("ev2.Delta = %q, want token-2", ev2.Delta)
	}
}
