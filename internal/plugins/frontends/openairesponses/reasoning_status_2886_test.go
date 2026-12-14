package openairesponses_test

import (
	"encoding/json"
	"testing"

	frontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	proto "github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
)

// Claim: a Responses reasoning item's exact lifecycle status survives a decode
// by the openai-responses frontend and an encode to the OpenResponses profile.
// A truncated (`incomplete`) reasoning item must not be rewritten as
// `completed`: that fabricates a completed history entry (#2886, VISION no
// fabricated history).
// Source: main encoded reasoning-item status from the exact envelope
// (reasoningContentPartItem fields["status"]); the canonical-at-producers
// refactor dropped the canonical status carrier.
// Mutant: hardcode ItemStatusCompleted when expanding the reasoning part ->
// wire status becomes completed -> FAIL.
func TestReasoningStatus_IncompleteSurvivesDecodeAndOpenResponsesEncode2886(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"m","input":[{"type":"reasoning","id":"rs_inc","status":"incomplete","summary":[{"type":"summary_text","text":"cut off"}]}]}`)
	decoded, err := frontend.DecodeCreateRequest(body, frontend.DecodeOptions{RouteSelector: "stub:m"})
	if err != nil {
		t.Fatalf("DecodeCreateRequest: %v", err)
	}
	encoded, err := proto.EncodeRequest(*decoded.Call)
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	var root struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(encoded, &root); err != nil {
		t.Fatalf("unmarshal encoded request: %v (%s)", err, encoded)
	}
	for _, item := range root.Input {
		if item["type"] != "reasoning" {
			continue
		}
		if item["id"] != "rs_inc" {
			t.Fatalf("reasoning item id = %v, want rs_inc: %s", item["id"], encoded)
		}
		if item["status"] != "incomplete" {
			t.Fatalf("reasoning item status = %v, want incomplete: %s", item["status"], encoded)
		}
		return
	}
	t.Fatalf("encoded request must carry the reasoning item: %s", encoded)
}
