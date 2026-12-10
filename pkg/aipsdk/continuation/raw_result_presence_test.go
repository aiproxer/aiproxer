package continuation_test

import (
	"path/filepath"
	"testing"

	filestore "github.com/aiproxer/aiproxer/internal/infra/continuation"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/internal/testkit/tempdir"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/stretchr/testify/require"
)

func TestRawResultPresence_FileStoreReopenAndMaterialize(t *testing.T) {
	for _, raw := range []string{"", "{}", " [1] ", "\"contents\"", "\"\"", "false", " 1.20e+3 ", "null"} {
		for _, spilled := range []bool{false, true} {
			t.Run(raw+map[bool]string{false: "/inline", true: "/blob"}[spilled], func(t *testing.T) {
				result := &aipapi.ToolResultItem{CallID: "c", Name: "work", Output: raw, RawOutput: true}
				if spilled {
					result.OutputBlob, _ = blobfixture.New(t, raw)
					result.Output = ""
				}
				call, err := aipapi.MaterializeBlobs(aipapi.Call{Items: []aipapi.Item{
					{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c", Name: "work", Arguments: "{}"}},
					{Kind: aipapi.ItemKindToolResult, ToolResult: result},
				}})
				require.NoError(t, err)
				path := filepath.Join(tempdir.Canonical(t), "records.json")
				store, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
				require.NoError(t, err)
				owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "alice"}
				id, err := store.Reserve(t.Context(), owner, aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent})
				require.NoError(t, err)
				require.NoError(t, store.PutTerminal(t.Context(), aipcont.ContinuationRecord{ID: id, Scope: owner, Terminal: true, InputItems: call.Items[:1], OutputItems: call.Items[1:]}))
				require.NoError(t, store.Close())
				reopened, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, reopened.Close()) })
				materialized, err := aipcont.Materialize(t.Context(), aipcont.MaterializeInput{Store: reopened, Scope: owner, StartID: id})
				require.NoError(t, err)
				require.Equal(t, call.Items, materialized.Items)
				view, err := aipapi.ProjectItemsToLegacyView(aipapi.Call{Items: materialized.Items}, aipapi.DefaultLegacyProjectionTarget(nil, aipapi.ReasoningReplaySupport{}))
				require.NoError(t, err)
				require.NotNil(t, view.Messages[1].Parts[0].Content)
				require.Equal(t, raw, string(view.Messages[1].Parts[0].Content))
				require.Empty(t, view.Messages[1].Parts[0].Text)
			})
		}
	}
}
