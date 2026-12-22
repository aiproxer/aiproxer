package systemonecompat

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

var successAccounting = aipapi.UsageAccountingMetadata{
	Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported,
	Authority: aipapi.UsageAuthorityAuthoritative, DedupeKey: "systemone.usage:stream",
}

func TestAccountingContract_SuccessReportedUsageIsProviderBillableAuthoritative(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name            string
		usageJSON       string
		wantInput       int
		wantInputOn     bool
		wantOutput      int
		wantOutputOn    bool
		wantCostNano    int64
		wantCostPresent bool
	}{
		{
			name: "input output and cost", usageJSON: `{"input_tokens":11,"output_tokens":7,"cost":0.0000015}`,
			wantInput: 11, wantInputOn: true, wantOutput: 7, wantOutputOn: true, wantCostNano: 1500, wantCostPresent: true,
		},
		{
			name: "cost only", usageJSON: `{"cost":0.000001}`,
			wantCostNano: 1000, wantCostPresent: true,
		},
		{
			name: "tokens only", usageJSON: `{"input_tokens":3,"output_tokens":2}`,
			wantInput: 3, wantInputOn: true, wantOutput: 2, wantOutputOn: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			response := strings.Replace(wireResponse, `"usage":{"input_tokens":0,"cost":0.000001}`, `"usage":`+tc.usageJSON, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, response)
			}))
			defer srv.Close()
			events, err := evaluateWire(t.Context(), srv.Client(), srv.URL, "", "jev", wireDecision(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(events) != 4 {
				t.Fatalf("events = %+v", events)
			}
			usage := events[2]
			if usage.Kind != aipapi.EventUsageDelta || usage.InputTokens != tc.wantInput || usage.UsagePresence.InputTokens != tc.wantInputOn ||
				usage.OutputTokens != tc.wantOutput || usage.UsagePresence.OutputTokens != tc.wantOutputOn ||
				usage.CostPresent != tc.wantCostPresent || usage.CostNanoUnits != tc.wantCostNano {
				t.Fatalf("usage = %+v", usage)
			}
			if usage.Accounting != successAccounting {
				t.Fatalf("usage accounting = %+v, want %+v", usage.Accounting, successAccounting)
			}
		})
	}
}

func TestAccountingContract_FailureUsageHasDistinctFailedAttemptIdentity(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"usage":{"input_tokens":3,"output_tokens":0,"cost":0.0000005}}`)
	}))
	defer srv.Close()
	events, err := evaluateWire(t.Context(), srv.Client(), srv.URL, "", "jev", wireDecision(), nil)
	if len(events) != 0 || err == nil {
		t.Fatalf("failure must release no events: events=%v err=%v", events, err)
	}
	httpErr, ok := errors.AsType[*wireHTTPError](err)
	if !ok || httpErr.status != http.StatusTooManyRequests {
		t.Fatalf("cause = %T %v, want wireHTTPError 429", err, err)
	}
	failure, ok := errors.AsType[*failureUsageError](err)
	if !ok {
		t.Fatalf("cause = %T %v, want failureUsageError carrying usage", err, err)
	}
	usage := failure.usage
	if usage.Kind != aipapi.EventUsageDelta || usage.InputTokens != 3 || !usage.UsagePresence.InputTokens ||
		usage.OutputTokens != 0 || !usage.UsagePresence.OutputTokens || !usage.CostPresent || usage.CostNanoUnits != 500 {
		t.Fatalf("failure usage = %+v", usage)
	}
	want := aipapi.UsageAccountingMetadata{
		Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported,
		Authority: aipapi.UsageAuthorityAuthoritative, DedupeKey: "systemone:failed-attempt-usage",
	}
	if usage.Accounting != want {
		t.Fatalf("failure accounting = %+v, want %+v (never the success key %q)", usage.Accounting, want, successAccounting.DedupeKey)
	}
}

func TestAccountingContract_FailureStreamSidebandNeverUsesSuccessDedupeKey(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"usage":{"input_tokens":3,"output_tokens":0,"cost":0.0000005}}`)
	}))
	defer srv.Close()
	be, err := BuildCompatible("decision", backendNode(t, srv.URL), srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	stream, err := be.Open(t.Context(), decisionCall(), routing.AttemptCandidate{})
	if err != nil || stream == nil {
		t.Fatalf("evidence stream missing: %v", err)
	}
	defer func() { _ = stream.Close() }()
	ev, recvErr := stream.Recv(t.Context())
	if ev.Kind != "" || recvErr == nil {
		t.Fatalf("failure stream must release no answer event: ev=%+v err=%v", ev, recvErr)
	}
	source, ok := stream.(interface{ DrainUsageEvidence() []aipapi.Event })
	if !ok {
		t.Fatal("accounting sideband missing")
	}
	evidence := source.DrainUsageEvidence()
	if len(evidence) != 1 {
		t.Fatalf("provider evidence = %+v, want one usage event", evidence)
	}
	want := aipapi.UsageAccountingMetadata{
		Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported,
		Authority: aipapi.UsageAuthorityAuthoritative, DedupeKey: "systemone:failed-attempt-usage:direct",
	}
	if evidence[0].Accounting != want {
		t.Fatalf("sideband accounting = %+v, want %+v (never the success key %q)", evidence[0].Accounting, want, successAccounting.DedupeKey)
	}
	if evidence[0].Accounting.DedupeKey == successAccounting.DedupeKey {
		t.Fatalf("sideband reuses success dedupe key %q", successAccounting.DedupeKey)
	}
}
