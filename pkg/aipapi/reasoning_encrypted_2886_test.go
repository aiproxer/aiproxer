package aipapi_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Claim: encrypted_content bytes are an exact Responses field on the same
// terms as summary/content bytes, even when EncryptedContentPresent is not
// set: ReasoningHasExactResponsesFields reports them, and a part carrying
// only those bytes is a valid reasoning payload.
// Source: #2886 bridge/encoder treat len(EncryptedContent) > 0 as present
// (reasoning_bridge.go, EncodeItem) and ReasoningPayloadBytes charges the
// bytes regardless of the flag; the exact-field predicate and payload
// emptiness check must agree or the bytes are dropped on encode after
// being charged.
// Mutant: omit len(EncryptedContent) from ReasoningHasExactResponsesFields
// -> encrypted-only part encodes as an empty reasoning item -> FAIL;
// omit it from the emptiness check -> encrypted-only part fails
// validation despite carrying payload -> FAIL.
func TestReasoningEncryptedBytesWithoutPresent2886(t *testing.T) {
	t.Parallel()
	part := &aipapi.ReasoningPart{
		Dialect:          aipapi.ReasoningDialectOpenResponsesItemV1,
		EncryptedContent: jsoncodec.RawMessage(`"enc-opaque"`),
	}
	if !aipapi.ReasoningHasExactResponsesFields(part) {
		t.Fatal("encrypted_content bytes without the presence flag must count as exact fields")
	}
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: part},
	}}}
	if err := call.Validate(); err != nil {
		t.Fatalf("encrypted-only part must validate as a reasoning payload: %v", err)
	}
}

// Claim: encrypted_content bytes are JSON-validated whenever present, not
// only when EncryptedContentPresent is set, so malformed bytes cannot pass
// Call.Validate and fail later at marshal time in the bridge/encoder.
// Source: validateReasoningPart validates Summary/Content whenever bytes
// are present; encrypted bytes are emitted on the same terms (#2886).
// Mutant: gate the encrypted_content JSON check on EncryptedContentPresent
// -> not-json bytes without the flag validate cleanly -> FAIL.
func TestValidateReasoningPart_EncryptedBytesValidatedWithoutPresent2886(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
			Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
			SummaryPresent:          true,
			EncryptedContent:        jsoncodec.RawMessage(`not-json`),
			EncryptedContentPresent: false,
		}},
	}}}
	err := call.Validate()
	if err == nil {
		t.Fatal("malformed encrypted_content without the presence flag must fail validation")
	}
	if !strings.Contains(err.Error(), "encrypted_content") {
		t.Fatalf("error must name encrypted_content, got: %v", err)
	}
}
