package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func testAttemptSlot(bleg b2bua.BLegRecord, cand routing.AttemptCandidate, authority authorityLifecycle, accounting ...attemptAccountingTracker) attemptSlot {
	in := attemptSessionInput{
		bleg:           bleg,
		cand:           cand,
		authority:      authority,
		finalStreamObs: &extensions.FinalStreamObservationSession{},
	}
	if len(accounting) > 0 {
		in.accounting = accounting[0]
	}
	return attemptSlot{current: newAttemptSession(in)}
}

// testAttemptSession installs a complete default fixture for direct retry-stream
// tests. Production assembly and replacement install complete sessions before
// exposing a stream, so production code never creates a partial attempt.
func testAttemptSession(s *retryRecvStream) *attemptSession {
	if s == nil {
		return nil
	}
	if s.terminal == nil {
		s.terminal = newTurnTerminal()
	}
	if attempt := s.attempt.snapshot(); attempt != nil {
		return attempt
	}
	attempt := newAttemptSession(attemptSessionInput{})
	testInstallSlot(&s.attempt, attempt)
	return attempt
}

// installTestTurnTerminal is the explicit fixture constructor for direct
// retryRecvStream tests. Production assembly always installs this owner before
// exposure; tests must do so before any concurrent Recv/Close or terminal use.
func installTestTurnTerminal(s *retryRecvStream) {
	if s != nil && s.terminal == nil {
		s.terminal = newTurnTerminal()
	}
}

// bindTestRuntimeOwners composes the concrete response and terminal owners
// for a direct fixture. The executor is used only as a construction source;
// neither owner retains the broad object.
func bindTestRuntimeOwners(s *retryRecvStream, e *Executor) {
	if s == nil || e == nil {
		return
	}
	installTestTurnTerminal(s)
	if s.terminal != nil {
		s.terminal.supportsContinuation = supportsContinuationForCall(s.facts.baseline)
	}
	deps := newResponsePipelineForExecutor(e)
	if s.responsePipeline != nil {
		deps.customer = s.responsePipeline.customer
		deps.seenEvents = s.responsePipeline.seenEvents
		deps.visibleText = s.responsePipeline.visibleText
		deps.gateBuf = s.responsePipeline.gateBuf
		deps.gateDrain = s.responsePipeline.gateDrain
		deps.gateLive = s.responsePipeline.gateLive
		deps.recoverDrain = s.responsePipeline.recoverDrain
		if s.responsePipeline.toolClass.byCallID != nil {
			deps.toolClass.byCallID = make(map[string]toolEventClassification)
			s.responsePipeline.toolClass.mu.Lock()
			maps.Copy(deps.toolClass.byCallID, s.responsePipeline.toolClass.byCallID)
			s.responsePipeline.toolClass.mu.Unlock()
		}
		deps.committedTools = s.responsePipeline.committedTools
		deps.recordingOutcome = s.responsePipeline.recordingOutcome
		deps.lastAuthorityUsage = s.responsePipeline.lastAuthorityUsage
		deps.lastCustomerUsage = s.responsePipeline.lastCustomerUsage
		deps.terminalSnapshot = s.responsePipeline.terminalSnapshot
		deps.customerUsageFn = s.responsePipeline.customerUsageFn
		if s.responsePipeline.bus != nil {
			deps.bus = s.responsePipeline.bus
		}
	}
	s.responsePipeline = deps
	bindTurnTerminalRuntime(s.terminal, e)
	if attempt := s.attempt.snapshot(); attempt != nil {
		attempt.recordAttemptLoggedFn = e.recordAttemptLogged
		attempt.emitBackendEgressFn = e.emitBackendEgressMeteringFact
		attempt.appendBillingLegFn = func(ctx context.Context, bleg b2bua.BLegRecord, primary routing.Primary, started, finished time.Time, outcome usageevidence.LegOutcome) {
			e.appendIndependentTerminalLeg(ctx, s.facts.billingCallState, s.facts.aLegID, bleg, primary, started, finished, outcome)
		}
		attempt.now = e.now
		attempt.aScope = s.terminal.aLegScope()
		attempt.billingEnabled = e.billingEnabled
		attempt.operatorRateRef = e.operatorRateRef
		attempt.billingWorkload = e.billingWorkloadIdentity
		attempt.observeBillingLeg = e.observeBillingLeg
		attempt.appendBillingLeg = e.appendIndependentCallLeg
		attempt.finalizeBilling = e.callFinalizeBilling
	}
	if s.recovery != nil {
		s.recovery.bindOpener(e, s.responsePipeline.bus, s.terminal.aLegScope())
	}
}

