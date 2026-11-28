package codex

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/connectors/codex/internal/routingstub"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// editPrecisionCodexFixture is the canonical call the host's real executor path
// hands to an openai-codex candidate's Open while the edit-precision feature is
// enabled and the incoming request carries a fresh failed edit. The host-side
// integration test pins that the fixture is byte-identical to the outbound call;
// this module may not import the host's internal feature packages, so the
// fixture is how the two halves of the check meet.
const editPrecisionCodexFixture = "testdata/edit_precision_codex_canonical_call.json"

func codexEditPrecisionCall(t *testing.T) *aipapi.Call {
	t.Helper()
	raw, err := os.ReadFile(editPrecisionCodexFixture)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var call aipapi.Call
	if err := json.Unmarshal(raw, &call); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	return &call
}

func codexEditPrecisionPayload(call *aipapi.Call) (Payload, error) {
	return PayloadForCall(call, routingstub.AttemptCandidate{Primary: routingstub.Primary{Model: "gpt-5.6-codex"}}, Config{})
}

// TestEditPrecisionFeature_CodexPayloadBuilderDoesNotFail covers R14 item 8 on the
// real payload builder: the canonical call the feature leaves for a Codex
// candidate builds without the local unsupported-generation-parameter refusal.
func TestEditPrecisionFeature_CodexPayloadBuilderDoesNotFail(t *testing.T) {
	t.Parallel()

	call := codexEditPrecisionCall(t)
	if call.Options.Temperature != nil {
		t.Fatalf("fixture must carry no temperature, got %v", *call.Options.Temperature)
	}

	payload, err := codexEditPrecisionPayload(call)
	if err != nil {
		t.Fatalf("real Codex payload builder failed on the feature's Codex candidate: %v", err)
	}
	if payload.Model != "gpt-5.6-codex" {
		t.Fatalf("payload model = %q", payload.Model)
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	body := string(raw)
	if strings.Contains(body, "temperature") {
		t.Fatalf("payload carries a temperature parameter: %s", body)
	}
	if !strings.Contains(body, `"apply_patch verification failed`) {
		t.Fatalf("the failed-edit feedback did not reach the payload: %s", body)
	}
	if !strings.Contains(body, `"function_call_output"`) || !strings.Contains(body, `"function_call"`) {
		t.Fatalf("the tool trajectory did not reach the payload: %s", body)
	}
}

// TestEditPrecisionFeature_CodexPayloadRefusesInjectedTemperature proves the
// payload assertion above is sensitive: the same builder refuses a temperature,
// which is what the feature must never add to a Codex candidate.
func TestEditPrecisionFeature_CodexPayloadRefusesInjectedTemperature(t *testing.T) {
	t.Parallel()

	call := codexEditPrecisionCall(t)
	injected := 0.15
	call.Options.Temperature = &injected

	_, err := codexEditPrecisionPayload(call)
	if err == nil {
		t.Fatal("payload builder must refuse a Codex candidate carrying a temperature")
	}
	if !strings.Contains(err.Error(), "temperature") {
		t.Fatalf("refusal must name the unsupported parameter, got %v", err)
	}
}
