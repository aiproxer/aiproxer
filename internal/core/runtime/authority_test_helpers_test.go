package runtime

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/interleavedstate"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingledger "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/ledger"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

const (
	testAttemptAuthorityProviderID = "test-attempt-authority"
	testRequestAuthorityProviderID = "test-request-authority"
)

// testAttemptAuthority is the scripting interface implemented by runtime test
// fixtures that need scripted attempt admission, settlement, or release outcomes.
type testAttemptAuthority interface {
	Admit(context.Context, authority.AttemptAdmission) (authority.Decision, error)
	Settle(context.Context, authority.AttemptSettlement) (authority.Settlement, error)
	Release(context.Context, authority.AttemptRelease) error
}

// testRequestAuthority is the request-stage counterpart implemented by the
// shared recording fixture.
type testRequestAuthority interface {
	AdmitRequest(context.Context, authority.RequestAdmission) (authority.Decision, error)
	SettleRequest(context.Context, authority.RequestSettlement) (authority.Settlement, error)
	ReleaseRequest(context.Context, authority.RequestRelease) error
}

// testAttemptAuthorityProvider adapts the scripting fixtures to the generic
// AttemptProvider contract so runtime behavior tests exercise the coordinator.
type testAttemptAuthorityProvider struct {
	svc testAttemptAuthority
}

func (p *testAttemptAuthorityProvider) AdmitAttempt(ctx context.Context, in authority.AttemptAdmission) (authority.Decision, error) {
	d, err := p.svc.Admit(ctx, in)
	return testStampDecision(d, testAttemptAuthorityProviderID, authority.StageAttemptAdmit), err
}

func (p *testAttemptAuthorityProvider) SettleAttempt(ctx context.Context, in authority.AttemptSettlement) (authority.Settlement, error) {
	return p.svc.Settle(ctx, in)
}

func (p *testAttemptAuthorityProvider) ReleaseAttempt(ctx context.Context, in authority.AttemptRelease) error {
	return p.svc.Release(ctx, in)
}

type testRequestAuthorityProvider struct {
	svc testRequestAuthority
}

func (p *testRequestAuthorityProvider) AdmitRequest(ctx context.Context, in authority.RequestAdmission) (authority.Decision, error) {
	d, err := p.svc.AdmitRequest(ctx, in)
	return testStampDecision(d, testRequestAuthorityProviderID, authority.StageRequestAdmit), err
}

func (p *testRequestAuthorityProvider) SettleRequest(ctx context.Context, in authority.RequestSettlement) (authority.Settlement, error) {
	return p.svc.SettleRequest(ctx, in)
}

func (p *testRequestAuthorityProvider) ReleaseRequest(ctx context.Context, in authority.RequestRelease) error {
	return p.svc.ReleaseRequest(ctx, in)
}

func testStampDecision(d authority.Decision, providerID string, stage authority.Stage) authority.Decision {
	if strings.TrimSpace(d.ProviderID) == "" {
		d.ProviderID = providerID
	}
	if d.Stage == "" {
		d.Stage = stage
	}
	if d.Kind == "" {
		d.Kind = authority.DecisionDeny
	}
	return d
}

func testRequestReleaseReservationID(r authority.RequestRelease) string {
	if len(r.Handles) > 0 {
		return strings.TrimSpace(r.Handles[0])
	}
	return strings.TrimSpace(r.CompensationHandle)
}

func testStateReservationID(state attemptAuthorityState) string {
	stack := state.stack
	handles := stack.Handles()
	if len(handles) > 0 {
		return handles[0]
	}
	return ""
}

func testSettlementReservationID(s authority.AttemptSettlement) string {
	if len(s.Reservations) > 0 && strings.TrimSpace(s.Reservations[0].Handle) != "" {
		return strings.TrimSpace(s.Reservations[0].Handle)
	}
	if len(s.Handles) > 0 {
		return strings.TrimSpace(s.Handles[0])
	}
	return ""
}

