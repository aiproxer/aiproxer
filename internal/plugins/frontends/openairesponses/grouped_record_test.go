package openairesponses

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	filestore "github.com/aiproxer/aiproxer/internal/infra/continuation"
	"github.com/aiproxer/aiproxer/internal/testkit/tempdir"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
)

func TestContinuation_GroupedCurrentRecordReopensWithResultOnlySuffix(t *testing.T) {
	testContinuationRecord(t, "current_grouped_record.json", "48f20f73e334a7b9402dfa637d19c4d8053ade55", true, `{"value":1}`)
}

func TestContinuation_PreenvelopeRecordAppendsWithoutInventingCarriers(t *testing.T) {
	testContinuationRecord(t, "preenvelope_record.json", "9edd064d304de711c3f159632a584253c446b0f9", false, " { \"value\": 1 }\n")
}

func testContinuationRecord(t *testing.T, name, producer string, marked bool, arguments string) {
	t.Helper()
	fixture, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	metadata, err := os.ReadFile(filepath.Join("testdata", name+".meta.json"))
	require.NoError(t, err)
	var pin struct {
		ID       aipcont.ResponseID `json:"id"`
		Producer string             `json:"producer"`
	}
	require.NoError(t, json.Unmarshal(metadata, &pin))
	require.Equal(t, producer, pin.Producer)
	principal := "grouped"
	if !marked {
		principal = "preenvelope"
	}
	owner := aipcont.Scope{TenantID: "tenant", PrincipalID: principal}
	for _, instructions := range []string{"Replacement instructions.", ""} {
		t.Run(map[bool]string{true: "replace", false: "remove"}[instructions != ""], func(t *testing.T) {
			path := filepath.Join(tempdir.Canonical(t), "store.json")
			require.NoError(t, os.WriteFile(path, fixture, 0o600))
			store, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			ctx := scope.WithScope(t.Context(), scope.PrincipalScopeView{TenantID: scope.Known(owner.TenantID), PrincipalID: scope.Known(owner.PrincipalID), Origin: scope.OriginClient})
			parent, err := store.Get(ctx, owner, pin.ID)
			require.NoError(t, err)
			require.Equal(t, pin.ID, parent.ID)
			require.Equal(t, owner, parent.Scope)
			require.Equal(t, "openai_responses_v1", parent.ProfileID)
			require.Equal(t, aipcont.Lineage{ProfileID: "openai_responses_v1"}, parent.Lineage)
			require.Empty(t, parent.PreviousID)
			require.Equal(t, 1, parent.ChainDepth)
			require.Len(t, parent.InputItems, 1)
			require.Len(t, parent.OutputItems, 4)
			require.Equal(t, "Decision: retain the original history.", parent.InputItems[0].Content[0].Text)
			if !marked {
				require.Nil(t, parent.InputItems[0].MessageEnvelope)
			}
			require.Equal(t, "before", parent.OutputItems[0].Content[0].Text)
			require.Equal(t, arguments, parent.OutputItems[1].ToolCall.Arguments)
			require.Equal(t, `{"value":2}`, parent.OutputItems[2].ToolCall.Arguments)
			require.Equal(t, "after", parent.OutputItems[3].Content[0].Text)
			for i, item := range parent.OutputItems {
				if marked {
					require.NotNil(t, item.MessageEnvelope)
					require.Equal(t, i, item.MessageEnvelope.Index)
					require.Equal(t, 4, item.MessageEnvelope.Count)
				} else {
					require.Nil(t, item.MessageEnvelope)
				}
			}
			// Existing decoder acceptance is the fixture, not a broader vendor-wire claim.
			const result1 = " { \"ok\": true }\n"
			const result2 = "second result <&> 雪"
			body := fmt.Sprintf(`{"model":"m","store":true,"previous_response_id":%q,"instructions":%q,"input":[{"type":"function_call_output","call_id":"c1","output":%q},{"type":"function_call_output","call_id":"c2","output":%q}]}`, storedWireResponseID(pin.ID), instructions, result1, result2)
			dec, err := DecodeCreateRequest([]byte(body), DecodeOptions{RouteSelector: "stub:m", AllowContinuation: true})
			require.NoError(t, err)
			require.Len(t, dec.Call.Items, 2)
			require.False(t, dec.Call.Items[0].ToolResult.RawOutput)
			require.False(t, dec.Call.Items[1].ToolResult.RawOutput)
			require.Equal(t, result1, dec.Call.Items[0].ToolResult.Output)
			require.Equal(t, result2, dec.Call.Items[1].ToolResult.Output)
			suffix := aipcont.CloneItems(dec.Call.Items)
			for i := range suffix {
				suffix[i].ID = ""
			}
			wantInstructions := aipapi.CloneCall(*dec.Call).Instructions
			h := Handler{ContinuationStore: store}
			require.NoError(t, h.prepareContinuation(ctx, dec))
			require.NotNil(t, dec.continuation)
			require.Equal(t, wantInstructions, dec.Call.Instructions)
			require.Equal(t, suffix, dec.continuation.record.InputItems, "only the new result suffix is recorded")
			require.Len(t, dec.Call.Items, 7)
			expected := append(aipcont.CloneItems(parent.InputItems), aipcont.CloneItems(parent.OutputItems)...)
			expected = append(expected, suffix...)
			require.Equal(t, expected, dec.Call.Items)
			require.NoError(t, dec.Call.Validate())
			out := []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Finished once."}}}}
			require.NoError(t, dec.continuation.finish(ctx, EncodeOptions{}, out, "completed"))
			childID := dec.continuation.record.ID
			child, err := store.Get(ctx, owner, childID)
			require.NoError(t, err)
			require.Equal(t, pin.ID, child.PreviousID)
			require.Equal(t, 2, child.ChainDepth)
			require.Equal(t, suffix, child.InputItems)
			require.Len(t, child.OutputItems, 1)
			require.Equal(t, "Finished once.", child.OutputItems[0].Content[0].Text)
			require.Equal(t, aipcont.RecordStatusCompleted, child.Status)
			require.Equal(t, ProfileID, child.ProfileID)
			require.Equal(t, aipcont.Lineage{ProfileID: ProfileID}, child.Lineage)
			require.True(t, child.Terminal)
			require.Positive(t, child.MaterializedBytes)
			expected = append(expected, child.OutputItems...)
			require.NoError(t, store.Close())
			reopened, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
			require.NoError(t, err)
			defer func() { require.NoError(t, reopened.Close()) }()
			saved, err := reopened.Get(ctx, owner, childID)
			require.NoError(t, err)
			require.Equal(t, child, saved)
			unchanged, err := reopened.Get(ctx, owner, pin.ID)
			require.NoError(t, err)
			require.Equal(t, parent, unchanged)
			var finalInstructions []aipapi.Message
			if instructions != "" {
				finalInstructions = []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart(instructions)}}}
			}
			final, trajectory, err := aipcont.MaterializeCall(ctx, aipcont.MaterializeInput{Store: reopened, Scope: owner, StartID: childID}, aipapi.Call{Instructions: finalInstructions})
			require.NoError(t, err)
			require.Equal(t, 2, trajectory.ChainDepth)
			require.Len(t, final.Items, 8)
			require.Equal(t, expected, final.Items)
			if instructions == "" {
				require.Empty(t, final.Instructions)
			} else {
				require.Equal(t, finalInstructions, final.Instructions)
			}
			require.NoError(t, final.Validate())
		})
	}
}
