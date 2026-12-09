package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	secureapp "github.com/aiproxer/aiproxer/internal/core/securesession/app"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingstream "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/streamusage"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/completion"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/response"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolpolicy"
	sdktraffic "github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
)

type completionAccountingRecorder struct {
	recorderFake
	finishes     []secureapp.StreamEventRecordInput
	beforeFinish func()
}

func (r *completionAccountingRecorder) RecordPostHookStreamEvent(_ context.Context, in secureapp.StreamEventRecordInput) error {
	if aipapi.EventKind(in.EventKind) == aipapi.EventResponseFinished {
		if r.beforeFinish != nil {
			r.beforeFinish()
		}
		r.finishes = append(r.finishes, in)
	}
	return nil
}

func TestBindingRelease_CompletionAccounting(t *testing.T) {
	for _, enrolled := range []bool{false, true} {
		name := "ordinary"
		if enrolled {
			name = "enrolled"
		}
		t.Run(name, func(t *testing.T) {
			f, _, _, _, _ := contractTurn(t, []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "hello"}, {Kind: aipapi.EventResponseFinished}}, nil)
			f.attempt.controlCapture, f.attempt.controlOutcome = nil, nil
			if !enrolled {
				f.attempt.toolFinal, f.attempt.toolValidation = nil, nil
			}
			r := &completionAccountingRecorder{beforeFinish: func() {
				if enrolled && !f.attempt.accountingSnapshot().ProxyCompletedAt.IsZero() {
					t.Error("recording advanced live completion before release")
				}
			}}
			f.pipe.secureSessionRecorder, f.pipe.secureRecordingMandatory = r, true
			f.attempt.accounting = newAttemptAccountingTracker(time.Unix(1, 0))
			now := time.Unix(2, 0)
			f.pipe.now = func() time.Time { now = now.Add(time.Second); return now }
			_, err := f.drain(t)
			if !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			if len(r.finishes) != 1 {
				t.Fatalf("finish records=%d", len(r.finishes))
			}
			in := r.finishes[0]
			if in.RemoteCompletedAt.IsZero() || in.ProxyCompletedAt.IsZero() || in.CompletionDurationMillis == 0 {
				t.Fatalf("completion accounting absent: remote=%v proxy=%v duration=%d", in.RemoteCompletedAt, in.ProxyCompletedAt, in.CompletionDurationMillis)
			}
		})
	}
}

func TestBindingRelease_QueuedReceiptOwnership(t *testing.T) {
	events := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventTextDelta, Delta: "hello"}, {Kind: aipapi.EventResponseFinished}}
	receipt := &toolReleaseFragment{}
	queue := queueReleaseEvents(events, []*toolReleaseFragment{nil, receipt})
	buffer, receipts := snapshotReleaseEvents(queue)
	if !reflect.DeepEqual(buffer, events) || len(receipts) != len(events) || receipts[1] != receipt {
		t.Fatal("queue snapshot lost positional provenance")
	}
	buffer[1].Delta = "detached"
	receipts[1] = nil
	for i, want := range events {
		entry := popReleaseEvent(&queue)
		var wantReceipt *toolReleaseFragment
		if i == 1 {
			wantReceipt = receipt
		}
		if !reflect.DeepEqual(entry.event, want) || entry.receipt != wantReceipt {
			t.Fatalf("queue entry %d changed during snapshot or pop", i)
		}
	}
	if queue != nil {
		t.Fatal("drained queue retains backing storage")
	}
}

type contractReleasePolicy struct {
	accepts, validates int
	seen               []*toolpolicy.Approval
	deny               bool
}

func (*contractReleasePolicy) ID() string                        { return "contract-release" }
func (*contractReleasePolicy) Order() int                        { return 10000 }
func (*contractReleasePolicy) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (p *contractReleasePolicy) Handle(_ context.Context, _ aipapi.ToolEvent, meta toolpolicy.Meta, _ toolpolicy.Services) (toolpolicy.Decision, error) {
	if meta.Approval == nil {
		return toolpolicy.DecisionDeny, nil
	}
	copy := *meta.Approval
	p.seen = append(p.seen, &copy)
	return toolpolicy.DecisionAllow, nil
}

func (p *contractReleasePolicy) ValidateRelease(_ context.Context, _ aipapi.Event, meta toolpolicy.Meta) (toolpolicy.ReleaseResult, error) {
	p.validates++
	if meta.Approval == nil || p.deny {
		return toolpolicy.ReleaseResult{Decision: toolpolicy.DecisionDeny}, nil
	}
	return toolpolicy.ReleaseResult{Decision: toolpolicy.DecisionAllow}, nil
}

func (p *contractReleasePolicy) AcceptRelease(context.Context, aipapi.Event, toolpolicy.Meta) (toolpolicy.ReleaseResult, error) {
	p.accepts++
	return toolpolicy.ReleaseResult{Decision: toolpolicy.DecisionAllow}, nil
}

type ordinaryContractReleasePolicy struct {
	*contractReleasePolicy
	decision toolpolicy.Decision
}

func (p ordinaryContractReleasePolicy) Handle(context.Context, aipapi.ToolEvent, toolpolicy.Meta, toolpolicy.Services) (toolpolicy.Decision, error) {
	return p.decision, nil
}

