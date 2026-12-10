package continuation_test

import (
	"os"
	"path/filepath"
	"testing"

	filestore "github.com/aiproxer/aiproxer/internal/infra/continuation"
	"github.com/aiproxer/aiproxer/internal/testkit/tempdir"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/stretchr/testify/require"
)

func TestCustomSpelling_FileStoreReopensExactDocument(t *testing.T) {
	raw := " \t\"\\u0061\"\n"
	legacy := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "c", ToolName: "work", CustomTool: true, Content: []byte(raw)}}}}}
	items, _, err := aipapi.ProjectLegacyToOrderedItems(legacy, aipapi.DefaultOrderedItemProjectionTarget())
	require.NoError(t, err)
	path := filepath.Join(tempdir.Canonical(t), "records.json")
	store, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
	require.NoError(t, err)
	owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "alice"}
	id, err := store.Reserve(t.Context(), owner, aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent})
	require.NoError(t, err)
	record := aipcont.ContinuationRecord{ID: id, Scope: owner, Terminal: true, InputItems: items}
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, invalid := range []string{"\"other\"", "null", string([]byte{'"', 0xff, '"'}), string(make([]byte, aipapi.MaxPartJSONBytes+1))} {
		rejected := aipcont.CloneRecord(record)
		rejected.InputItems[0].ToolCall.CustomArgumentJSON = invalid
		require.Error(t, store.PutTerminal(t.Context(), rejected))
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, before, after)
	}
	require.NoError(t, store.PutTerminal(t.Context(), record))
	require.NoError(t, store.Close())
	reopened, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	materialized, err := aipcont.Materialize(t.Context(), aipcont.MaterializeInput{Store: reopened, Scope: owner, StartID: id})
	require.NoError(t, err)
	require.Equal(t, items, materialized.Items)
	view, err := aipapi.ProjectItemsToLegacyView(aipapi.Call{Items: materialized.Items}, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
	require.NoError(t, err)
	require.Equal(t, raw, string(view.Messages[0].Parts[0].Content))
	require.Equal(t, "a", materialized.Items[0].ToolCall.Arguments)
}
