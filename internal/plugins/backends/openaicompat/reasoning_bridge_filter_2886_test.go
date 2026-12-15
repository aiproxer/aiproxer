package openaicompat_test

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openaicompat"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Claim: the declared Responses replay support is call-aware for the
// openresponses dialect: a call whose embedded openresponses reasoning
// part carries no identity anywhere does not claim that dialect, so
// admission degrades explicitly (strip/log) instead of the backend
// failing mid-attempt. Parts carrying an identity keep the claim.
// Source: #2886 embedded-parts follow-up; IDs are never fabricated.
// Mutant: declare the dialect unconditionally -> ID-less embedded
// history is admitted losslessly then hard-fails in ParamsForCall
// -> FAIL.
func TestResponsesCompatibleBackend_ReplayDialectFilteredForIDLessEmbeddedReasoning(t *testing.T) {
	t.Parallel()
	be := backend.NewBackend(backend.BackendSpec{
		ID:                 "meta",
		BaseURL:            "https://example.invalid/v1",
		Flavor:             backend.FlavorResponses,
		CompatibleModeAuth: true,
		HTTPClient:         &http.Client{Timeout: time.Second},
		ResolveFlavor:      func(aipapi.Call) backend.Flavor { return backend.FlavorResponses },
	})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "muse-ember-1.1"}}
	if be.ResolveReplaySupport == nil {
		t.Fatal("backend must resolve replay support")
	}

	embedded := func(id string) aipapi.Call {
		return aipapi.Call{
			Items: []aipapi.Item{
				{
					Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
					Content: []aipapi.ContentPart{
						{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
							ID:                      id,
							Dialect:                 aipapi.ReasoningDialectOpenResponsesItemV1,
							Summary:                 jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
							SummaryPresent:          true,
							EncryptedContent:        jsoncodec.RawMessage(`"enc-opaque"`),
							EncryptedContentPresent: true,
						}},
						{Kind: aipapi.ContentPartText, Text: "answer"},
					},
				},
			},
		}
	}

	withID := be.ResolveReplaySupport(context.Background(), embedded("rs_2"), cand)
	if !slices.Contains(withID.Dialects, aipapi.ReasoningDialectOpenResponsesItemV1) {
		t.Fatalf("embedded part with identity must keep openresponses dialect claim, got %v", withID.Dialects)
	}

	withoutID := be.ResolveReplaySupport(context.Background(), embedded(""), cand)
	if slices.Contains(withoutID.Dialects, aipapi.ReasoningDialectOpenResponsesItemV1) {
		t.Fatalf("ID-less embedded part must not claim openresponses dialect, got %v", withoutID.Dialects)
	}
	// Parts carrying an identity but shapes the bridge cannot convert
	// (signature-bearing, foreign opaque envelope) must also withhold
	// the dialect claim, so admission degrades explicitly instead of
	// admitting losslessly and failing mid-attempt in the backend.
	for name, mutate := range map[string]func(*aipapi.ReasoningPart){
		"signature": func(rp *aipapi.ReasoningPart) { rp.Signature = "sig" },
		"foreign opaque": func(rp *aipapi.ReasoningPart) {
			rp.Opaque = jsoncodec.RawMessage(`{"type":"redacted_thinking","data":"abc123"}`)
		},
		"envelope-shaped opaque": func(rp *aipapi.ReasoningPart) {
			// Envelope-shaped keys parse as a Responses envelope but carry a
			// distinct vendor payload, which the Responses wire cannot
			// represent without dropping bytes: never claim lossless.
			rp.Opaque = jsoncodec.RawMessage(`{"encrypted_content":"vendor-blob"}`)
		},
	} {
		call := embedded("rs_2")
		mutate(call.Items[0].Content[0].Reasoning)
		got := be.ResolveReplaySupport(context.Background(), call, cand)
		if slices.Contains(got.Dialects, aipapi.ReasoningDialectOpenResponsesItemV1) {
			t.Fatalf("%s: unbridgeable part must not claim openresponses dialect, got %v", name, got.Dialects)
		}
	}
	if !slices.Contains(withoutID.Dialects, aipapi.ReasoningDialectOpenAIResponsesItemV1) {
		t.Fatalf("responses dialect claim must remain, got %v", withoutID.Dialects)
	}
}