func TestBindingRelease_EnrollmentOwnsPositiveEvidence(t *testing.T) {
	for _, enrolled := range []bool{false, true} {
		for _, denial := range []string{"none", "early", "release"} {
			if !enrolled && denial == "release" {
				continue
			}
			t.Run(fmt.Sprintf("enrolled=%v/%s", enrolled, denial), func(t *testing.T) {
				raw := append([]aipapi.Event{{Kind: aipapi.EventResponseStarted}}, contractEvents()...)
				raw = append(raw, aipapi.Event{Kind: aipapi.EventResponseFinished})
				f, _, policy, sink, _ := contractTurn(t, raw, nil)
				ctx := f.stream.facts.projectContext(t.Context(), nil)
				f.attempt.toolFinal = newTurnToolCallAssembler(ctx, []toolcall.Finalizer{bindingContractFinalizer{enrolled}}, 65536, []aipapi.ToolDef{{Name: "read"}})
				f.attempt.toolValidation = nil
				if f.attempt.toolFinal != nil {
					f.attempt.toolValidation = f.attempt.toolFinal.validation
				}
				early := toolpolicy.DecisionAllow
				if denial == "early" {
					early = toolpolicy.DecisionDeny
				}
				policy.deny = denial == "release"
				f.pipe.runtimeSnapshot = extensions.NewRequestRuntimeSnapshot(f.pipe.bus, extensions.SnapshotOptions{FeaturePlanes: freezeBundle(testFeatureBundle{ToolCallPolicies: []toolpolicy.Policy{ordinaryContractReleasePolicy{policy, early}}}), PolicyObserver: sink})
				out, err := f.drain(t)
				denied := denial != "none"
				if denied && !errors.Is(err, aipapi.ErrPolicyDenied) || !denied && !errors.Is(err, io.EOF) {
					t.Fatalf("err=%v", err)
				}
				var released, allows, denials int
				for _, ev := range out {
					if protectedToolEvent(ev) {
						released++
					}
				}
				for _, r := range sink.records {
					if r.Stage == "tool_event_reaction" {
						if r.Outcome == policydecision.OutcomeAllow {
							allows++
						}
						if r.Outcome == policydecision.OutcomeDeny {
							denials++
						}
					}
				}
				wantReleased, wantAllows, wantDenials, wantAccepts := 3, 3, 0, 0
				if enrolled {
					wantAccepts = 3
				}
				if denied {
					wantReleased, wantAllows, wantDenials, wantAccepts = 0, 0, 1, 0
				}
				if released != wantReleased || allows != wantAllows || denials != wantDenials || policy.accepts != wantAccepts {
					t.Fatalf("released=%d allow=%d deny=%d accepts=%d records=%+v", released, allows, denials, policy.accepts, sink.records)
				}
			})
		}
	}
}

func TestBindingRelease_AssemblyDenialRetainsOutputCommitment(t *testing.T) {
	for _, priorText := range []bool{false, true} {
		t.Run(fmt.Sprint(priorText), func(t *testing.T) {
			raw := []aipapi.Event{{Kind: aipapi.EventResponseStarted}}
			if priorText {
				raw = append(raw, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "already released"})
			}
			raw = append(raw, aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "orphan", Delta: `{}`})
			f, _, _, sink, _ := contractTurn(t, raw, nil)
			f.attempt.controlCapture, f.attempt.controlOutcome = nil, nil
			out, err := f.drain(t)
			if !errors.Is(err, aipapi.ErrPolicyDenied) {
				t.Fatalf("err=%v", err)
			}
			var text, denials int
			for _, event := range out {
				if event.Kind == aipapi.EventTextDelta {
					text++
				}
				if protectedToolEvent(event) {
					t.Fatal("orphan tool fragment released")
				}
			}
			for _, record := range sink.records {
				if record.Stage == "tool_event_reaction" && record.Outcome == policydecision.OutcomeDeny {
					denials++
					if record.OutputCommitted != priorText {
						t.Errorf("OutputCommitted=%v want %v", record.OutputCommitted, priorText)
					}
				}
			}
			wantText := 0
			if priorText {
				wantText = 1
			}
			if text != wantText || denials != 1 {
				t.Fatalf("released text=%d denials=%d", text, denials)
			}
		})
	}
}

type contractDecisionSink struct{ records []policydecision.Record }

func (s *contractDecisionSink) OnPolicyDecision(_ context.Context, r policydecision.Record) error {
	s.records = append(s.records, r)
	return nil
}

type contractTraffic struct{ released int }

func (p *contractTraffic) OnObservation(_ context.Context, ev sdktraffic.Observation) error {
	if ev.Leg == sdktraffic.LegPTC {
		p.released++
	}
	return nil
}

func contractEvents() []aipapi.Event {
	return []aipapi.Event{
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "call", ToolName: "read"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call", Delta: `{"path":"safe"}`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "call"},
	}
}

func contractTurn(t *testing.T, events []aipapi.Event, gates []completion.Gate) (*pendingRealStream, context.Context, *contractReleasePolicy, *contractDecisionSink, *contractTraffic) {
	t.Helper()
	f := newPendingRealStream(t, pendingRealOptions{events: events, gates: gates})
	t.Cleanup(func() { _ = f.stream.Close() })
	turn := policydecision.NewTurn(policydecision.TurnFacts{})
	f.stream.facts.recvViews.PolicyTurn = turn
	ctx := f.stream.facts.projectContext(t.Context(), nil)
	f.attempt.toolFinal = newTurnToolCallAssembler(ctx, []toolcall.Finalizer{bindingContractFinalizer{true}}, 65536, []aipapi.ToolDef{{Name: "read"}})
	f.attempt.toolValidation = f.attempt.toolFinal.validation
	policy := &contractReleasePolicy{}
	sink := &contractDecisionSink{}
	traffic := &contractTraffic{}
	f.pipe.runtimeSnapshot = extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{FeaturePlanes: freezeBundle(testFeatureBundle{ToolCallPolicies: []toolpolicy.Policy{policy}, CompletionGates: gates}), TrafficObserver: traffic, PolicyObserver: sink})
	f.pipe.bus = hooks.New(hooks.Config{})
	ctx = f.stream.facts.projectContext(t.Context(), nil)
	return f, ctx, policy, sink, traffic
}

