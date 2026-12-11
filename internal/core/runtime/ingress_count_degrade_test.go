package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingobs "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/observability"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	tiktokenlocal "github.com/aiproxer/aiproxer/internal/infra/tokenizers/tiktoken"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type failingLocalCounter struct {
	err error
}

func (c failingLocalCounter) CountText(context.Context, accountingapp.CountTextInput) (accountingapp.CountResult, error) {
	return accountingapp.CountResult{}, c.err
}

func (c failingLocalCounter) CountCall(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
	return accountingapp.CountResult{}, c.err
}

func (c failingLocalCounter) CountOutput(context.Context, accountingapp.CountOutputInput) (accountingapp.CountResult, error) {
	return accountingapp.CountResult{}, c.err
}

type ingressCountTestExecutor struct {
	ex   *Executor
	logs *bytes.Buffer
	obs  *accountingobs.Stats
	rec  *recordingMeter
}

func newIngressCountTestExecutor(t *testing.T, counter accountingapp.LocalCounter) ingressCountTestExecutor {
	t.Helper()
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	obs := accountingobs.NewStats()
	rec := &recordingMeter{}
	ex := TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	ex.Log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ex.TokenAccountingObservability = obs
	ex.MeteringRecorder = rec
	ex.Backends = map[string]execbackend.Backend{
		"openai": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools, aipapi.CapabilityVision, aipapi.CapabilityDocuments),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			},
		},
	}
	ex.ExecutionCompositionPolicy = config.ExecutionCompositionSafe
	ex.AdminCountService = accountingapp.NewService(accountingapp.ServiceConfig{Mode: accountingapp.ModeLocalOnly}, nil, counter)
	return ingressCountTestExecutor{ex: ex, logs: logs, obs: obs, rec: rec}
}

func (h ingressCountTestExecutor) run(call *aipapi.Call) error {
	stream, err := h.ex.Execute(context.Background(), call)
	if err == nil {
		_, err = aipapi.Collect(context.Background(), stream)
	}
	return err
}

func ingressCountTextCall() *aipapi.Call {
	return &aipapi.Call{
		Route: aipapi.RouteIntent{Selector: "openai:gpt-4o-mini"},
		Items: []aipapi.Item{textMessageItem(aipapi.RoleUser, "hi")},
	}
}

// A count that cannot be produced must no longer refuse the request: the
// canonical ingress fact stays without an input token, and the degradation is
// visible as one bounded warn log plus one bounded accounting observation.
func TestExecutorIngressCountFailureServesWithoutInputToken(t *testing.T) {
	t.Parallel()
	const privateDetail = "private-counter-error-detail"
	h := newIngressCountTestExecutor(t, failingLocalCounter{err: errors.New(privateDetail)})
	if err := h.run(ingressCountTextCall()); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	var ingressFacts []metering.Fact
	for _, fact := range h.rec.Facts() {
		if fact.Boundary == metering.BoundaryFrontendIngress {
			ingressFacts = append(ingressFacts, fact)
		}
	}
	if len(ingressFacts) != 1 {
		t.Fatalf("frontend-ingress facts = %d, want 1", len(ingressFacts))
	}
	for _, q := range ingressFacts[0].Quantities {
		if q.Component == metering.ComponentInputToken && q.Present {
			t.Fatalf("unmeasured ingress count must stay absent, got %+v", q)
		}
	}

	logOutput := h.logs.String()
	if !strings.Contains(logOutput, "token_accounting_ingress_count_unavailable") {
		t.Fatalf("degradation log missing; logs=%s", logOutput)
	}
	if !strings.Contains(logOutput, "reason_class="+string(accountingobs.ReasonProviderUnavailable)) {
		t.Fatalf("degradation log must carry the bounded reason class; logs=%s", logOutput)
	}
	if strings.Contains(logOutput, privateDetail) {
		t.Fatal("raw counter error leaked into debug logs")
	}

	snapshot := h.obs.Snapshot()
	if snapshot.UnavailableReasons[accountingobs.ReasonProviderUnavailable] == 0 {
		t.Fatalf("unavailable-reason metric not recorded: %+v", snapshot.UnavailableReasons)
	}
	if snapshot.SourceSelections[accountingobs.SourceLocalTokenizer] == 0 {
		t.Fatalf("token-accounting observation not attributed to the local tokenizer: %+v", snapshot.SourceSelections)
	}
}

