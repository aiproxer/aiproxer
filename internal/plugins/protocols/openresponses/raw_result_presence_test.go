package openresponses_test

import (
	"testing"

	proto "github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestRawResultPresence_EncodeItemCannotDropRawBlob(t *testing.T) {
	for _, raw := range []string{"", "\"contents\"", "null", "{}"} {
		blob, _ := blobfixture.New(t, raw)
		item := aipapi.Item{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{
			CallID: "c", RawOutput: true, OutputBlob: blob,
		}}
		_, err := proto.EncodeItem(item)
		require.ErrorIs(t, err, proto.ErrEncodeFailed)
		require.ErrorIs(t, err, aipapi.ErrUnmaterializedContentBlob)
		inline, err := aipapi.MaterializeBlobs(aipapi.Call{Items: []aipapi.Item{item}})
		require.NoError(t, err)
		_, err = proto.EncodeItem(inline.Items[0])
		require.NoError(t, err, "materialized values use the existing text-target adapter policy")
	}
}