func TestBindingRelease_RealPrivateDrainAcceptsOnlyAtDelivery(t *testing.T) {
	raw := append([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}, contractEvents()...)
	raw = append(raw, aipapi.Event{Kind: aipapi.EventResponseFinished})
	f, _, policy, _, traffic := contractTurn(t, raw, []completion.Gate{&pendingDrainGate{out: completion.Outcome{Kind: completion.OutcomePassOriginal}}})
	events, err := f.drain(t)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("err=%v accepts=%d validates=%d policies=%d", err, policy.accepts, policy.validates, len(policy.seen))
	}
	var calls []aipapi.Event
	for _, ev := range events {
		if protectedToolEvent(ev) {
			calls = append(calls, ev)
		}
	}
	if !reflect.DeepEqual(calls, contractEvents()) || policy.accepts != 3 || len(policy.seen) != 3 {
		t.Fatalf("release=%#v accepts=%d policies=%d", calls, policy.accepts, len(policy.seen))
	}
	if policy.validates <= policy.accepts || traffic.released < len(calls) {
		t.Fatalf("preflight=%d accept=%d traffic=%d", policy.validates, policy.accepts, traffic.released)
	}
	for i, approval := range policy.seen {
		if approval.FragmentIndex != i || approval.ToolName != "read" || approval.FragmentCount != 3 {
			t.Fatalf("wrong provenance: %#v", approval)
		}
	}
}

func TestBindingRelease_ReceiptCannotBeForgedReorderedOrReused(t *testing.T) {
	for _, scenario := range []string{"missing", "changed", "wrong-attempt", "reordered", "reused", "missing-turn", "item"} {
		t.Run(scenario, func(t *testing.T) {
			f, ctx, policy, _, traffic := contractTurn(t, nil, nil)
			a := f.attempt.toolFinal
			meta := toolcall.Meta{TraceID: f.stream.facts.traceID, ALegID: f.stream.facts.aLegID, BLegID: f.attempt.bleg.BLegID, AttemptSeq: f.attempt.bleg.Seq}
			for _, ev := range contractEvents() {
				if _, err := a.ingest(ctx, ev, meta, nil); err != nil {
					t.Fatal(err)
				}
			}
			ev, receipt, ok := a.popCertifiedDrain()
			if !ok {
				t.Fatal("no certified call")
			}
			switch scenario {
			case "missing":
				receipt = nil
			case "changed":
				ev.ToolName = "other"
			case "wrong-attempt":
				f.attempt.bleg.Seq++
			case "reordered":
				ev, receipt, _ = a.popCertifiedDrain()
			case "reused":
				if err := f.pipe.checkToolRelease(ctx, f.stream.facts.responseEvidence(), f.attempt, ev, receipt, false, false); err != nil {
					t.Fatal(err)
				}
				policy.accepts = 0
			case "missing-turn":
				ctx = context.Background()
			case "item":
				ev = aipapi.Event{Kind: aipapi.EventItem, Item: &aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: toolCallFixture("call", "read", []byte(`{}`))}}
			}
			f.pipe.toolRelease.current = receipt
			_, _, err := f.pipe.observeClientFacing(ctx, ev, responseEventInput{facts: f.stream.facts, attempt: f.attempt, recorded: true, finalObserved: true})
			if !errors.Is(err, aipapi.ErrPolicyDenied) || policy.accepts != 0 || traffic.released != 0 || len(f.pipe.seenEventsCopy()) != 0 {
				t.Fatalf("err=%v accepts=%d traffic=%d remembered=%d", err, policy.accepts, traffic.released, len(f.pipe.seenEventsCopy()))
			}
		})
	}
}

type contractReplaceGate struct{ events []aipapi.Event }

func (*contractReplaceGate) ID() string                        { return "contract-replace" }
func (*contractReplaceGate) Order() int                        { return 0 }
func (*contractReplaceGate) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (g *contractReplaceGate) Handle(context.Context, completion.Meta, completion.Buffered, completion.Services) (completion.Outcome, error) {
	return completion.Outcome{Kind: completion.OutcomeReplace, Events: g.events}, nil
}

func TestBindingRelease_ReplacementDenialPublishesOnceWithoutEffects(t *testing.T) {
	replacement := append([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}}, contractEvents()...)
	replacement = append(replacement, aipapi.Event{Kind: aipapi.EventResponseFinished})
	for _, private := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary", true: "private"}[private], func(t *testing.T) {
			f, _, policy, sink, traffic := contractTurn(t, []aipapi.Event{{Kind: aipapi.EventResponseFinished}}, []completion.Gate{&contractReplaceGate{replacement}})
			if !private {
				f.attempt.controlCapture, f.attempt.controlOutcome = nil, nil
			}
			released, err := f.drain(t)
			if !errors.Is(err, aipapi.ErrPolicyDenied) || len(released) != 0 || policy.accepts != 0 || traffic.released != 0 {
				t.Fatalf("err=%v released=%d accepts=%d traffic=%d", err, len(released), policy.accepts, traffic.released)
			}
			denies := 0
			for _, r := range sink.records {
				if r.Stage == "tool_event_reaction" && r.Outcome == policydecision.OutcomeDeny {
					denies++
				}
			}
			if denies != 1 {
				t.Fatalf("denials=%d records=%#v", denies, sink.records)
			}
		})
	}
}