func testReleaseReservationID(r authority.AttemptRelease) string {
	if len(r.Handles) > 0 {
		return strings.TrimSpace(r.Handles[0])
	}
	return strings.TrimSpace(r.CompensationHandle)
}

func testSettlementFinalQuantity(s authority.AttemptSettlement) metering.Quantity {
	for _, fact := range s.Facts {
		for _, q := range fact.Quantities {
			if q.Present {
				return q
			}
		}
	}
	return metering.Quantity{}
}

func authorityInputAmount(v int64) metering.Quantity {
	return metering.Quantity{Component: metering.ComponentInputToken, Unit: metering.UnitToken, Value: v, Present: true}
}

func testReserveDecision(handle string, amount metering.Quantity) authority.Decision {
	return authority.Decision{
		Kind: authority.DecisionAllow,
		Reservations: []authority.Reservation{{
			Handle:   handle,
			Kind:     authority.ReservationQuota,
			Quantity: &amount,
		}},
		CompensationHandle: handle,
	}
}

func testReserveInputDecision(handle string, value int64) authority.Decision {
	return testReserveDecision(handle, authorityInputAmount(value))
}

func testReserveRequestDecision(handle string) authority.Decision {
	return testReserveDecision(handle, metering.Quantity{
		Component: metering.ComponentRequest, Unit: metering.UnitCount, Value: 1, Present: true,
	})
}

func testReserveRuleDecision(handle, ruleID string, value int64) authority.Decision {
	amount := authorityInputAmount(value)
	return authority.Decision{
		Kind: authority.DecisionAllow,
		Reservations: []authority.Reservation{{
			Handle:   handle,
			Kind:     authority.ReservationQuota,
			RuleID:   ruleID,
			Quantity: &amount,
		}},
		CompensationHandle: handle,
	}
}

func testAllowDecision() authority.Decision {
	return authority.Decision{Kind: authority.DecisionAllow}
}

func testDenyDecision(details *aipapi.LimitDenialDetails) authority.Decision {
	return authority.Decision{
		Kind:     authority.DecisionDeny,
		Evidence: authority.SafeEvidence{LimitDenial: details},
	}
}

func testDenyReasonDecision(reason string, details *aipapi.LimitDenialDetails) authority.Decision {
	if details == nil {
		switch reason {
		case "rate_limited":
			details = &aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonRate}
		case "quota_exceeded":
			details = &aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota}
		}
	}
	return testDenyDecision(details)
}

// attachPhase6Coordinators mirrors the legacy test wiring by attaching a
// request coordinator over the scripted authority fixture already installed on
// the executor's attempt coordinator.
func attachPhase6Coordinators(ex *Executor) {
	if ex == nil || ex.AttemptCoordinator == nil {
		return
	}
	svc := testAttemptSvcFromExecutor(ex)
	reqSvc, ok := svc.(testRequestAuthority)
	if !ok {
		return
	}
	provider := &testRequestAuthorityProvider{svc: reqSvc}
	ex.RequestCoordinator = &authoritycoord.RequestCoordinator{
		Concurrency: ex.ConcurrencyProvider,
		Slots: []authoritycoord.RequestSlot{{
			ID:       testRequestAuthorityProviderID,
			Class:    authoritycoord.PriorityQuotaBudgetRate,
			Provider: provider,
			Strength: authority.StrengthRequired,
		}},
	}
}

func testAttemptSvcFromExecutor(ex *Executor) testAttemptAuthority {
	if ex == nil || ex.AttemptCoordinator == nil {
		return nil
	}
	for _, slot := range ex.AttemptCoordinator.Slots {
		if provider, ok := slot.Provider.(*testAttemptAuthorityProvider); ok {
			return provider.svc
		}
	}
	return nil
}

