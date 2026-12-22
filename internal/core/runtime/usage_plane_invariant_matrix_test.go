package runtime

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingstream "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/streamusage"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Orthogonal usage-plane invariant matrix. One row per axis combination so a
// future route or fault is a new row, not a new bespoke test.
//
// Axis 1 (finalize seam, TestUsagePlaneInvariantMatrix_FinalizeSeam):
// authoritative provider evidence takes the fast path without consulting
// the counter (one row); absent provider evidence x counter health
// {healthy, CountCall fails, CountOutput fails} exercises reconstruction.
// Laws: (A) the authority snapshot carries provider counters iff
// authoritative provider evidence is present; (B) the wire return carries
// provider counters iff present, else the local reconstruction — full when
// the counter is healthy, partial input-only (presence bits clearing
// output/total) when only CountOutput fails, per the streamusage
// reconstructor's pinned partial contract — else (CountCall fails, nothing
// known) ok=false with an empty event; (C) lastCustomerUsage never carries
// provider counters, provider-reported source at any authority, or provider
// metadata (the one retained provider-sourced exception is authoritative
// provider-count-api ingress input, pinned by
// TestUsagePlaneInvariantMatrix_ProviderCountAPIPartialInputRetained) — an
// empty shell when provider evidence is present or CountCall fails, the
// local reconstruction (full or partial as in B) when absent.
//
// Axis 2 (pending route, TestUsagePlaneInvariantMatrix_PendingRoute):
// provider {absent, omitPubProviderUsage()} x collector {healthy,
// CountCall fails} through the real pending publication drain. Laws: the
// provider emission appears exactly once on the provider plane iff present;
// the customer emission appears exactly once iff preparation produced
// usage and never carries provider counters (healthy = the local
// preview/reconstruction, failing with usageOK = a zero shell). When
// finalize returns ok=false (absent provider + empty reconstruction) no
// customer entry is invented, per
// TestPendingReal_absentPreparationDoesNotInventCustomerUsage.
//
// The ingress axis is deliberately omitted: finalizeTokenAccounting never
// reads a metering holder (frontend-ingress input is applied only by
// resolveCustomerUsageForTerminal/previewCustomerUsage from
// request.metering, which the rs finalize fixture does not wire), and the
// holder seam it could exercise is already pinned by
// TestSettleRequestAuthority_SkipsCustomerReconstructionWithoutFrontendEgress.
//
// All expected counters below are hard-coded literals chosen independently
// of the production formulas: provider evidence reports 100/50/150 while
// the fixture counter reports 7/3/10, so any plane carrying the wrong
// plane's quantity fails by value, not by recomputation.

const (
	usagePlaneMatrixProviderInput  = 100
	usagePlaneMatrixProviderOutput = 50
	usagePlaneMatrixProviderTotal  = 150
	usagePlaneMatrixLocalInput     = 7
	usagePlaneMatrixLocalOutput    = 3
	usagePlaneMatrixLocalTotal     = 10
)

var errUsagePlaneMatrixCount = errors.New("usage plane matrix count unavailable")

// usagePlaneMatrixCounter is the Axis-1 local counter: healthy, or failing
// exactly the configured counting call.
type usagePlaneMatrixCounter struct {
	callErr   error
	outputErr error
}

func (c *usagePlaneMatrixCounter) CountCall(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
	if c.callErr != nil {
		return accountingapp.CountResult{}, c.callErr
	}
	meta := aipapi.UsageAccountingMetadata{
		Plane: aipapi.UsagePlaneClientVisible, Source: aipapi.UsageSourceLocalTokenizer, Authority: aipapi.UsageAuthorityEstimated,
	}
	return accountingapp.CountResult{InputTokens: usagePlaneMatrixLocalInput, TotalTokens: usagePlaneMatrixLocalInput, Accounting: meta}, nil
}

func (c *usagePlaneMatrixCounter) CountOutput(context.Context, accountingapp.CountOutputInput) (accountingapp.CountResult, error) {
	if c.outputErr != nil {
		return accountingapp.CountResult{}, c.outputErr
	}
	meta := aipapi.UsageAccountingMetadata{
		Plane: aipapi.UsagePlaneClientVisible, Source: aipapi.UsageSourceLocalTokenizer, Authority: aipapi.UsageAuthorityEstimated,
	}
	return accountingapp.CountResult{OutputTokens: usagePlaneMatrixLocalOutput, TotalTokens: usagePlaneMatrixLocalOutput, Accounting: meta}, nil
}