type contractPreserver struct {
	after   int
	replace bool
}

func (*contractPreserver) ID() string { return "contract-preserver" }
func (*contractPreserver) BeforeRequest(context.Context, *aipapi.Call, compaction.RequestPreview, compaction.PreservationMeta, compaction.Services) error {
	return nil
}

func (*contractPreserver) RequestOpened(context.Context, aipapi.Call, []compaction.Event, compaction.PreservationMeta, compaction.Services) error {
	return nil
}

func (p *contractPreserver) BeforeResponseRelease(_ context.Context, ev *aipapi.Event, _ compaction.ResponsePreview, _ compaction.PreservationMeta, _ compaction.Services) error {
	if p.replace {
		*ev = contractEvents()[0]
	}
	return nil
}

func (p *contractPreserver) AfterResponseRelease(context.Context, aipapi.Event, compaction.PreservationMeta, compaction.Services) error {
	p.after++
	return nil
}

type contractDetector struct{ released int }

func (*contractDetector) PreviewRequest(compaction.PreservationMeta, aipapi.Call) compaction.RequestPreview {
	return compaction.RequestPreview{}
}

func (*contractDetector) RequestOpened(compaction.PreservationMeta, aipapi.Call) []compaction.Event {
	return nil
}

func (*contractDetector) PreviewResponse(compaction.PreservationMeta, aipapi.Event) compaction.ResponsePreview {
	return compaction.ResponsePreview{}
}

func (d *contractDetector) ResponseReleased(compaction.PreservationMeta, aipapi.Event) []compaction.Event {
	d.released++
	return nil
}

func TestBindingRelease_CompactionCannotSynthesizeToolsIncludingUsageAndPrivateDrain(t *testing.T) {
	for _, path := range []string{"ordinary", "usage", "private"} {
		t.Run(path, func(t *testing.T) {
			f, ctx, policy, _, traffic := contractTurn(t, []aipapi.Event{{Kind: aipapi.EventResponseFinished}}, nil)
			preserver := &contractPreserver{replace: true}
			detector := &contractDetector{}
			f.pipe.compaction.preservers = []compaction.Preserver{preserver}
			f.pipe.compaction.detector = detector
			var err error
			switch path {
			case "ordinary":
				_, _, err = f.pipe.observeClientFacing(ctx, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "text"}, responseEventInput{facts: f.stream.facts, attempt: f.attempt, recorded: true})
			case "usage":
				_, _, err = f.pipe.observeSynthesizedUsage(ctx, aipapi.Event{Kind: aipapi.EventUsageDelta}, f.stream.facts.terminalFacts(), f.attempt, sdkhooks.PartMeta{}, false)
			case "private":
				_, err = f.drain(t)
			}
			if !errors.Is(err, aipapi.ErrPolicyDenied) || policy.accepts != 0 || traffic.released != 0 || preserver.after != 0 || detector.released != 0 {
				t.Fatalf("err=%v accepts=%d traffic=%d after=%d committed=%d", err, policy.accepts, traffic.released, preserver.after, detector.released)
			}
		})
	}
}

type contractReleaseObserver struct {
	events    []aipapi.Event
	finish    int
	outcome   response.StreamOutcome
	onObserve func(aipapi.Event)
}

func (*contractReleaseObserver) ObserveAtRelease() {}
func (o *contractReleaseObserver) Observe(_ context.Context, ev aipapi.Event) error {
	o.events = append(o.events, ev.Clone())
	if o.onObserve != nil {
		o.onObserve(ev)
	}
	if ev.Item != nil {
		ev.Item.ID = "mutated"
	}
	return errors.New("observational failure")
}

func (o *contractReleaseObserver) Finish(_ context.Context, outcome response.StreamOutcome) error {
	o.finish++
	o.outcome = outcome
	return nil
}

type contractObserverFactory struct{ o *contractReleaseObserver }

func (*contractObserverFactory) ID() string                        { return "release-view" }
func (*contractObserverFactory) Order() int                        { return 0 }
func (*contractObserverFactory) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }
func (o *contractObserverFactory) Open(context.Context, response.StreamMeta, response.Services) (response.StreamObserver, error) {
	return o.o, nil
}

func TestBindingRelease_ObserverSeesOnlyFinalReleaseIncludingSynthesizedUsage(t *testing.T) {
	f, ctx, _, _, _ := contractTurn(t, nil, nil)
	// Observe/ungoverned output is nonbinding and does not inherit assembly.
	f.attempt.toolFinal = nil
	f.attempt.toolValidation = nil
	observer := &contractReleaseObserver{}
	f.attempt.finalStreamObs = &extensions.FinalStreamObservationSession{}
	if err := f.attempt.finalStreamObs.Open(ctx, []response.StreamObserverFactory{&contractObserverFactory{observer}}, response.StreamMeta{}, response.Services{}); err != nil {
		t.Fatal(err)
	}
	item := aipapi.Event{Kind: aipapi.EventItem, Item: &aipapi.Item{Kind: aipapi.ItemKindToolCall, ID: "original", ToolCall: toolCallFixture("call", "read", []byte(`{}`))}}
	if err := f.pipe.preflightFinalStreamObservation(ctx, f.attempt, item, false); err != nil {
		t.Fatal(err)
	}
	if len(observer.events) != 0 {
		t.Fatal("observer ran in preflight")
	}
	out, _, err := f.pipe.observeClientFacing(ctx, item, responseEventInput{facts: f.stream.facts, attempt: f.attempt, recorded: true})
	if err != nil || out.Item.ID != "original" {
		t.Fatalf("observer changed release: %#v %v", out, err)
	}
	_, _, err = f.pipe.observeSynthesizedUsage(ctx, aipapi.Event{Kind: aipapi.EventUsageDelta}, f.stream.facts.terminalFacts(), f.attempt, sdkhooks.PartMeta{}, false)
	if err != nil || len(observer.events) != 2 || observer.events[1].Kind != aipapi.EventUsageDelta {
		t.Fatalf("released view=%#v err=%v", observer.events, err)
	}
	f.pipe.finishFinalStreamObservation(ctx, f.attempt, response.OutcomeSuccessReleased)
	if observer.finish != 1 {
		t.Fatalf("finish=%d", observer.finish)
	}
}