func testStoreInner(s *retryRecvStream, inner aipapi.ManagedEventStream) {
	testAttemptSession(s).storeInner(inner)
}

type task51SingleEventStream struct {
	event aipapi.Event
	done  bool
}

type task51ErrorStream struct{ err error }

func (s *task51ErrorStream) Recv(context.Context) (aipapi.Event, error) { return aipapi.Event{}, s.err }

func (s *task51ErrorStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{}
}
func (s *task51ErrorStream) Close() error { return nil }

func (s *task51SingleEventStream) Recv(context.Context) (aipapi.Event, error) {
	if s.done {
		return aipapi.Event{}, io.EOF
	}
	s.done = true
	return s.event, nil
}

func (s *task51SingleEventStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{}
}
func (s *task51SingleEventStream) Close() error { return nil }

func testRecvOne(ctx context.Context, s *retryRecvStream, ev aipapi.Event) (aipapi.Event, error) {
	testStoreInner(s, &task51SingleEventStream{event: ev})
	return s.Recv(ctx)
}

func testRecvEOF(ctx context.Context, s *retryRecvStream) (aipapi.Event, error) {
	testStoreInner(s, &task51ErrorStream{err: io.EOF})
	return s.Recv(ctx)
}

func testRecvError(ctx context.Context, s *retryRecvStream, err error) (aipapi.Event, error) {
	testStoreInner(s, &task51ErrorStream{err: err})
	return s.Recv(ctx)
}

type exposureAdmissionFunc func(context.Context, BillingExposureAdmissionInput) (billingport.CallExposure, error)

func (f exposureAdmissionFunc) Admit(ctx context.Context, in BillingExposureAdmissionInput) (billingport.CallExposure, error) {
	return f(ctx, in)
}

type creditGateFunc func(context.Context, string) error

func (f creditGateFunc) Check(ctx context.Context, accountID string) error {
	return f(ctx, accountID)
}

func testBillingIdentity() BillingIdentity {
	return BillingIdentity{
		AccountID: func(context.Context, aipapi.Call) string { return "acct" },
		CustomerPricingRef: func(context.Context, aipapi.Call) usageevidence.VersionRef {
			return usageevidence.VersionRef{ID: "pricing:test", Version: "1"}
		},
		ChargePolicyRef: func(context.Context, aipapi.Call) usageevidence.VersionRef {
			return usageevidence.VersionRef{ID: "policy:test", Version: "1"}
		},
		OperatorRateRef: func(context.Context, string, string) usageevidence.VersionRef {
			return usageevidence.VersionRef{ID: "operator:test", Version: "1"}
		},
	}
}