func installTestAttemptAuthority(ex *Executor, authoritySvc testAttemptAuthority) {
	if ex == nil {
		return
	}
	ex.AttemptCoordinator = nil
	if authoritySvc == nil {
		return
	}
	provider := &testAttemptAuthorityProvider{svc: authoritySvc}
	ex.AttemptCoordinator = &authoritycoord.AttemptCoordinator{Slots: []authoritycoord.AttemptSlot{{
		ID:       testAttemptAuthorityProviderID,
		Class:    authoritycoord.AttemptPriorityHardSpend,
		Provider: provider,
		Strength: authority.StrengthRequired,
	}}}
}

// authorityAdmissionCountFunc is an adapter that lets a plain function satisfy the
// tokenaccounting preflight CountCall interface used by authority admission denial tests.
type authorityAdmissionCountFunc func(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error)

func (f authorityAdmissionCountFunc) CountCall(ctx context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
	return f(ctx, in)
}

// newAuthorityRuntimeTestExecutorWithStore builds an Executor wired to a b2bua
// MemoryStore, a single "backend-1" backend with the supplied open counter, and
// the supplied authority service. Returns the executor, store, backend counter,
// and the allocated A-leg ID.
func newAuthorityRuntimeTestExecutorWithStore(t *testing.T, authority testAttemptAuthority) (*Executor, *b2bua.MemoryStore, *authorityOpenCounter, string) {
	t.Helper()

	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatalf("new memory store: %v", err)
	}
	leg, err := store.CreateALeg(context.Background(), "authority-test")
	if err != nil {
		t.Fatalf("create a-leg: %v", err)
	}
	backend := &authorityOpenCounter{}
	ex := TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Backends = map[string]execbackend.Backend{
		"backend-1": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			TransportCaps: aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
				Operation: aipapi.OperationOpenAIChatCompletions,
				Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming},
			}),
			EnforcesMaxOutputTokens: true,
			Open:                    backend.open,
		},
	}
	installTestAttemptAuthority(ex, authority)
	return ex, store, backend, leg.ALegID
}

func TestRuntimeFixtureHelpers_DefaultToItemAuthority(t *testing.T) {
	for name, call := range map[string]aipapi.Call{
		"authority":       orderedAuthorityOpenRequest(t, "a-leg", &attemptBudget{max: 3}).reqFacts.baseline,
		"cache admission": cacheControlAdmissionCall(t),
		"backend ingress": inlineAttemptCall("hi"),
	} {
		t.Run(name, func(t *testing.T) {
			if !call.HasItemAuthority() || len(call.Instructions) != 0 {
				t.Fatalf("ordinary fixture must use only ordered authority: %+v", call)
			}
			if len(call.Items) != 1 || call.Items[0].Kind != aipapi.ItemKindMessage || call.Items[0].Role != aipapi.RoleUser || len(call.Items[0].Content) != 1 || call.Items[0].Content[0].Text == "" {
				t.Fatalf("fixture lost its user text: %+v", call.Items)
			}
		})
	}
}

// authorityOpenRequest builds the standard openNextRequest used by admission
// denial tests that exercise evaluateAndOpenCandidate directly.
// It populates typed requestFacts explicitly; no context fallback is used.
func authorityOpenRequest(t *testing.T, aLegID string, budget *attemptBudget) openNextRequest {
	t.Helper()
	return orderedAuthorityOpenRequest(t, aLegID, budget)
}

func orderedAuthorityOpenRequest(t *testing.T, aLegID string, budget *attemptBudget) openNextRequest {
	t.Helper()
	return authorityOpenRequestWithHistory(t, aLegID, budget, aipapi.Call{Items: []aipapi.Item{textMessageItem(aipapi.RoleUser, "hi")}})
}