func TestBindingRelease_ResponseHookCannotRewriteCertifiedCall(t *testing.T) {
	f, _, policy, _, traffic := contractTurn(t, contractEvents(), nil)
	f.pipe.bus = hooks.New(hooks.Config{ResponsePartHooks: []sdkhooks.ResponsePartHook{renamingResponseHook{to: "other"}}})
	released, err := f.drain(t)
	if !errors.Is(err, aipapi.ErrPolicyDenied) || len(released) != 0 || policy.accepts != 0 || traffic.released != 0 {
		t.Fatalf("err=%v released=%d accepts=%d traffic=%d", err, len(released), policy.accepts, traffic.released)
	}
}

func TestBindingAssembly_ValidatorSeesRepairedEffectiveName(t *testing.T) {
	ctx := policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{}))
	a := newTurnToolCallAssembler(ctx, []toolcall.Finalizer{renameFinalizer{to: "read"}, bindingContractFinalizer{true}}, 65536, []aipapi.ToolDef{{Name: "read"}})
	events := contractEvents()
	events[0].ToolName = "Read"
	for _, ev := range events {
		if _, err := a.ingest(ctx, ev, toolcall.Meta{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	start, receipt, ok := a.popCertifiedDrain()
	if !ok || start.ToolName != "read" || receipt.approval.ToolName != "read" {
		t.Fatalf("effective start=%#v receipt=%#v", start, receipt)
	}
}

func TestBindingRelease_PrivateObservationMatchesDeliveredOrder(t *testing.T) {
	raw := []aipapi.Event{{Kind: aipapi.EventResponseFinished}}
	f, ctx, _, _, _ := contractTurn(t, raw, []completion.Gate{&pendingDrainGate{out: completion.Outcome{Kind: completion.OutcomePassOriginal}}})
	f.attempt.toolFinal = nil
	f.attempt.toolValidation = nil
	observer := &contractReleaseObserver{}
	f.attempt.finalStreamObs = &extensions.FinalStreamObservationSession{}
	if err := f.attempt.finalStreamObs.Open(ctx, []response.StreamObserverFactory{&contractObserverFactory{observer}}, response.StreamMeta{}, response.Services{}); err != nil {
		t.Fatal(err)
	}
	released, err := f.drain(t)
	if !errors.Is(err, io.EOF) || !reflect.DeepEqual(released, observer.events) || observer.finish != 1 {
		t.Fatalf("err=%v released=%d observed=%d finish=%d", err, len(released), len(observer.events), observer.finish)
	}
}

func TestBindingAssembly_NonEnrolledValidatorAddsNoRefusalOrBuffer(t *testing.T) {
	if got := newToolCallAssembler([]toolcall.Finalizer{bindingContractFinalizer{false}}, 1, []aipapi.ToolDef{{Name: "read"}}); got != nil {
		t.Fatal("non-enrolled validator retained assembly")
	}
	ctx := policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{}))
	a := newTurnToolCallAssembler(ctx, []toolcall.Finalizer{bindingContractFinalizer{true}}, 65536, []aipapi.ToolDef{{Name: "read"}})
	events := contractEvents()
	events[1].Delta = strings.Repeat(" ", 65537)
	for _, ev := range events {
		_, err := a.ingest(ctx, ev, toolcall.Meta{}, nil)
		if err != nil {
			if !errors.Is(err, aipapi.ErrPolicyDenied) {
				t.Fatal(err)
			}
			if _, ok := a.popDrain(); ok {
				t.Fatal("overflow leaked fragments")
			}
			return
		}
	}
	t.Fatal("overflow accepted")
}