// A succeeded count is unchanged: the ingress fact carries the measured value.
func TestExecutorIngressCountSuccessKeepsMeasuredInputToken(t *testing.T) {
	t.Parallel()
	h := newIngressCountTestExecutor(t, localCountCallOnly{fn: func(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
		return accountingapp.CountResult{InputTokens: 17, TotalTokens: 17, TotalTokensPresent: true}, nil
	}})
	if err := h.run(ingressCountTextCall()); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var found bool
	for _, fact := range h.rec.Facts() {
		if fact.Boundary != metering.BoundaryFrontendIngress {
			continue
		}
		for _, q := range fact.Quantities {
			if q.Component == metering.ComponentInputToken && q.Present && q.Value == 17 {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("measured ingress input_token 17 missing from frontend-ingress facts")
	}
	if got := h.obs.Snapshot(); len(got.UnavailableReasons) != 0 {
		t.Fatalf("successful count recorded unavailable reasons: %+v", got.UnavailableReasons)
	}
}

// The local tokenizer cannot count a file_ref part; the request must still be
// served with an unknown input count instead of a refusal.
func TestExecutorIngressUnsupportedFileRefServes(t *testing.T) {
	t.Parallel()
	real, err := tiktokenlocal.NewCounter(tiktokenlocal.Config{DefaultEncoding: "cl100k_base"})
	if err != nil {
		t.Fatal(err)
	}
	h := newIngressCountTestExecutor(t, real)
	call := &aipapi.Call{
		Route: aipapi.RouteIntent{Selector: "openai:gpt-4o-mini"},
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileRef: "file-1", FileMIME: "application/pdf", FileName: "doc.pdf"}},
		}},
	}
	if err := h.run(call); err != nil {
		t.Fatalf("file_ref request must be served: %v", err)
	}
	if !strings.Contains(h.logs.String(), "token_accounting_ingress_count_unavailable") {
		t.Fatalf("unsupported-part degradation not logged; logs=%s", h.logs.String())
	}
}

// `accounting.preflight.mode: required` keeps today's strict refusal, and it
// surfaces a typed, retryable class instead of an opaque internal error.
func TestExecutorRequiredModeRefusesIngressCountUnavailable(t *testing.T) {
	t.Parallel()
	h := newIngressCountTestExecutor(t, failingLocalCounter{err: accountingapp.ErrLocalUnavailable})
	h.ex.Preflight = accountingpreflight.NewChecker(h.ex.AdminCountService, accountingpreflight.Config{
		Enabled: true, Mode: accountingpreflight.ModeStrict,
	})
	err := h.run(ingressCountTextCall())
	if err == nil {
		t.Fatal("required mode must refuse an unmeasurable ingress count")
	}
	if !IsIngressCountUnavailable(err) {
		t.Fatalf("error = %v, want the typed ingress-count-unavailable class", err)
	}
	if got := h.obs.Snapshot().UnavailableReasons[accountingobs.ReasonProviderUnavailable]; got != 1 {
		t.Fatalf("unavailable observations = %d, want 1", got)
	}
	if !strings.Contains(h.logs.String(), "effect=refused") {
		t.Fatalf("strict refusal not logged: %s", h.logs.String())
	}
	if strings.Contains(err.Error(), "Messages[0]") || strings.Contains(err.Error(), "hi") {
		t.Fatalf("typed refusal leaked request content: %v", err)
	}
}