func authorityOpenRequestWithHistory(t *testing.T, aLegID string, budget *attemptBudget, baseline aipapi.Call) openNextRequest {
	t.Helper()
	baseline.ID = "request-1"
	baseline.Route = aipapi.RouteIntent{Selector: "backend-1:model-1"}
	baseline.Invocation = aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: aipapi.DeliveryModeStreaming}
	failures := budget.getFailures()
	progress := &recoveryController{
		budget:   budget,
		excluded: map[string]struct{}{},
		failures: failures,
	}
	budget.failures = failures
	return openNextRequest{
		reqFacts: requestFacts{
			recvTurnFacts: recvTurnFacts{
				traceID:          "trace-1",
				aLegID:           aLegID,
				baseline:         baseline,
				recvViews:        execctx.Views{},
				recvViewsOK:      false,
				billingCallID:    usageevidence.BillingCallID("bc_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
				billingCallState: newBillingCallState(usageevidence.BillingCallID("bc_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")),
			},
			bus: hooks.New(hooks.Config{}),
		},
		routeFacts: routeFacts{
			sel: &routing.Selector{},
			rng: routing.NewSeededRng(1),
		},
		progress:    progress,
		mode:        openModeInitial,
		interleaved: interleavedstate.State{},
	}
}

// newAuthorityRuntimeTestExecutor is the lightweight variant that drops the b2bua
// store from the return tuple. Used by tests that only need the executor and
// backend counter (admission, settlement, release paths that don't need the
// b2bua B-leg state machine).
func newAuthorityRuntimeTestExecutor(t *testing.T, authority testAttemptAuthority) (*Executor, *authorityOpenCounter, string) {
	t.Helper()

	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatalf("new memory store: %v", err)
	}
	leg, err := store.CreateALeg(context.Background(), "authority-test")
	if err != nil {
		t.Fatalf("create a-leg: %v", err)
	}
	backend := &authorityOpenCounter{}
	ex := TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{})
	ex.Backends = map[string]execbackend.Backend{
		"backend-1": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			TransportCaps: aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
				Operation: aipapi.OperationOpenAIChatCompletions,
				Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming},
			}),
			EnforcesMaxOutputTokens: true,
			Open:                    backend.open,
		},
	}
	installTestAttemptAuthority(ex, authority)
	return ex, backend, leg.ALegID
}

// openAuthorityCandidate runs a single authority-aware evaluateAndOpenCandidate call
// for the standard "backend-1:model-1" candidate.
func openAuthorityCandidate(t *testing.T, ex *Executor, aLegID string) (openedAttempt, error) {
	t.Helper()
	budget := &attemptBudget{max: 10}
	req := orderedAuthorityOpenRequest(t, aLegID, budget)
	plan := candidatePlan{
		cand: authorityCandidate(),
	}
	return ex.evaluateAndOpenCandidate(context.Background(), req, plan)
}

// authorityCandidate returns the standard "backend-1:model-1" attempt candidate
// used by most authority tests.
func authorityCandidate() routing.AttemptCandidate {
	return routing.AttemptCandidate{
		Primary: routing.Primary{Backend: "backend-1", Model: "model-1"},
		Key:     "backend-1:model-1",
	}
}

// testAuthorityLifecycle builds an authorityLifecycle owner over the supplied
// executor's authority service, the supplied reservation state, and candidate. It is
// the test-side analog of newAuthorityLifecycle used at retryRecvStream construction
// sites, so leak/settlement/release tests can pre-stage reservation state on a stream
// literal without repeating the owner wiring. The candidate only feeds debug log
// attributes, so passing the stream's cand keeps log correlation consistent.
func testAuthorityLifecycle(ex *Executor, state attemptAuthorityState, cand routing.AttemptCandidate) authorityLifecycle {
	state = ensureTestAuthorityState(ex, state)
	return ex.newAttemptAuthorityLifecycle(state, cand)
}

func testAuthorityCorrelation() controlplane.Correlation {
	return controlplane.Correlation{
		TraceID:    "trace-1",
		RequestID:  "request-1",
		ALegID:     "a-leg-1",
		BLegID:     "bleg-1",
		AttemptSeq: 1,
		BackendID:  "backend-1",
		Model:      "model-1",
	}
}