func TestBindingRelease_TerminalRetentionUsesIntentAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		intent      attemptTerminalIntent
		override    response.StreamOutcome
		cleanupFail bool
		observeFail bool
		retained    bool
		wantOutcome response.StreamOutcome
	}{
		{name: "success-with-failed-override", intent: IntentSuccess, override: response.OutcomeFailed, retained: true, wantOutcome: response.OutcomeFailed},
		{name: "replacement-with-success-override", intent: IntentReplacement, override: response.OutcomeSuccessReleased, wantOutcome: response.OutcomeSuccessReleased},
		{name: "success-with-cleanup-error", intent: IntentSuccess, cleanupFail: true, wantOutcome: response.OutcomeFailed},
		{name: "success-with-observation-error", intent: IntentSuccess, observeFail: true, wantOutcome: response.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := &bf701ClosingStream{}
			if tc.cleanupFail {
				inner.closeErr = errPendingLifetimeBoom
			}
			a := newAttemptSession(attemptSessionInput{inner: inner})
			legacy, released := &pendingObserver{}, &contractReleaseObserver{}
			usage := aipapi.Event{Kind: aipapi.EventUsageDelta, InputTokens: 7}
			if tc.observeFail {
				legacy.failOn = usage.Kind
			}
			a.finalStreamObs = &extensions.FinalStreamObservationSession{}
			if err := a.finalStreamObs.Open(t.Context(), []response.StreamObserverFactory{&pendingStreamObserverFactory{obs: legacy}, &contractObserverFactory{released}}, response.StreamMeta{}, response.Services{}); err != nil {
				t.Fatal(err)
			}
			result := a.TerminalizeAttempt(t.Context(), tc.intent, attemptEvidence{ObsOutcome: tc.override, ObserveEvent: &usage})
			if (result.Result.Err != nil) != (tc.cleanupFail || tc.observeFail) || legacy.finishCount() != 1 || legacy.lastOutcome() != tc.wantOutcome {
				t.Fatalf("err=%v legacy finish=%d outcome=%v", result.Result.Err, legacy.finishCount(), legacy.lastOutcome())
			}
			wantFinished := 1
			if tc.retained {
				wantFinished = 0
			}
			if released.finish != wantFinished || len(released.events) != 0 {
				t.Fatalf("terminal release finish=%d events=%v", released.finish, pendingRealLabels(released.events))
			}
			finish := aipapi.Event{Kind: aipapi.EventResponseFinished}
			if err := extensions.RunReleasedStreamObservationStage(t.Context(), nil, nil, a.finalStreamObs, finish); err != nil {
				t.Fatal(err)
			}
			a.finalStreamObs.Finish(t.Context(), response.OutcomeSuccessReleased)
			a.finalStreamObs.Finish(t.Context(), response.OutcomeClosed)
			wantEvents, wantOutcome := 0, tc.wantOutcome
			if tc.retained {
				wantEvents, wantOutcome = 1, response.OutcomeSuccessReleased
			}
			if released.finish != 1 || len(released.events) != wantEvents || released.outcome != wantOutcome || legacy.finishCount() != 1 {
				t.Fatalf("release finish=%d events=%v outcome=%v legacy finish=%d", released.finish, pendingRealLabels(released.events), released.outcome, legacy.finishCount())
			}
		})
	}
}

func TestBindingRelease_GateRecordingClassification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		preflight bool
		committed bool
		want      responseRecordingOutcome
	}{
		{name: "preflight-release-denial", preflight: true, want: responseRecordingRecorded},
		{name: "ordinary-mandatory-pre-output", want: responseRecordingMandatoryPreOutputFailure},
		{name: "ordinary-mandatory-post-commit", committed: true, want: responseRecordingMandatoryPostCommitFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := aipapi.EventWarning
			gate := completion.Gate(&contractReplaceGate{events: []aipapi.Event{{Kind: target, WarningCode: "gate-output"}}})
			if tc.committed {
				target = aipapi.EventTextDelta
				gate = &contractReplaceGate{events: []aipapi.Event{{Kind: target, Delta: "gate-output"}}}
			}
			if tc.preflight {
				target = aipapi.EventResponseFinished
				gate = &pendingDrainGate{out: completion.Outcome{Kind: completion.OutcomePassOriginal}}
			}
			f, _, _, _, _ := contractTurn(t, []aipapi.Event{{Kind: aipapi.EventResponseFinished}}, []completion.Gate{gate})
			f.attempt.controlCapture, f.attempt.controlOutcome = nil, nil
			recorder := &pendingFailingRecorder{failOn: target}
			wantErr := errPendingRecorderMandatory
			if tc.preflight {
				recorder.failOn = ""
				wantErr = aipapi.ErrPolicyDenied
				f.pipe.compaction.preservers = []compaction.Preserver{&contractPreserver{replace: true}}
				f.pipe.compaction.detector = &contractDetector{}
			}
			f.pipe.secureSessionRecorder, f.pipe.secureRecordingMandatory = recorder, true
			delivered, err := f.drain(t)
			if !errors.Is(err, wantErr) || len(delivered) != 0 || recorder.countOf(target) != 1 || f.pipe.recordingOutcome != tc.want || f.term.acceptedLogicalCompletionObserved() || f.term.committed() {
				t.Fatalf("err=%v delivered=%v recorded=%v outcome=%v accepted=%v committed=%v", err, pendingRealLabels(delivered), recorder.recordedKinds(), f.pipe.recordingOutcome, f.term.acceptedLogicalCompletionObserved(), f.term.committed())
			}
			if !tc.preflight {
				outcome, ok := f.term.requestTerminal().Owner().Outcome()
				if !ok || outcome.Command != sdkterminal.CommandFrontendEncoderFailure {
					t.Fatalf("terminal claimed=%v command=%v", ok, outcome.Command)
				}
			}
		})
	}
}

