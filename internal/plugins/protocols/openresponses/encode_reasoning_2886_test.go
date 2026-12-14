package openresponses

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func reasoningInputItems2886(t *testing.T, encoded []byte) []map[string]any {
	t.Helper()
	var body struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(encoded, &body); err != nil {
		t.Fatalf("unmarshal encoded request: %v (%s)", err, encoded)
	}
	return body.Input
}

func assertReasoningItem2886(t *testing.T, encoded []byte) {
	t.Helper()
	for _, item := range reasoningInputItems2886(t, encoded) {
		if item["type"] != "reasoning" {
			continue
		}
		if item["id"] != "rs_1" || item["status"] != "completed" || item["encrypted_content"] != "enc-opaque" {
			t.Fatalf("reasoning item must preserve id/status/encrypted_content, got %v", item)
		}
		summary, _ := item["summary"].([]any)
		if len(summary) != 1 {
			t.Fatalf("reasoning item must preserve summary, got %v", item)
		}
		first, _ := summary[0].(map[string]any)
		if first["type"] != "summary_text" || first["text"] != "plan" {
			t.Fatalf("reasoning summary must preserve text, got %v", item)
		}
		return
	}
	t.Fatalf("encoded request must carry a standalone reasoning input item, got %s", encoded)
}

// Claim: reasoning history encode preserves id, status, summary, and
// encrypted_content as a standalone reasoning input item for both
// canonical shapes that reach this codec: a dedicated reasoning item
// and a reasoning part inside an assistant message (the shape the
// openai-responses frontend produces).
// Source: #2886 — translated bodies never carry reasoning items;
// Pi transcripts through the proxy show empty thinking blocks.
// Mutant: encode a message-embedded reasoning part as message content
// -> it flattens to an empty output_text part and loses every field
// -> FAIL.
func TestEncodeRequest_ReasoningHistoryPreserved(t *testing.T) {
	t.Parallel()

	t.Run("standalone reasoning item", func(t *testing.T) {
		t.Parallel()
		body := []byte(`{"model":"muse-ember-1.1","input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},
			{"type":"reasoning","id":"rs_1","status":"completed","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-opaque"},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}
		]}`)
		_, call, err := DecodeRequest(body)
		if err != nil {
			t.Fatalf("DecodeRequest: %v", err)
		}
		encoded, err := EncodeRequest(call)
		if err != nil {
			t.Fatalf("EncodeRequest: %v", err)
		}
		assertReasoningItem2886(t, encoded)
	})

	t.Run("reasoning part inside assistant message", func(t *testing.T) {
		t.Parallel()
		canon := jsoncodec.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"enc-opaque","status":"completed"}`)
		call := aipapi.Call{
			Items: []aipapi.Item{
				{
					Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
					Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
				},
				{
					Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
					Content: []aipapi.ContentPart{
						{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
							// Producer contract: identity and exact fields are
							// canonical carriers populated at decode; the opaque
							// envelope rides along for exact-replay readers.
							ID:                      "rs_1",
							Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
							Text:                    "plan",
							Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
							SummaryPresent:          true,
							EncryptedContent:        jsoncodec.RawMessage(`"enc-opaque"`),
							EncryptedContentPresent: true,
							Opaque:                  canon,
						}},
						{Kind: aipapi.ContentPartText, Text: "answer"},
					},
				},
			},
		}
		encoded, err := EncodeRequest(call)
		if err != nil {
			t.Fatalf("EncodeRequest: %v", err)
		}
		assertReasoningItem2886(t, encoded)
	})
}