func testAuthorityStateWithReservation(handle string, amount int64) attemptAuthorityState {
	quantity := authorityInputAmount(amount)
	state := attemptAuthorityState{
		correlation: testAuthorityCorrelation(),
		reserved:    true,
	}
	state.stack.Push(authoritycoord.StackEntry{
		Handle: handle,
		Reservation: authority.Reservation{
			Handle:   handle,
			Kind:     authority.ReservationQuota,
			Quantity: &quantity,
		},
	})
	return state
}

func testAuthorityStateReserved() attemptAuthorityState {
	return attemptAuthorityState{correlation: testAuthorityCorrelation(), reserved: true}
}

func testDecisionWithHandle(d authority.Decision, handle string) authority.Decision {
	if len(d.Reservations) == 0 {
		return d
	}
	out := d
	out.Reservations = append([]authority.Reservation(nil), d.Reservations...)
	out.Reservations[0].Handle = handle
	out.CompensationHandle = handle
	return out
}

func testAuthorityStateForDecision(d authority.Decision) attemptAuthorityState {
	state := attemptAuthorityState{correlation: testAuthorityCorrelation()}
	for _, r := range d.Reservations {
		handle := strings.TrimSpace(r.Handle)
		if handle == "" {
			continue
		}
		res := r
		state.stack.Push(authoritycoord.StackEntry{Handle: handle, Reservation: res})
		state.reserved = true
	}
	return state
}

func ensureTestAuthorityState(ex *Executor, state attemptAuthorityState) attemptAuthorityState {
	if ex == nil || ex.AttemptCoordinator == nil || state.viaCoordinator {
		return state
	}
	entries := state.stack.Entries()
	if len(entries) == 0 {
		return state
	}
	providerID := testAttemptAuthorityProviderID
	if len(ex.AttemptCoordinator.Slots) > 0 && strings.TrimSpace(ex.AttemptCoordinator.Slots[0].ID) != "" {
		providerID = strings.TrimSpace(ex.AttemptCoordinator.Slots[0].ID)
	}
	var provider authority.AttemptProvider
	for _, slot := range ex.AttemptCoordinator.Slots {
		if strings.TrimSpace(slot.ID) == providerID {
			provider = slot.Provider
			break
		}
	}
	requestID := strings.TrimSpace(state.correlation.RequestID)
	attemptID := strings.TrimSpace(state.correlation.BLegID)
	var rebuilt authoritycoord.CompensationStack
	for _, entry := range entries {
		handle := strings.TrimSpace(entry.Handle)
		if handle == "" {
			handle = strings.TrimSpace(entry.Reservation.Handle)
		}
		if strings.TrimSpace(entry.ProviderID) == "" {
			entry.ProviderID = providerID
		}
		if strings.TrimSpace(entry.Handle) == "" {
			entry.Handle = handle
		}
		if entry.Compensate == nil && provider != nil {
			handleCopy := handle
			entry.Compensate = func(cctx context.Context) error {
				return provider.ReleaseAttempt(cctx, authority.AttemptRelease{
					RequestID: requestID, AttemptID: attemptID, BLegID: attemptID,
					Handles: []string{handleCopy}, CompensationHandle: handleCopy,
				})
			}
		}
		rebuilt.Push(entry)
	}
	state.stack = rebuilt
	state.viaCoordinator = true
	if state.requestID == "" {
		state.requestID = requestID
	}
	if state.attemptID == "" {
		state.attemptID = attemptID
	}
	if state.bLegID == "" {
		state.bLegID = attemptID
	}
	return state
}

// authorityOpenCounter counts backend Open invocations and optionally routes
// through a caller-supplied openFn for stream-content overrides.
type authorityOpenCounter struct {
	openCalls atomic.Int64
	openFn    func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error)
}