// runtimeItemsFromMessages mirrors the item expansion entry normalization
// performs for a legacy Messages fixture: assistant PartJSON parts become
// tool-call items, tool-result parts split into tool-result items (raw,
// blob, and custom outputs preserved), and every other part becomes a
// content part. Each source message's expansion is envelope-stamped, and
// expansions whose tool results lack a unique preceding call are marked
// ToolCorrelationUnavailable, exactly as normalization marks them.
func runtimeItemsFromMessages(msgs []aipapi.Message) []aipapi.Item {
	var items []aipapi.Item
	seq := 0
	nextID := func(prefix string) string {
		id := fmt.Sprintf("%s-%d", prefix, seq)
		seq++
		return id
	}
	seenCalls := make(map[string]int)
	appendToolResult := func(p aipapi.Part) bool {
		result := &aipapi.ToolResultItem{CallID: p.ToolCallID, Name: p.ToolName}
		if p.CustomTool {
			result.CustomOutput = append(json.RawMessage(nil), p.Content...)
			result.CustomOutputBlob = p.ContentBlob
			result.ProviderItemID = p.ProviderToolItemID
		} else if p.TextLen() > 0 {
			result.Output, result.OutputBlob = p.Text, p.TextBlob
		} else if p.ContentBlob != nil {
			result.OutputBlob = p.ContentBlob
			result.RawOutput = true
		} else {
			result.Output = string(p.Content)
			result.RawOutput = p.Content != nil
		}
		items = append(items, aipapi.Item{
			Kind: aipapi.ItemKindToolResult, ID: nextID("tool-result"),
			Status: aipapi.ItemStatusCompleted, ToolResult: result,
		})
		return seenCalls[result.CallID] != 1
	}
	appendMessageItem := func(role aipapi.Role, parts []aipapi.Part) {
		items = append(items, aipapi.Item{
			Kind:    aipapi.ItemKindMessage,
			ID:      nextID("msg"),
			Status:  aipapi.ItemStatusCompleted,
			Role:    role,
			Content: runtimePartsToContentParts(parts),
		})
	}
	appendSplitMessage := func(role aipapi.Role, parts []aipapi.Part) bool {
		var unavailable bool
		var msgParts []aipapi.Part
		flush := func() {
			if len(msgParts) == 0 {
				return
			}
			appendMessageItem(role, msgParts)
			msgParts = nil
		}
		for _, p := range parts {
			if p.Kind != aipapi.PartToolResult {
				msgParts = append(msgParts, p)
				continue
			}
			flush()
			unavailable = appendToolResult(p) || unavailable
		}
		flush()
		return unavailable
	}
	for _, msg := range msgs {
		start := len(items)
		groupUnavailable := false
		switch msg.Role {
		case aipapi.RoleTool:
			for _, p := range msg.Parts {
				if p.Kind == aipapi.PartToolResult {
					groupUnavailable = appendToolResult(p) || groupUnavailable
				}
			}
		case aipapi.RoleUser:
			groupUnavailable = appendSplitMessage(msg.Role, msg.Parts) || groupUnavailable
		case aipapi.RoleAssistant:
			var msgParts []aipapi.Part
			flush := func() {
				if len(msgParts) == 0 {
					return
				}
				appendMessageItem(aipapi.RoleAssistant, msgParts)
				msgParts = nil
			}
			for _, p := range msg.Parts {
				switch p.Kind {
				case aipapi.PartJSON:
					flush()
					arguments := string(p.Content)
					var customArgumentJSON string
					if p.CustomTool {
						var decoded string
						_ = json.Unmarshal(p.Content, &decoded)
						arguments = decoded
						customArgumentJSON = string(p.Content)
					}
					items = append(items, aipapi.Item{
						Kind:   aipapi.ItemKindToolCall,
						ID:     nextID("tool-call"),
						Status: aipapi.ItemStatusCompleted,
						ToolCall: &aipapi.ToolCallItem{
							CallID:             p.ToolCallID,
							Name:               p.ToolName,
							Arguments:          arguments,
							CustomArgumentJSON: customArgumentJSON,
							CustomTool:         p.CustomTool,
							ProviderItemID:     p.ProviderToolItemID,
						},
					})
					if seenCalls[p.ToolCallID] != 0 {
						groupUnavailable = true
					}
					seenCalls[p.ToolCallID]++
				case aipapi.PartToolResult:
					flush()
					groupUnavailable = appendToolResult(p) || groupUnavailable
				default:
					msgParts = append(msgParts, p)
				}
			}
			flush()
		default:
			groupUnavailable = appendSplitMessage(msg.Role, msg.Parts) || groupUnavailable
		}
		aipapi.SetMessageEnvelopes(items[start:], msg, aipapi.MessageOriginMessages)
		if groupUnavailable {
			for j := start; j < len(items); j++ {
				items[j].MessageEnvelope.ToolCorrelationUnavailable = true
			}
		}
	}
	return items
}

