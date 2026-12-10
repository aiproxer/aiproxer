package continuation_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	infra "github.com/aiproxer/aiproxer/internal/infra/continuation"
	"github.com/aiproxer/aiproxer/internal/testkit/tempdir"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/stretchr/testify/require"
)

func objectOf(t *testing.T, value any) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	require.True(t, ok)
	return object
}

func arrayOf(t *testing.T, value any) []any {
	t.Helper()
	array, ok := value.([]any)
	require.True(t, ok)
	return array
}

func recordOf(t *testing.T, state map[string]any) map[string]any {
	t.Helper()
	records, ok := state["records"].([]any)
	require.True(t, ok && len(records) > 0)
	first, ok := records[0].(map[string]any)
	require.True(t, ok)
	record, ok := first["record"].(map[string]any)
	require.True(t, ok)
	return record
}

func TestFileStore_UnsupportedBytesNeverReplaceCommittedState(t *testing.T) {
	document, err := os.ReadFile("testdata/document_record.json")
	require.NoError(t, err)
	unknownPayload := func(target func([]any) map[string]any) func([]byte) []byte {
		return func(b []byte) []byte {
			var state map[string]any
			require.NoError(t, json.Unmarshal(b, &state))
			items := arrayOf(t, recordOf(t, state)["OutputItems"])
			target(items)["future_payload"] = "must survive refusal"
			out, e := json.Marshal(state)
			require.NoError(t, e)
			return out
		}
	}
	for _, shape := range []struct {
		name    string
		corrupt func([]byte) []byte
	}{
		{"unknown state", func(b []byte) []byte {
			return append([]byte(`{"future_records":[{"history":"must not disappear"}],`), b[1:]...)
		}},
		{"unknown record", func(b []byte) []byte {
			var state map[string]any
			require.NoError(t, json.Unmarshal(b, &state))
			record := recordOf(t, state)
			record["OriginalMessages"] = []any{map[string]any{"role": "assistant", "content": "unreadable"}}
			out, e := json.Marshal(state)
			require.NoError(t, e)
			return out
		}},
		{"unknown item", func(b []byte) []byte {
			var state map[string]any
			require.NoError(t, json.Unmarshal(b, &state))
			record := recordOf(t, state)
			outputItems, ok := record["OutputItems"].([]any)
			require.True(t, ok && len(outputItems) > 0)
			firstItem, ok := outputItems[0].(map[string]any)
			require.True(t, ok)
			firstItem["future_payload"] = "unreadable"
			out, e := json.Marshal(state)
			require.NoError(t, e)
			return out
		}},
		{"unknown content", unknownPayload(func(items []any) map[string]any {
			content := arrayOf(t, objectOf(t, items[0])["content"])
			return objectOf(t, content[0])
		})},
		{"unknown tool result", unknownPayload(func(items []any) map[string]any {
			return objectOf(t, objectOf(t, items[1])["tool_result"])
		})},
		{"unknown extension wrapper", unknownPayload(func(items []any) map[string]any {
			content := arrayOf(t, objectOf(t, items[0])["content"])
			return objectOf(t, objectOf(t, content[1])["extension"])
		})},
		{"unknown result part", unknownPayload(func(items []any) map[string]any {
			result := objectOf(t, objectOf(t, items[1])["tool_result"])
			return objectOf(t, arrayOf(t, result["parts"])[0])
		})},
		{"corrupt accounting", func(b []byte) []byte {
			var state map[string]any
			require.NoError(t, json.Unmarshal(b, &state))
			records, ok := state["records"].([]any)
			require.True(t, ok && len(records) > 0)
			first, ok := records[0].(map[string]any)
			require.True(t, ok)
			first["bytes"] = 1
			out, e := json.Marshal(state)
			require.NoError(t, e)
			return out
		}},
		{"null", func([]byte) []byte { return []byte("null") }},
		{"malformed", func([]byte) []byte { return []byte("{") }},
		{"trailing", func(b []byte) []byte { return append(b, []byte("\n{}")...) }},
		{"document arguments", func([]byte) []byte { return document }},
	} {
		for _, reload := range []bool{false, true} {
			t.Run(shape.name+map[bool]string{true: "/reload", false: "/open"}[reload], func(t *testing.T) {
				ctx := t.Context()
				path := filepath.Join(tempdir.Canonical(t), "store.json")
				owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "reader"}
				policy := aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent}
				store, e := infra.NewFileStore(path, aipcont.DefaultStorageLimits())
				require.NoError(t, e)
				t.Cleanup(func() { require.NoError(t, store.Close()) })
				parent, e := store.Reserve(ctx, owner, policy)
				require.NoError(t, e)
				record := aipcont.ContinuationRecord{
					ID: parent, Scope: owner, Terminal: true, Status: aipcont.RecordStatusCompleted, ChainDepth: 1,
					OutputItems: []aipapi.Item{
						{Kind: aipapi.ItemKindMessage, Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
							{Kind: aipapi.ContentPartText, Text: "retained"},
							{Kind: aipapi.ContentPartExtension, Extension: &aipapi.ExtensionContentPart{Type: "test:data", Data: []byte(`{"type":"test:data","vendor_field":17}`)}},
						}},
						{Kind: aipapi.ItemKindToolResult, Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{
							CallID: "c1", Name: "work", Output: "result", Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "part"}},
						}},
					},
				}
				require.NoError(t, store.PutTerminal(ctx, record))
				child, e := store.Reserve(ctx, owner, policy)
				require.NoError(t, e)
				valid, e := os.ReadFile(path)
				require.NoError(t, e)
				bad := shape.corrupt(valid)
				require.NoError(t, os.WriteFile(path, bad, 0o600))
				if reload {
					got, e := store.Get(ctx, owner, parent)
					require.ErrorIs(t, e, aipcont.ErrStorageFailure)
					require.Zero(t, got)
					reserved, e := store.Reserve(ctx, owner, policy)
					require.ErrorIs(t, e, aipcont.ErrStorageFailure)
					require.Empty(t, reserved)
					record.ID = child
					require.ErrorIs(t, store.PutTerminal(ctx, record), aipcont.ErrStorageFailure)
					unchanged, e := os.ReadFile(path)
					require.NoError(t, e)
					require.Equal(t, bad, unchanged)
				} else {
					opened, e := infra.NewFileStore(path, aipcont.DefaultStorageLimits())
					if opened != nil {
						require.NoError(t, opened.Close())
					}
					require.ErrorIs(t, e, aipcont.ErrStorageFailure)
					require.Nil(t, opened)
					unchanged, e := os.ReadFile(path)
					require.NoError(t, e)
					require.Equal(t, bad, unchanged)
				}
				require.NoError(t, os.WriteFile(path, valid, 0o600))
				record.ID = child
				require.NoError(t, store.PutTerminal(ctx, record), "refused bytes must not consume the reservation")
				saved, e := store.Get(ctx, owner, child)
				require.NoError(t, e)
				require.Equal(t, record.ID, saved.ID)
				require.Equal(t, record.OutputItems, saved.OutputItems)
			})
		}
	}
}

