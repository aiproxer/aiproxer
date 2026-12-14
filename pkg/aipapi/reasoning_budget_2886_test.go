package aipapi_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Claim: a stub opaque carrier on an openresponses-dialect reasoning part
// must not mask the independently-carried exact fields from payload byte
// accounting. On OpenResponses, opaque is a distinct vendor wire field, not
// an envelope enclosing summary/content/encrypted_content.
// Source: #2886 cross-dialect follow-up; ReasoningPayloadBytes skipped the
// exact fields whenever any opaque bytes were present.
// Mutant: skip exact fields whenever len(Opaque) > 0 -> a 2-byte `{}` opaque
// hides multi-megabyte summary/encrypted_content from MaxReasoningBytesPerCall,
// MaxReasoningBytes (collect) and MaxReasoningBytesPerTurn -> FAIL.
func TestReasoningPayloadBytes_StubOpaqueDoesNotMaskExactFields2886(t *testing.T) {
	t.Parallel()
	summary := jsoncodec.RawMessage(`[{"type":"summary_text","text":"` + strings.Repeat("s", 4096) + `"}]`)
	encrypted, err := jsoncodec.Marshal(strings.Repeat("e", 4096))
	if err != nil {
		t.Fatal(err)
	}
	part := &aipapi.ReasoningPart{
		ID:                      "rs_1",
		Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
		Opaque:                  jsoncodec.RawMessage(`{}`),
		Summary:                 summary,
		SummaryPresent:          true,
		EncryptedContent:        encrypted,
		EncryptedContentPresent: true,
	}
	want := len(part.ID) + len(part.Opaque) + len(summary) + len(encrypted)
	if got := aipapi.ReasoningPayloadBytes(part); got != want {
		t.Fatalf("openresponses part payload bytes = %d, want %d (opaque must not mask exact fields)", got, want)
	}
}

// Claim: an inconsistent dual-carried Responses part whose opaque envelope is
// smaller than its canonical exact fields is charged by the larger carrier,
// so a stub envelope cannot mask payload bytes.
// Source: #2886 canonical-at-producers invariant: the envelope normally
// encloses the exact fields, but accounting must not trust that.
// Mutant: charge len(Opaque) alone -> a two-byte envelope hides the exact
// fields it claims to enclose -> FAIL.
func TestReasoningPayloadBytes_ResponsesStubEnvelopeChargesLargerCarrier2886(t *testing.T) {
	t.Parallel()
	summary := jsoncodec.RawMessage(`[{"type":"summary_text","text":"` + strings.Repeat("s", 4096) + `"}]`)
	part := &aipapi.ReasoningPart{
		ID:             "rs_1",
		Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
		Opaque:         jsoncodec.RawMessage(`{"id":"rs_1"}`),
		Summary:        summary,
		SummaryPresent: true,
	}
	want := len(part.ID) + len(summary)
	if got := aipapi.ReasoningPayloadBytes(part); got != want {
		t.Fatalf("responses part payload bytes = %d, want larger carrier %d", got, want)
	}
}