func runtimePartsToContentParts(parts []aipapi.Part) []aipapi.ContentPart {
	out := make([]aipapi.ContentPart, 0, len(parts))
	for _, p := range parts {
		switch p.Kind {
		case aipapi.PartText:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: p.Text, TextBlob: p.TextBlob})
		case aipapi.PartRefusal:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, Refusal: p.Text, RefusalBlob: p.TextBlob, ChatRefusalContent: p.ChatRefusalContent})
		case aipapi.PartImageRef:
			var ann *aipapi.AnnotationPart
			if len(p.Content) > 0 {
				ann = &aipapi.AnnotationPart{Type: "image_detail", Data: p.Content}
			}
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: p.ImageRef, ImageMIME: p.ImageMIME, Annotation: ann})
		case aipapi.PartFileRef:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: p.FileRef, FileMIME: p.FileMIME, FileName: p.FileName})
		case aipapi.PartReasoning:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: p.Reasoning})
		case aipapi.PartToolResult:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: p.Text, TextBlob: p.TextBlob})
		case aipapi.PartJSON:
			var ann *aipapi.AnnotationPart
			if len(p.Content) > 0 {
				ann = &aipapi.AnnotationPart{Type: "json_content", Data: p.Content}
			}
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: string(p.Content), Annotation: ann})
		default:
			if p.Text != "" {
				out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: p.Text})
			}
		}
	}
	return out
}

func runtimeAppendEnvelopedItems(items []aipapi.Item, msgs ...aipapi.Message) []aipapi.Item {
	extra := runtimeItemsFromMessages(msgs)
	for i := range extra {
		extra[i].ID = fmt.Sprintf("%s-next-%d", extra[i].ID, len(items)+i)
	}
	return append(items, extra...)
}

func runtimeEnvelopedItems(msgs ...aipapi.Message) []aipapi.Item {
	return runtimeItemsFromMessages(msgs)
}

func testRecvTurnFacts(f recvTurnFacts) recvTurnFacts {
	if f.billingCallState == nil {
		f.billingCallState = newBillingCallState(f.billingCallID)
	}
	if len(f.ingressCall.Items) == 0 {
		if len(f.baseline.Items) > 0 {
			f.ingressCall = aipapi.CloneCall(f.baseline)
		}
	}
	return f
}

func withTestRecvFacts(s *retryRecvStream, update func(recvTurnFacts) recvTurnFacts) *retryRecvStream {
	if s == nil {
		return nil
	}
	// Test callers invoke this while constructing a stream, before any lock or
	// terminal state is used. Keep the original stream identity so this helper
	// does not copy mutex-bearing retryRecvStream state.
	s.facts = update(testRecvTurnFacts(s.facts))
	return s
}

// stampStreamIdentity wires the concrete response and terminal owners for a
// direct fixture. The optional executor is only a construction source; it is
// never retained by retryRecvStream or either owner.
func stampStreamIdentity(s *retryRecvStream, executors ...*Executor) *retryRecvStream {
	if s == nil {
		return nil
	}
	if len(executors) > 0 && executors[0] != nil {
		bindTestRuntimeOwners(s, executors[0])
	} else {
		installTestTurnTerminal(s)
	}
	return withTestRecvFacts(s, func(f recvTurnFacts) recvTurnFacts {
		f.billingAccountID = "acct"
		f.billingCustomerPricing = usageevidence.VersionRef{ID: "pricing:test", Version: "1"}
		f.billingChargePolicy = usageevidence.VersionRef{ID: "policy:test", Version: "1"}
		f.billingIdentityStamped = true
		return f
	})
}