// Advisory preflight (the default) is the degrade posture for ingress counting.
func TestExecutorAdvisoryModeDegradesIngressCount(t *testing.T) {
	t.Parallel()
	h := newIngressCountTestExecutor(t, failingLocalCounter{err: accountingapp.ErrLocalUnavailable})
	h.ex.Preflight = accountingpreflight.NewChecker(h.ex.AdminCountService, accountingpreflight.Config{
		Enabled: true, Mode: accountingpreflight.ModeAdvisory,
	})
	if err := h.run(ingressCountTextCall()); err != nil {
		t.Fatalf("advisory mode must serve: %v", err)
	}
}

func TestExecutorRequiredModeRefusesAttemptCountUnavailable(t *testing.T) {
	t.Parallel()
	h := newIngressCountTestExecutor(t, localCountCallOnly{fn: func(_ context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
		if in.Backend != "" {
			return accountingapp.CountResult{}, context.DeadlineExceeded
		}
		return accountingapp.CountResult{InputTokens: 3}, nil
	}})
	h.ex.Preflight = accountingpreflight.NewChecker(h.ex.AdminCountService, accountingpreflight.Config{
		Enabled: true, Mode: accountingpreflight.ModeStrict,
	})
	if err := h.run(ingressCountTextCall()); !IsIngressCountUnavailable(err) {
		t.Fatalf("attempt error = %v, want typed count refusal", err)
	}
}

// The wall-clock budget expiry is the ordinary large-prompt case: it must be
// served and its reason class must be distinguishable from an unsupported part.
func TestExecutorIngressCountDeadlineDegradesWithDeadlineReason(t *testing.T) {
	t.Parallel()
	h := newIngressCountTestExecutor(t, failingLocalCounter{err: context.DeadlineExceeded})
	h.ex.Preflight = accountingpreflight.NewChecker(h.ex.AdminCountService, accountingpreflight.Config{
		Enabled: true, Mode: accountingpreflight.ModeAdvisory,
	})
	if err := h.run(ingressCountTextCall()); err != nil {
		t.Fatalf("deadline-expired ingress count must be served: %v", err)
	}
	if !strings.Contains(h.logs.String(), "reason_class=deadline_exceeded") {
		t.Fatalf("expected deadline_exceeded reason class; logs=%s", h.logs.String())
	}
	if got := h.obs.Snapshot(); got.UnavailableReasons[accountingobs.ReasonDeadlineExceeded] != 1 {
		t.Fatalf("deadline observation = %+v, want one deadline_exceeded", got.UnavailableReasons)
	}
}

// The unsupported-part class must be visible as its own reason, so an operator
// can tell attachments apart from a slow tokenizer.
func TestExecutorIngressUnsupportedPartReasonClass(t *testing.T) {
	t.Parallel()
	h := newIngressCountTestExecutor(t, failingLocalCounter{err: fmt.Errorf("%w: Items[0].Content[0] contains unsupported file_ref part for local call counting", accountingapp.ErrLocalUnavailable)})
	if err := h.run(ingressCountTextCall()); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(h.logs.String(), "reason_class=unsupported_model") {
		t.Fatalf("expected unsupported_model reason class; logs=%s", h.logs.String())
	}
}