func TestFileStore_PayloadChecksPreserveOpaqueJSONAndBlobShadows(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(tempdir.Canonical(t), "store.json")
	owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "reader"}
	policy := aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent}
	store, err := infra.NewFileStore(path, aipcont.DefaultStorageLimits())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	id, err := store.Reserve(ctx, owner, policy)
	require.NoError(t, err)
	opaque := []byte(`{"future_payload":{"vendor_only":true}}`)
	items := []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartText, Text: "retained"},
			{Kind: aipapi.ContentPartExtension, Extension: &aipapi.ExtensionContentPart{Type: "test:data", Data: []byte(`{"future_payload":17,"type":"test:data"}`)}},
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "thought", Opaque: opaque,
				Summary: []byte("null"), Content: []byte("null"), EncryptedContent: []byte("null"),
			}},
			{Kind: aipapi.ContentPartAnnotation, Annotation: &aipapi.AnnotationPart{Type: "test", Data: opaque}},
		}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
			CallID: "c1", Name: "work", CustomOutput: opaque, Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "part"}},
		}},
	}
	require.NoError(t, store.PutTerminal(ctx, aipcont.ContinuationRecord{
		ID: id, Scope: owner, Terminal: true, Status: aipcont.RecordStatusCompleted, ChainDepth: 1,
		InputItems: items, OutputItems: items,
	}))
	valid, err := os.ReadFile(path)
	require.NoError(t, err)
	var state map[string]any
	require.NoError(t, json.Unmarshal(valid, &state))
	record := recordOf(t, state)
	for _, field := range []string{"InputItems", "OutputItems"} {
		stored := arrayOf(t, record[field])
		content := objectOf(t, arrayOf(t, objectOf(t, stored[0])["content"])[0])
		result := objectOf(t, objectOf(t, stored[1])["tool_result"])
		part := objectOf(t, arrayOf(t, result["parts"])[0])
		for _, p := range []map[string]any{content, part} {
			for _, key := range []string{"-blob-text", "-blob-refusal", "-blob-file_data"} {
				p[key] = map[string]any{"future_payload": "decode-only guard"}
			}
		}
		result["-blob-output"] = "decode-only guard"
		result["-blob-custom_output"] = []any{nil, 17}
	}
	shadowed, err := json.Marshal(state)
	require.NoError(t, err)
	for _, reopen := range []bool{false, true} {
		t.Run(map[bool]string{true: "open", false: "reload"}[reopen], func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, shadowed, 0o600))
			reader := store
			if reopen {
				reader, err = infra.NewFileStore(path, aipcont.DefaultStorageLimits())
				require.NoError(t, err)
				defer func() { require.NoError(t, reader.Close()) }()
			}
			got, err := reader.Get(ctx, owner, id)
			require.NoError(t, err)
			require.Equal(t, items, got.InputItems)
			require.Equal(t, items, got.OutputItems)
		})
	}
}