// usagePlaneCountAPICounter mirrors the Anthropic provider token counter:
// CountCall returns an authoritative provider-count-api result, CountOutput
// is unsupported.
type usagePlaneCountAPICounter struct{}

func (usagePlaneCountAPICounter) CountCall(context.Context, accountingapp.CountCallInput) (accountingapp.CountResult, error) {
	return accountingapp.CountResult{
		InputTokens:        usagePlaneMatrixLocalInput,
		TotalTokens:        usagePlaneMatrixLocalInput,
		TotalTokensPresent: true,
		Accounting: aipapi.UsageAccountingMetadata{
			Plane:     aipapi.UsagePlaneProviderBillable,
			Source:    aipapi.UsageSourceProviderCountAPI,
			Authority: aipapi.UsageAuthorityAuthoritative,
			Tokenizer: aipapi.TokenizerRef{Type: "provider_count_api", Source: "anthropic", ModelUsed: "gpt-test"},
		},
	}, nil
}

func (usagePlaneCountAPICounter) CountOutput(context.Context, accountingapp.CountOutputInput) (accountingapp.CountResult, error) {
	return accountingapp.CountResult{}, errUsagePlaneMatrixCount
}

func assertUsagePlaneMatrixCounters(t *testing.T, label string, ev aipapi.Event, in, out, total int) {
	t.Helper()
	if ev.InputTokens != in || ev.OutputTokens != out || ev.TotalTokens != total {
		t.Errorf("%s counters = %d/%d/%d, want %d/%d/%d (event=%+v)", label, ev.InputTokens, ev.OutputTokens, ev.TotalTokens, in, out, total, ev)
	}
}

// assertUsagePlaneMatrixNoProviderLeak is the shared law-C / law-A-negative
// check: the canonical customer-plane monitor plus the matrix's hard-coded
// provider counters.
func assertUsagePlaneMatrixNoProviderLeak(t *testing.T, label string, ev aipapi.Event) {
	t.Helper()
	assertRuntimeCustomerPlaneClean(t, ev)
	if ev.InputTokens == usagePlaneMatrixProviderInput || ev.OutputTokens == usagePlaneMatrixProviderOutput || ev.TotalTokens == usagePlaneMatrixProviderTotal {
		t.Errorf("%s carries provider counters %d/%d/%d: %+v", label, ev.InputTokens, ev.OutputTokens, ev.TotalTokens, ev)
	}
	for _, scope := range ev.UsageScopes {
		if scope.InputTokens == usagePlaneMatrixProviderInput || scope.OutputTokens == usagePlaneMatrixProviderOutput || scope.TotalTokens == usagePlaneMatrixProviderTotal {
			t.Errorf("%s scope carries provider counters: %+v", label, scope)
		}
	}
}

func assertUsagePlaneMatrixCustomerLocal(t *testing.T, ev aipapi.Event) {
	t.Helper()
	if ev.Kind != aipapi.EventUsageDelta {
		t.Errorf("customer usage kind = %q, want %q (event=%+v)", ev.Kind, aipapi.EventUsageDelta, ev)
	}
	assertUsagePlaneMatrixCounters(t, "lastCustomerUsage", ev, usagePlaneMatrixLocalInput, usagePlaneMatrixLocalOutput, usagePlaneMatrixLocalTotal)
	assertUsagePlaneMatrixNoProviderLeak(t, "lastCustomerUsage", ev)
	if len(ev.UsageScopes) != 1 {
		t.Errorf("customer usage scopes = %d, want the single local scope: %+v", len(ev.UsageScopes), ev)
		return
	}
	scope := ev.UsageScopes[0]
	if scope.InputTokens != usagePlaneMatrixLocalInput || scope.OutputTokens != usagePlaneMatrixLocalOutput || scope.TotalTokens != usagePlaneMatrixLocalTotal {
		t.Errorf("customer scope counters = %d/%d/%d, want local %d/%d/%d", scope.InputTokens, scope.OutputTokens, scope.TotalTokens,
			usagePlaneMatrixLocalInput, usagePlaneMatrixLocalOutput, usagePlaneMatrixLocalTotal)
	}
}