func (c *authorityOpenCounter) open(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
	c.openCalls.Add(1)
	if c.openFn != nil {
		return c.openFn(ctx, call, cand)
	}
	return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseFinished}}), nil
}

// recordingAuthorityService is a fully programmable test provider used to
// script attempt/request admit, settle, and release outcomes and inspect the
// most recent inputs.
type recordingAuthorityService struct {
	admitMu            sync.Mutex
	admitAttemptInputs []authority.AttemptAdmission
	admitRequestInputs []authority.RequestAdmission
	settleMu           sync.Mutex
	settleInputsV      []authority.AttemptSettlement
	requestSettleMu    sync.Mutex
	requestSettleV     []authority.RequestSettlement
	releaseMu          sync.Mutex
	releaseInputsV     []authority.AttemptRelease
	requestReleaseMu   sync.Mutex
	requestReleaseV    []authority.RequestRelease
	admitCalls         atomic.Int64
	settleCalls        atomic.Int64
	releaseCalls       atomic.Int64

	admitResult        authority.Decision
	requestAdmitResult authority.Decision
	admitErr           error
	admitFn            func(authority.AttemptAdmission) (authority.Decision, error)
	settleErr          error
	releaseErr         error

	lastAdmitInput          atomic.Value
	lastRequestAdmit        atomic.Value
	lastSettleInput         atomic.Value
	lastRequestReleaseInput atomic.Value
	lastReleaseInput        atomic.Value
}

func (s *recordingAuthorityService) Admit(_ context.Context, in authority.AttemptAdmission) (authority.Decision, error) {
	s.admitCalls.Add(1)
	s.admitMu.Lock()
	s.admitAttemptInputs = append(s.admitAttemptInputs, in)
	s.admitMu.Unlock()
	s.lastAdmitInput.Store(in)
	if s.admitFn != nil {
		return s.admitFn(in)
	}
	return s.admitResult, s.admitErr
}

func (s *recordingAuthorityService) AdmitRequest(_ context.Context, in authority.RequestAdmission) (authority.Decision, error) {
	s.admitCalls.Add(1)
	s.admitMu.Lock()
	s.admitRequestInputs = append(s.admitRequestInputs, in)
	s.admitMu.Unlock()
	s.lastRequestAdmit.Store(in)
	d := s.requestAdmitResult
	if d.Kind == "" {
		d = s.admitResult
	}
	return d, s.admitErr
}

func (s *recordingAuthorityService) Settle(_ context.Context, in authority.AttemptSettlement) (authority.Settlement, error) {
	s.settleCalls.Add(1)
	s.settleMu.Lock()
	s.settleInputsV = append(s.settleInputsV, in)
	s.settleMu.Unlock()
	s.lastSettleInput.Store(in)
	if s.settleErr != nil {
		return authority.Settlement{}, s.settleErr
	}
	return authority.OwnedFinalSettlement(in.Handles), nil
}

func (s *recordingAuthorityService) SettleRequest(_ context.Context, in authority.RequestSettlement) (authority.Settlement, error) {
	s.settleCalls.Add(1)
	s.requestSettleMu.Lock()
	s.requestSettleV = append(s.requestSettleV, in)
	s.requestSettleMu.Unlock()
	if s.settleErr != nil {
		return authority.Settlement{}, s.settleErr
	}
	return authority.OwnedFinalSettlement(in.Handles), nil
}

func (s *recordingAuthorityService) Release(_ context.Context, in authority.AttemptRelease) error {
	s.releaseCalls.Add(1)
	s.releaseMu.Lock()
	s.releaseInputsV = append(s.releaseInputsV, in)
	s.releaseMu.Unlock()
	s.lastReleaseInput.Store(in)
	return s.releaseErr
}