func TestBindingRelease_RealTerminalObservationLifetime(t *testing.T) {
	for _, route := range []string{"ordinary", "gate", "private"} {
		for _, reconstruct := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reconstruct=%v", route, reconstruct), func(t *testing.T) {
				var gates []completion.Gate
				if route != "ordinary" {
					gates = []completion.Gate{&pendingDrainGate{out: completion.Outcome{Kind: completion.OutcomePassOriginal}}}
				}
				f, ctx, _, _, _ := contractTurn(t, []aipapi.Event{{Kind: aipapi.EventResponseFinished}}, gates)
				if route != "private" {
					f.attempt.controlCapture, f.attempt.controlOutcome = nil, nil
				}
				f.attempt.toolFinal, f.attempt.toolValidation = nil, nil
				if reconstruct {
					f.pipe.streamUsage = accountingstream.New(&pendingRealCollector{callCount: accountingapp.CountResult{InputTokens: 13, TotalTokens: 13}, outCount: accountingapp.CountResult{OutputTokens: 5, TotalTokens: 18}}, accountingstream.Config{})
				}
				legacy := &pendingObserver{}
				f.attempt.finalStreamObs = &extensions.FinalStreamObservationSession{}
				released := &contractReleaseObserver{}
				released.onObserve = func(ev aipapi.Event) {
					if released.finish != 0 {
						t.Error("release observer finished before delivery")
					}
					if route != "private" && (ev.Kind == aipapi.EventResponseFinished || ev.Kind == aipapi.EventUsageDelta) && legacy.finishes != 1 {
						t.Error("legacy terminal callback moved after release")
					}
				}
				// Both observer kinds share the real attempt-owned terminal session.
				legacyFactory := &pendingStreamObserverFactory{obs: legacy}
				if err := f.attempt.finalStreamObs.Open(ctx, []response.StreamObserverFactory{legacyFactory, &contractObserverFactory{released}}, response.StreamMeta{}, response.Services{}); err != nil {
					t.Fatal(err)
				}
				events, err := f.drain(t)
				if !errors.Is(err, io.EOF) || pendingRealIndexOf(events, aipapi.EventResponseFinished) < 0 || !reflect.DeepEqual(events, released.events) || released.finish != 1 || released.outcome != response.OutcomeSuccessReleased {
					t.Fatalf("err=%v delivered=%v observed=%v finish=%d outcome=%v", err, pendingRealLabels(events), pendingRealLabels(released.events), released.finish, released.outcome)
				}
				if reconstruct && pendingRealIndexOf(events, aipapi.EventUsageDelta) < 0 {
					t.Fatal("reconstructed usage missing")
				}
				if !f.term.acceptedLogicalCompletionObserved() {
					t.Fatal("permitted ordinary finish did not accept logical completion")
				}
				_ = f.stream.Close()
				_ = f.stream.Close()
				if legacy.finishes != 1 || released.finish != 1 {
					t.Fatalf("cleanup legacy=%d released=%d", legacy.finishes, released.finish)
				}
			})
		}
	}
}