func TestUsagePlaneInvariantMatrix_FinalizeSeam(t *testing.T) {
	t.Parallel()

	cells := []struct {
		name       string
		provider   bool
		callFail   bool
		outputFail bool
		wantWire   string // "provider", "local", "partial", or "empty"
		wantCustom string // "shell", "local", or "partial"
	}{
		{"provider_present/healthy", true, false, false, "provider", "shell"},
		{"provider_absent/healthy", false, false, false, "local", "local"},
		{"provider_absent/count_call_fails", false, true, false, "empty", "shell"},
		{"provider_absent/count_output_fails", false, false, true, "partial", "partial"},
	}
	for _, tc := range cells {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			counter := &usagePlaneMatrixCounter{}
			if tc.callFail {
				counter.callErr = errUsagePlaneMatrixCount
			}
			if tc.outputFail {
				counter.outputErr = errUsagePlaneMatrixCount
			}
			auth := &recordingAuthorityService{
				admitResult: testReserveInputDecision("reservation-usage-plane-matrix", 7),
			}
			ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
			ex.StreamUsage = accountingstream.New(counter)

			provider := aipapi.Event{}
			var seen []aipapi.Event
			if tc.provider {
				provider = omitPubProviderUsage()
				seen = []aipapi.Event{provider}
			}
			rs := &retryRecvStream{
				terminal: newTurnTerminal(),
				facts: testRecvTurnFacts(recvTurnFacts{
					baseline: aipapi.Call{ID: "request-usage-plane-matrix", Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}},
				}),
				attempt:          testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), testAuthorityLifecycle(ex, testAuthorityStateForDecision(auth.admitResult), authorityCandidate())),
				responsePipeline: &responsePipeline{seenEvents: seen},
			}
			bindTestRuntimeOwners(rs, ex)

			wire, ok, err := rs.terminal.finalizeTokenAccounting(context.Background(), rs.attempt.snapshot(), aipapi.Event{Kind: aipapi.EventResponseFinished}, rs.facts.terminalFacts(), rs.responsePipeline)
			if err != nil {
				t.Fatalf("finalizeTokenAccounting: %v", err)
			}
			authority := rs.responsePipeline.lastAuthorityUsageSnapshot()
			customer := rs.responsePipeline.lastCustomerUsageSnapshot()

			// Law A: authority carries provider counters iff present.
			if tc.provider {
				assertUsagePlaneMatrixCounters(t, "authority snapshot", authority, usagePlaneMatrixProviderInput, usagePlaneMatrixProviderOutput, usagePlaneMatrixProviderTotal)
				if len(authority.UsageScopes) != 1 {
					t.Errorf("authority scopes = %d, want 1 provider scope: %+v", len(authority.UsageScopes), authority)
				} else if authority.UsageScopes[0].Accounting != provider.Accounting {
					t.Errorf("authority scope accounting = %+v, want provider accounting %+v", authority.UsageScopes[0].Accounting, provider.Accounting)
				}
			} else {
				assertUsagePlaneMatrixNoProviderLeak(t, "authority snapshot", authority)
			}

			// Law B: wire carries provider iff present, else local iff
			// healthy, else ok=false/empty.
			switch tc.wantWire {
			case "provider":
				if !ok {
					t.Errorf("wire ok = false, want provider counters (wire=%+v)", wire)
				}
				assertUsagePlaneMatrixCounters(t, "wire return", wire, usagePlaneMatrixProviderInput, usagePlaneMatrixProviderOutput, usagePlaneMatrixProviderTotal)
			case "local":
				if !ok {
					t.Errorf("wire ok = false, want local counters (wire=%+v)", wire)
				}
				assertUsagePlaneMatrixCounters(t, "wire return", wire, usagePlaneMatrixLocalInput, usagePlaneMatrixLocalOutput, usagePlaneMatrixLocalTotal)
				assertUsagePlaneMatrixNoProviderLeak(t, "wire return", wire)
			case "partial":
				// CountCall succeeded, CountOutput failed: the reconstructor's
				// pinned partial contract propagates an input-only local
				// usage with output/total presence cleared.
				if !ok {
					t.Errorf("wire ok = false, want partial local counters (wire=%+v)", wire)
				}
				assertUsagePlaneMatrixCounters(t, "wire return", wire, usagePlaneMatrixLocalInput, 0, usagePlaneMatrixLocalInput)
				assertUsagePlaneMatrixNoProviderLeak(t, "wire return", wire)
				if !wire.UsagePresence.InputTokens || wire.UsagePresence.OutputTokens || wire.UsagePresence.TotalTokens {
					t.Errorf("wire presence = %+v, want input-only partial", wire.UsagePresence)
				}
			case "empty":
				if ok || wire.Kind != "" {
					t.Errorf("wire ok=%v kind=%q counters=%d/%d/%d, want ok=false with an empty event", ok, wire.Kind, wire.InputTokens, wire.OutputTokens, wire.TotalTokens)
				}
			}

			// Law C: customer usage never carries provider evidence.
			assertUsagePlaneMatrixNoProviderLeak(t, "lastCustomerUsage", customer)
			switch tc.wantCustom {
			case "shell":
				assertEmptyCustomerShell(t, customer)
			case "partial":
				assertUsagePlaneMatrixCounters(t, "lastCustomerUsage", customer, usagePlaneMatrixLocalInput, 0, usagePlaneMatrixLocalInput)
				if !customer.UsagePresence.InputTokens || customer.UsagePresence.OutputTokens || customer.UsagePresence.TotalTokens {
					t.Errorf("customer presence = %+v, want input-only partial", customer.UsagePresence)
				}
				if len(customer.UsageScopes) != 1 || customer.UsageScopes[0].InputTokens != usagePlaneMatrixLocalInput || customer.UsageScopes[0].OutputTokens != 0 {
					t.Errorf("customer partial scope = %+v, want single input-only local scope", customer.UsageScopes)
				}
			default:
				assertUsagePlaneMatrixCustomerLocal(t, customer)
			}
		})
	}
}

