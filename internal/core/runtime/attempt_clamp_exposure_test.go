package runtime

import (
	"context"
	"testing"

	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestPreviewClampCounterRetentionCannotPoisonReturnedCall pins the
// post-exposure ownership contract: the count service sees the loop-owned
// working call, so whatever it retains must not alias the call returned to
// the caller. The pre-PR loop cloned after every exposure, severing those
// aliases; a retained slice/map/pointer mutated after the preview returns
// must therefore leave the returned call untouched.
func TestPreviewClampCounterRetentionCannotPoisonReturnedCall(t *testing.T) {
	t.Parallel()
	bound := 100
	call := aipapi.Call{
		ID:      "req",
		Session: aipapi.SessionRef{Metadata: map[string]string{"k": "original"}},
		Options: aipapi.GenerationOptions{MaxOutputTokens: &bound},
		Tools: []aipapi.ToolDef{{
			Name:       "fn",
			Parameters: []byte(`{"type":"object"}`),
		}},
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "original"},
				{Kind: aipapi.ContentPartText, Text: "second"},
			},
		}},
	}
	provider := &previewClampProvider{id: "clamp", clampValue: 42}
	e := clampPreviewExecutor(provider)

	var retainedItems []aipapi.Item
	var retainedContent []aipapi.ContentPart
	var retainedParams []byte
	var retainedMetadata map[string]string
	var retainedBound *int
	e.AdminCountService = accountingapp.NewService(accountingapp.ServiceConfig{Mode: accountingapp.ModeLocalOnly}, nil,
		localCountCallOnly{fn: func(_ context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
			retainedItems = in.Call.Items
			retainedContent = in.Call.Items[0].Content
			retainedParams = in.Call.Tools[0].Parameters
			retainedMetadata = in.Call.Session.Metadata
			retainedBound = in.Call.Options.MaxOutputTokens
			return accountingapp.CountResult{InputTokens: 10}, nil
		}})

	clamps, ran, err := e.previewAndApplyAttemptClamps(t.Context(), &call, authorityCandidate(), "a", "b")
	if err != nil || !ran || len(clamps) != 1 || clamps[0].Value != 42 {
		t.Fatalf("preview clamps=%v ran=%v err=%v", clamps, ran, err)
	}
	if retainedItems == nil || retainedBound == nil {
		t.Fatal("counter retained nothing; test is vacuous")
	}

	// The retained aliases now simulate a buggy or compromised counter
	// writing after the preview returned. The returned call must be immune.
	retainedContent[0].Text = "poisoned"
	retainedItems[0].Role = aipapi.RoleSystem
	retainedParams[0] = 'X'
	retainedMetadata["k"] = "poisoned"
	*retainedBound = 999999

	if got := call.Items[0].Content[0].Text; got != "original" {
		t.Errorf("returned call content text = %q, want %q (retained counter slice aliases returned call)", got, "original")
	}
	if got := call.Items[0].Role; got != aipapi.RoleUser {
		t.Errorf("returned call role = %q, want %q", got, aipapi.RoleUser)
	}
	if got := string(call.Tools[0].Parameters); got != `{"type":"object"}` {
		t.Errorf("returned call tool parameters = %q, want original JSON (retained counter slice aliases returned call)", got)
	}
	if got := call.Session.Metadata["k"]; got != "original" {
		t.Errorf("returned call metadata = %q, want %q (retained counter map aliases returned call)", got, "original")
	}
	if call.Options.MaxOutputTokens == nil || *call.Options.MaxOutputTokens != 42 {
		t.Errorf("returned call bound = %v, want 42 (retained counter pointer aliases returned call)", call.Options.MaxOutputTokens)
	}
}
