package openairesponses

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	filestore "github.com/aiproxer/aiproxer/internal/infra/continuation"
	"github.com/aiproxer/aiproxer/internal/testkit/tempdir"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/stretchr/testify/require"
)

func TestContinuation_PredecessorMissingCarriersAreNotRecoverable(t *testing.T) {
	b, e := os.ReadFile("testdata/missing_carriers.json")
	require.NoError(t, e)
	var pin struct {
		Producer  string
		Witnesses []struct {
			Name        string
			Left, Right []aipapi.Message
			Persisted   []aipapi.Item
			ID          aipcont.ResponseID
			Store       json.RawMessage
		}
	}
	require.NoError(t, json.Unmarshal(b, &pin))
	require.Equal(t, "9edd064d304de711c3f159632a584253c446b0f9", pin.Producer)
	require.Len(t, pin.Witnesses, 3)
	for _, w := range pin.Witnesses {
		t.Run(w.Name, func(t *testing.T) {
			require.NotEqual(t, w.Left, w.Right)
			path := filepath.Join(tempdir.Canonical(t), "store.json")
			require.NoError(t, os.WriteFile(path, w.Store, 0o600))
			store, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			record, err := store.Get(t.Context(), aipcont.Scope{TenantID: "tenant", PrincipalID: "missing"}, w.ID)
			require.NoError(t, err)
			require.Equal(t, w.Persisted, record.OutputItems)
			for _, item := range record.OutputItems {
				require.Nil(t, item.MessageEnvelope)
				if item.ToolCall != nil {
					require.Empty(t, item.ToolCall.CustomArgumentJSON)
				}
				if item.ToolResult != nil {
					require.False(t, item.ToolResult.RawOutput)
				}
			}
		})
	}
}
