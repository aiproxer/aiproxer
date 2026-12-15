package openairesponses_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/openrouterwire"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Claim: a client include request for reasoning.encrypted_content,
// captured by the frontend into the openrouter.include extension, is
// forwarded into the upstream Responses create params, so the backend
// can return encrypted reasoning for multi-turn replay.
// Source: #2886 — Pi requests include:["reasoning.encrypted_content"]
// and direct sessions always carry encrypted_content back; the
// OpenAI Responses API only returns it when requested.
// Mutant: build params without applying the captured include -> the
// marshaled request carries no "include" field -> FAIL.
func TestParamsForCall_ForwardsIncludeReasoningEncryptedContent(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{
		ID:    "include-2886",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
		Extensions: map[string]jsoncodec.RawMessage{
			openrouterwire.ExtInclude: jsoncodec.RawMessage(`["reasoning.encrypted_content"]`),
		},
	}
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "muse-ember-1.1"}}
	p, err := backend.ParamsForCall(&call, cand)
	if err != nil {
		t.Fatalf("ParamsForCall: %v", err)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"include":["reasoning.encrypted_content"]`) {
		t.Fatalf("params must forward include reasoning.encrypted_content, got %s", raw)
	}
}