func (s *recordingAuthorityService) ReleaseRequest(_ context.Context, in authority.RequestRelease) error {
	s.releaseCalls.Add(1)
	s.requestReleaseMu.Lock()
	s.requestReleaseV = append(s.requestReleaseV, in)
	s.requestReleaseMu.Unlock()
	s.lastRequestReleaseInput.Store(in)
	return s.releaseErr
}

func (s *recordingAuthorityService) lastAdmit() authority.AttemptAdmission {
	if v := s.lastAdmitInput.Load(); v != nil {
		if in, ok := v.(authority.AttemptAdmission); ok {
			return in
		}
	}
	return authority.AttemptAdmission{}
}

func (s *recordingAuthorityService) admitInputs() []authority.AttemptAdmission {
	s.admitMu.Lock()
	defer s.admitMu.Unlock()
	out := make([]authority.AttemptAdmission, len(s.admitAttemptInputs))
	copy(out, s.admitAttemptInputs)
	return out
}

func (s *recordingAuthorityService) lastSettle() authority.AttemptSettlement {
	if v := s.lastSettleInput.Load(); v != nil {
		if in, ok := v.(authority.AttemptSettlement); ok {
			return in
		}
	}
	return authority.AttemptSettlement{}
}

func (s *recordingAuthorityService) settleInputs() []authority.AttemptSettlement {
	s.settleMu.Lock()
	defer s.settleMu.Unlock()
	out := make([]authority.AttemptSettlement, len(s.settleInputsV))
	copy(out, s.settleInputsV)
	return out
}

func (s *recordingAuthorityService) lastRelease() authority.AttemptRelease {
	if v := s.lastReleaseInput.Load(); v != nil {
		if in, ok := v.(authority.AttemptRelease); ok {
			return in
		}
	}
	return authority.AttemptRelease{}
}

func (s *recordingAuthorityService) releaseInputs() []authority.AttemptRelease {
	s.releaseMu.Lock()
	defer s.releaseMu.Unlock()
	out := make([]authority.AttemptRelease, len(s.releaseInputsV))
	copy(out, s.releaseInputsV)
	return out
}

func (s *recordingAuthorityService) lastRequestRelease() authority.RequestRelease {
	if v := s.lastRequestReleaseInput.Load(); v != nil {
		if in, ok := v.(authority.RequestRelease); ok {
			return in
		}
	}
	return authority.RequestRelease{}
}

// stubStreamCounter is a deterministic stream-usage counter used by settlement
// tests that need to assert on reconstructed usage.
type stubStreamCounter struct {
	call   accountingapp.CountResult
	output accountingapp.CountResult
}

func (c *stubStreamCounter) CountCall(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
	return c.call, nil
}

func (c *stubStreamCounter) CountOutput(context.Context, accountingapp.CountOutputInput) (accountingapp.CountResult, error) {
	return c.output, nil
}

// failingLedger is a ledger stub that always returns the supplied error,
// used by ledger-failure settlement tests.
type failingLedger struct{ err error }

func (l failingLedger) Record(context.Context, accountingledger.Record) error { return l.err }

// estimateThenFailAuthority succeeds on retries after failing the first admit
// with the configured error, modelling a strict authority store returning a
// reservation conflict when its live reservation window is full.
type estimateThenFailAuthority struct {
	estimateResult authority.Decision
	realErr        error
	admitCalls     atomic.Int64
	realFailed     atomic.Bool
}

func (s *estimateThenFailAuthority) Admit(_ context.Context, _ authority.AttemptAdmission) (authority.Decision, error) {
	s.admitCalls.Add(1)
	if !s.realFailed.Swap(true) {
		return authority.Decision{}, s.realErr
	}
	return s.estimateResult, nil
}

func (s *estimateThenFailAuthority) Settle(_ context.Context, in authority.AttemptSettlement) (authority.Settlement, error) {
	return authority.OwnedFinalSettlement(in.Handles), nil
}

func (s *estimateThenFailAuthority) Release(context.Context, authority.AttemptRelease) error {
	return nil
}