func TestUnreservedUsagePreservesInputPresenceWithUnknownIngress(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		event        aipapi.Event
		inputPresent bool
		usagePresent bool
	}{
		{
			name: "output-only explicit",
			event: aipapi.Event{
				Kind:          aipapi.EventUsageDelta,
				OutputTokens:  4,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true},
			},
			usagePresent: true,
		},
		{
			name: "output-only legacy", event: aipapi.Event{Kind: aipapi.EventUsageDelta, OutputTokens: 4},
			usagePresent: true,
		},
		{
			name: "measured input zero",
			event: aipapi.Event{
				Kind:          aipapi.EventUsageDelta,
				OutputTokens:  4,
				UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true},
			},
			inputPresent: true, usagePresent: true,
		},
		{name: "no event"},
		{name: "empty usage shell", event: emptyOperatorUsageShell(), usagePresent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			call := *ingressCountTextCall()
			call.ID = "unknown-input"
			ctx, holder, err := captureFrontendIngressBeforeSubmit(t.Context(), call, scope.PrincipalScopeView{}, TestExecutor().now())
			if err != nil {
				t.Fatal(err)
			}
			rec := &recordingAuthorityService{}
			state := attemptAuthorityState{
				admissionInput:  usagelimit.AdmissionInput{PreflightUsage: usagelimit.PreflightUsage{InputTokensUnavailable: true}},
				admissionResult: usagelimit.AdmissionResult{UnreservedRuleIDs: []string{"input"}},
			}
			lifecycle := newAuthorityLifecycle(rec, nil, state, authorityCandidate())
			ev := applyFrontendIngressInput(holder, mergeUsageEvents([]aipapi.Event{tt.event}))
			lifecycle.ApplyAdvisoryUsage(ctx, ev)
			got := rec.lastApplyUsage()
			input, inputPresent := got.Usage.AmountForUnit(usagelimit.AmountUnitInputTokens)
			total, totalPresent := got.Usage.AmountForUnit(usagelimit.AmountUnitTotalTokens)
			if got.UsagePresent != tt.usagePresent || inputPresent != tt.inputPresent || input.Value != 0 ||
				totalPresent != tt.inputPresent || (totalPresent && total.Value != 4) {
				t.Fatalf("usage present=%t, input=(%v,%t), total=(%v,%t)", got.UsagePresent, input, inputPresent, total, totalPresent)
			}
			if tt.event.OutputTokens > 0 {
				if output, ok := got.Usage.AmountForUnit(usagelimit.AmountUnitOutputTokens); !ok || output.Value != 4 {
					t.Fatalf("observed output lost: (%v,%t)", output, ok)
				}
				fact, ok := TestExecutor().emitFrontendEgressMeteringFact(ctx, call.ID, ev)
				if !ok || quantityComponentPresent(fact.Quantities, metering.ComponentInputToken) != tt.inputPresent {
					t.Fatalf("unexpected frontend egress evidence: %+v, emitted=%t", fact.Quantities, ok)
				}
			}
		})
	}
}

// A count the checker marked unavailable must not become a routing size: 0+1
// would read as a measured one-token request.
func TestRequestSizeEstimateSkipsUnavailableCount(t *testing.T) {
	t.Parallel()
	ex := TestExecutor()
	ex.Preflight = accountingpreflight.NewChecker(localCountCallOnly{fn: func(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
		return accountingapp.CountResult{InputTokens: -1}, nil
	}}, accountingpreflight.Config{Enabled: true, Mode: accountingpreflight.ModeAdvisory})
	call := aipapi.Call{ID: "req-size"}
	est := ex.requestSizeEstimateForRouting(context.Background(), &routing.Selector{
		Alternatives: []routing.FailoverAlt{{Primary: &routing.Primary{
			Backend: "openai", Model: "gpt-4o-mini",
			Size: routing.RequestSizeConstraint{MaxContextTokens: new(int64(100))},
		}}},
	}, call)
	if est.Basis == "token_accounting_preflight" {
		t.Fatalf("unavailable count used as a request size: %+v", est)
	}
}

// An explicitly disabled preflight checker is "no count", not a zero-token
// count: the attempt stage must not record a present zero ingress input.
func TestBackendIngressQuantitiesForDisabledPreflightHaveNoInput(t *testing.T) {
	t.Parallel()
	checker := accountingpreflight.NewChecker(localCountCallOnly{fn: func(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
		t.Fatal("disabled checker must not count")
		return accountingapp.CountResult{}, nil
	}}, accountingpreflight.Config{Enabled: false})
	decision := checker.Check(context.Background(), accountingpreflight.Input{CallID: "req-off"})
	if !decision.CountUnavailable {
		t.Fatalf("disabled preflight decision = %+v, want CountUnavailable", decision)
	}
	for _, q := range backendIngressQuantitiesForDecision(decision) {
		if q.Component == metering.ComponentInputToken && q.Present {
			t.Fatalf("disabled preflight fabricated input: %+v", q)
		}
	}
}