func TestUsagePlaneInvariantMatrix_PendingRoute(t *testing.T) {
	t.Parallel()

	cells := []struct {
		name     string
		provider bool
		failing  bool
		wantCust string // "local", "shell", or "none"
	}{
		{"provider_absent/healthy", false, false, "local"},
		{"provider_absent/collector_fails", false, true, "none"},
		{"provider_present/healthy", true, false, "local"},
		{"provider_present/collector_fails", true, true, "shell"},
	}
	for _, tc := range cells {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			probe := &pendingLifetimeUsageProbe{}
			collector := &pendingRealCollector{
				callCount: accountingapp.CountResult{InputTokens: usagePlaneMatrixLocalInput, TotalTokens: usagePlaneMatrixLocalInput},
				outCount:  accountingapp.CountResult{OutputTokens: usagePlaneMatrixLocalOutput, TotalTokens: usagePlaneMatrixLocalOutput},
			}
			if tc.failing {
				collector.callErr = errUsagePlaneMatrixCount
			}
			events := []aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventMessageStarted},
			}
			if tc.provider {
				events = append(events, omitPubProviderUsage())
			}
			events = append(events, aipapi.Event{Kind: aipapi.EventResponseFinished})
			fixture := newPendingRealStream(t, pendingRealOptions{collector: collector, usageObserver: probe, events: events})

			released, drainErr := fixture.drain(t)
			if !errors.Is(drainErr, io.EOF) {
				t.Fatalf("drain err = %v, want EOF (released=%v)", drainErr, pendingRealLabels(released))
			}
			if pendingRealIndexOf(released, aipapi.EventResponseFinished) < 0 {
				t.Fatalf("accepted finish must be released (released=%v)", pendingRealLabels(released))
			}

			providerEmissions, customerEmissions := 0, 0
			for _, ev := range probe.seen() {
				if ev.Plane == aipapi.UsagePlaneProviderBillable {
					providerEmissions++
					if ev.InputTokens != usagePlaneMatrixProviderInput || ev.OutputTokens != usagePlaneMatrixProviderOutput || ev.TotalTokens != usagePlaneMatrixProviderTotal {
						t.Errorf("provider emission counters = %d/%d/%d, want %d/%d/%d", ev.InputTokens, ev.OutputTokens, ev.TotalTokens,
							usagePlaneMatrixProviderInput, usagePlaneMatrixProviderOutput, usagePlaneMatrixProviderTotal)
					}
					continue
				}
				customerEmissions++
				// The customer emission must never carry provider response
				// evidence in any cell: provider-reported counters, source, or
				// authoritative accounting other than provider-count-api
				// ingress counts.
				if ev.InputTokens == usagePlaneMatrixProviderInput || ev.OutputTokens == usagePlaneMatrixProviderOutput || ev.TotalTokens == usagePlaneMatrixProviderTotal ||
					ev.Source == aipapi.UsageSourceProviderReported ||
					(ev.Authority == aipapi.UsageAuthorityAuthoritative && ev.Source != aipapi.UsageSourceProviderCountAPI) {
					t.Errorf("customer emission carries provider evidence: %+v", ev)
				}
				switch tc.wantCust {
				case "local":
					if ev.InputTokens != usagePlaneMatrixLocalInput || ev.OutputTokens != usagePlaneMatrixLocalOutput {
						t.Errorf("customer emission counters = %d/%d, want local %d/%d (emission=%+v)", ev.InputTokens, ev.OutputTokens,
							usagePlaneMatrixLocalInput, usagePlaneMatrixLocalOutput, ev)
					}
				case "shell":
					if ev.InputTokens != 0 || ev.OutputTokens != 0 || ev.TotalTokens != 0 {
						t.Errorf("customer emission counters = %d/%d/%d, want zero shell (emission=%+v)", ev.InputTokens, ev.OutputTokens, ev.TotalTokens, ev)
					}
				case "none":
					t.Errorf("customer emission present, want none invented when preparation produced no usage (emission=%+v)", ev)
				}
			}
			wantProvider := 0
			if tc.provider {
				wantProvider = 1
			}
			if providerEmissions != wantProvider {
				t.Errorf("provider emissions = %d, want %d (seen=%+v)", providerEmissions, wantProvider, probe.seen())
			}
			wantCustomer := 1
			if tc.wantCust == "none" {
				wantCustomer = 0
			}
			if customerEmissions != wantCustomer {
				t.Errorf("customer emissions = %d, want %d (seen=%+v)", customerEmissions, wantCustomer, probe.seen())
			}
		})
	}
}