func TestBindingRelease_CloseBetweenUsageAndFinishCleansObserver(t *testing.T) {
	for _, private := range []bool{false, true} {
		for _, cancel := range []bool{false, true} {
			t.Run(fmt.Sprintf("private=%v/cancel=%v", private, cancel), func(t *testing.T) {
				f, ctx, _, _, _ := contractTurn(t, []aipapi.Event{{Kind: aipapi.EventResponseFinished}}, nil)
				if !private {
					f.attempt.controlCapture, f.attempt.controlOutcome = nil, nil
				}
				f.attempt.toolFinal, f.attempt.toolValidation = nil, nil
				f.pipe.streamUsage = accountingstream.New(&pendingRealCollector{callCount: accountingapp.CountResult{InputTokens: 13, TotalTokens: 13}, outCount: accountingapp.CountResult{OutputTokens: 5, TotalTokens: 18}}, accountingstream.Config{})
				o := &contractReleaseObserver{}
				f.attempt.finalStreamObs = &extensions.FinalStreamObservationSession{}
				if err := f.attempt.finalStreamObs.Open(ctx, []response.StreamObserverFactory{&contractObserverFactory{o}}, response.StreamMeta{}, response.Services{}); err != nil {
					t.Fatal(err)
				}
				for range 16 {
					ev, err := f.stream.Recv(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					if ev.Kind == aipapi.EventUsageDelta {
						break
					}
					if ev.Kind == aipapi.EventResponseFinished {
						t.Fatal("finish before reconstructed usage")
					}
				}
				if o.finish != 0 {
					t.Fatal("observer finished before actual finish release")
				}
				if cancel {
					cancelled, stop := context.WithCancel(t.Context())
					stop()
					if _, err := f.stream.Recv(cancelled); err == nil {
						t.Fatal("cancelled receive accepted delivery")
					}
				}
				_ = f.stream.Close()
				_ = f.stream.Close()
				if o.finish != 1 || o.outcome == response.OutcomeSuccessReleased {
					t.Fatalf("finish=%d outcome=%v", o.finish, o.outcome)
				}
			})
		}
	}
}

type contractBookkeepingPreserver struct {
	*contractPreserver
	before func(aipapi.Event)
	target aipapi.EventKind
}

func (p *contractBookkeepingPreserver) BeforeResponseRelease(_ context.Context, ev *aipapi.Event, _ compaction.ResponsePreview, _ compaction.PreservationMeta, _ compaction.Services) error {
	p.before(*ev)
	if ev.Kind == p.target {
		*ev = contractEvents()[0]
	}
	return nil
}

func TestBindingRelease_OrdinaryPermissionPrecedesBookkeeping(t *testing.T) {
	for _, route := range []string{"gate-head", "gate-drain", "gate-head-finish", "gate-drain-finish", "ordinary-finish", "reconstructed-finish"} {
		t.Run(route, func(t *testing.T) {
			target := aipapi.EventTextDelta
			if strings.Contains(route, "finish") {
				target = aipapi.EventResponseFinished
			}
			var gates []completion.Gate
			if strings.HasPrefix(route, "gate") {
				events := []aipapi.Event{{Kind: target, Delta: "text"}}
				if strings.Contains(route, "drain") {
					events = append([]aipapi.Event{{Kind: aipapi.EventWarning, WarningCode: "prefix"}}, events...)
				}
				gates = []completion.Gate{&contractReplaceGate{events: events}}
			}
			f, _, _, _, traffic := contractTurn(t, []aipapi.Event{{Kind: aipapi.EventResponseFinished}}, gates)
			f.attempt.controlCapture, f.attempt.controlOutcome = nil, nil
			f.pipe.compaction.detector = &contractDetector{}
			if route == "reconstructed-finish" {
				f.pipe.streamUsage = accountingstream.New(&pendingRealCollector{outCount: accountingapp.CountResult{OutputTokens: 5, TotalTokens: 5}}, accountingstream.Config{})
			}
			checked := false
			f.pipe.compaction.preservers = []compaction.Preserver{&contractBookkeepingPreserver{contractPreserver: &contractPreserver{}, target: target, before: func(ev aipapi.Event) {
				if ev.Kind != target {
					return
				}
				checked = true
				if f.term.committed() || f.attempt.authority.outputCommitted.Load() || f.term.acceptedLogicalCompletionObserved() {
					t.Errorf("before permission committed=%v authority=%v accepted=%v", f.term.committed(), f.attempt.authority.outputCommitted.Load(), f.term.acceptedLogicalCompletionObserved())
				}
			}}}
			delivered, err := f.drain(t)
			if !checked || !errors.Is(err, aipapi.ErrPolicyDenied) || f.term.committed() || f.attempt.authority.outputCommitted.Load() || f.term.acceptedLogicalCompletionObserved() {
				t.Fatalf("checked=%v err=%v committed=%v authority=%v accepted=%v delivered=%v traffic=%d", checked, err, f.term.committed(), f.attempt.authority.outputCommitted.Load(), f.term.acceptedLogicalCompletionObserved(), pendingRealLabels(delivered), traffic.released)
			}
		})
	}
}

func TestBindingRelease_AcceptedOrdinaryDeliveryCommitsBookkeeping(t *testing.T) {
	for _, gate := range []bool{false, true} {
		for _, enrolled := range []bool{false, true} {
			t.Run(fmt.Sprintf("gate=%v/enrolled=%v", gate, enrolled), func(t *testing.T) {
				events := []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: "text"}, {Kind: aipapi.EventResponseFinished}}
				var gates []completion.Gate
				raw := events
				if gate {
					gates = []completion.Gate{&contractReplaceGate{events: events}}
					raw = []aipapi.Event{{Kind: aipapi.EventResponseFinished}}
				}
				f, _, _, _, _ := contractTurn(t, raw, gates)
				f.attempt.controlCapture, f.attempt.controlOutcome = nil, nil
				if !enrolled {
					f.attempt.toolFinal, f.attempt.toolValidation = nil, nil
				}
				f.pipe.compaction.detector = &contractDetector{}
				checked := 0
				f.pipe.compaction.preservers = []compaction.Preserver{&contractBookkeepingPreserver{contractPreserver: &contractPreserver{}, before: func(ev aipapi.Event) {
					checked++
					if f.term.acceptedLogicalCompletionObserved() {
						t.Error("completion accepted before permission")
					}
					if ev.Kind == aipapi.EventTextDelta && (f.term.committed() || f.attempt.authority.outputCommitted.Load()) {
						t.Error("text committed before permission")
					}
					if ev.Kind == aipapi.EventResponseFinished && (!f.term.committed() || !f.attempt.authority.outputCommitted.Load()) {
						t.Error("accepted text did not commit request and attempt")
					}
				}}}
				delivered, err := f.drain(t)
				if !errors.Is(err, io.EOF) || checked != 2 || !reflect.DeepEqual(delivered, events) || !f.term.committed() || !f.attempt.authority.outputCommitted.Load() || !f.term.acceptedLogicalCompletionObserved() {
					t.Fatalf("err=%v checked=%d delivered=%v committed=%v authority=%v accepted=%v", err, checked, pendingRealLabels(delivered), f.term.committed(), f.attempt.authority.outputCommitted.Load(), f.term.acceptedLogicalCompletionObserved())
				}
			})
		}
	}
}

func TestBindingRelease_ComposedDenyHasNoAcceptedEffects(t *testing.T) {
	for _, preflight := range []bool{false, true} {
		t.Run(fmt.Sprint(preflight), func(t *testing.T) {
			f, ctx, _, sink, _ := contractTurn(t, nil, nil)
			first, second := &contractReleasePolicy{}, &contractReleasePolicy{deny: true}
			ctx = f.pipe.withDecisionEvidence(ctx, f.term)
			err := extensions.RunToolReleaseStage(ctx, []toolpolicy.Policy{first, second}, contractEvents()[0], toolpolicy.Meta{Approval: &toolpolicy.Approval{}}, preflight, false)
			if !errors.Is(err, aipapi.ErrPolicyDenied) || first.accepts != 0 || second.accepts != 0 {
				t.Fatalf("err=%v accepted=%d,%d", err, first.accepts, second.accepts)
			}
			denies := 0
			for _, record := range sink.records {
				if record.Outcome == policydecision.OutcomeAllow {
					t.Fatal("composed denial published allow")
				}
				if record.Outcome == policydecision.OutcomeDeny {
					denies++
				}
			}
			if denies != 1 {
				t.Fatalf("denials=%d", denies)
			}
		})
	}
}
