package legacyview_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin/legacyview"
)

// A call without item authority returns its instructions only, without
// projection work or error.
func TestForCall_NonItemAuthorityReturnsInstructionsOnly(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("be brief")}}},
	}
	view, err := legacyview.ForCall("test", call, legacyview.Target(aipapi.ReasoningReplaySupport{}))
	if err != nil {
		t.Fatalf("ForCall: %v", err)
	}
	if len(view.Messages) != 0 {
		t.Fatalf("view.Messages = %+v, want none", view.Messages)
	}
	if len(view.Instructions) != 1 || len(view.Instructions[0].Parts) != 1 || view.Instructions[0].Parts[0].Text != "be brief" {
		t.Fatalf("view.Instructions = %+v, want one system text part", view.Instructions)
	}
}

// An item-authority call is projected to the legacy message view.
func TestForCall_ItemAuthorityProjectsToLegacyView(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("be brief")}}},
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}},
		}},
	}
	view, err := legacyview.ForCall("test", call, legacyview.Target(aipapi.ReasoningReplaySupport{}))
	if err != nil {
		t.Fatalf("ForCall: %v", err)
	}
	if len(view.Messages) != 1 || len(view.Messages[0].Parts) != 1 || view.Messages[0].Parts[0].Text != "hello" {
		t.Fatalf("view.Messages = %+v, want one user text part", view.Messages)
	}
}

// An unrepresentable item fails with the label prefix and the projection
// cause preserved through %w.
func TestForCall_ProjectionFailureWrapsLabelAndCause(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "plan"}},
					{Kind: aipapi.ContentPartText, Text: "answer"},
				},
			},
		},
	}
	_, err := legacyview.ForCall("test", call, legacyview.Target(aipapi.ReasoningReplaySupport{}))
	if err == nil {
		t.Fatal("ForCall must reject unsigned thinking under an empty replay target")
	}
	if !strings.HasPrefix(err.Error(), "test: project ordered call:") {
		t.Fatalf("err = %v, want label prefix", err)
	}
	var projErr *aipapi.ProjectionError
	if !errors.As(err, &projErr) {
		t.Fatalf("err = %v, want wrapped ProjectionError", err)
	}
}

// An item-authority call carrying a supported automatic-cache carrier
// passes feasibility under Target and projects cleanly.
func TestForCall_SupportedSemanticExtensionProjects(t *testing.T) {
	t.Parallel()

	ext, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTLDefault)
	if err != nil {
		t.Fatalf("NewAutomaticCacheControl: %v", err)
	}
	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}},
		}},
		SemanticExtensions: []aipapi.SemanticExtension{ext},
	}
	view, err := legacyview.ForCall("test", call, legacyview.Target(aipapi.ReasoningReplaySupport{}))
	if err != nil {
		t.Fatalf("ForCall: %v", err)
	}
	if len(view.Messages) != 1 || len(view.Messages[0].Parts) != 1 || view.Messages[0].Parts[0].Text != "hello" {
		t.Fatalf("view.Messages = %+v, want one user text part", view.Messages)
	}
}

// An unsupported semantic extension is rejected by feasibility before it
// can be cleared, with the label prefix and the projection cause preserved.
func TestForCall_UnsupportedSemanticExtensionRejected(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}},
		}},
		SemanticExtensions: []aipapi.SemanticExtension{{
			Namespace: "acme", Type: "unsupported", Implementor: "acme",
			Direction: aipapi.SemanticExtensionDirectionRequest, Presence: aipapi.SemanticExtensionValue,
			Data: json.RawMessage(`"x"`),
		}},
	}
	_, err := legacyview.ForCall("test", call, legacyview.Target(aipapi.ReasoningReplaySupport{}))
	if err == nil {
		t.Fatal("ForCall must reject an unsupported semantic extension")
	}
	if !strings.HasPrefix(err.Error(), "test: project ordered call:") {
		t.Fatalf("err = %v, want label prefix", err)
	}
	var projErr *aipapi.ProjectionError
	if !errors.As(err, &projErr) {
		t.Fatalf("err = %v, want wrapped ProjectionError", err)
	}
}