// TestUsagePlaneInvariantMatrix_ProviderCountAPIPartialInputRetained pins the
// provider-counter variant of the provider_absent/count_output_fails cell:
// the reconstructor forces the authoritative provider-count-api input count
// onto the client-visible plane, and the customer plane must retain that
// ingress evidence (input-only partial) instead of dropping it to the shell.
func TestUsagePlaneInvariantMatrix_ProviderCountAPIPartialInputRetained(t *testing.T) {
	t.Parallel()

	auth := &recordingAuthorityService{
		admitResult: testReserveInputDecision("reservation-usage-plane-count-api", 7),
	}
	ex, _, aLegID := newAuthorityRuntimeTestExecutor(t, auth)
	ex.StreamUsage = accountingstream.New(usagePlaneCountAPICounter{})

	rs := &retryRecvStream{
		terminal: newTurnTerminal(),
		facts: testRecvTurnFacts(recvTurnFacts{
			baseline: aipapi.Call{ID: "request-usage-plane-count-api", Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions}},
		}),
		attempt:          testAttemptSlot(b2bua.BLegRecord{BLegID: aLegID, Seq: 1}, authorityCandidate(), testAuthorityLifecycle(ex, testAuthorityStateForDecision(auth.admitResult), authorityCandidate())),
		responsePipeline: &responsePipeline{},
	}
	bindTestRuntimeOwners(rs, ex)

	wire, ok, err := rs.terminal.finalizeTokenAccounting(context.Background(), rs.attempt.snapshot(), aipapi.Event{Kind: aipapi.EventResponseFinished}, rs.facts.terminalFacts(), rs.responsePipeline)
	if err != nil {
		t.Fatalf("finalizeTokenAccounting: %v", err)
	}
	if !ok {
		t.Fatalf("wire ok = false, want partial provider-count-api input (wire=%+v)", wire)
	}
	assertUsagePlaneMatrixCounters(t, "wire return", wire, usagePlaneMatrixLocalInput, 0, usagePlaneMatrixLocalInput)

	customer := rs.responsePipeline.lastCustomerUsageSnapshot()
	assertUsagePlaneMatrixCounters(t, "lastCustomerUsage", customer, usagePlaneMatrixLocalInput, 0, usagePlaneMatrixLocalInput)
	if !customer.UsagePresence.InputTokens || customer.UsagePresence.OutputTokens || customer.UsagePresence.TotalTokens {
		t.Errorf("customer presence = %+v, want input-only partial", customer.UsagePresence)
	}
	if len(customer.UsageScopes) != 1 || customer.UsageScopes[0].Accounting.Source != aipapi.UsageSourceProviderCountAPI {
		t.Errorf("customer scope = %+v, want single provider-count-api retained scope", customer.UsageScopes)
	}
	assertRuntimeCustomerPlaneClean(t, customer)
}
