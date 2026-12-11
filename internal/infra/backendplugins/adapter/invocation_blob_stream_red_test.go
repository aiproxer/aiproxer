package adapter_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/adapter"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/stretchr/testify/require"
)

// TestInvocationForExecute_NegotiatedStreamingDoesNotMaterializeLegacyBlob is the
// RED characterization for the deferred streaming connector boundary: a peer
// that negotiates the streaming blob feature must receive a descriptor and
// chunk frames, not a fully materialized text field in the start invocation.
func TestInvocationForExecute_NegotiatedStreamingDoesNotMaterializeLegacyBlob(t *testing.T) {
	t.Parallel()
	const text = "streamed legacy payload"
	blob, withdraw := blobfixture.New(t, text)
	defer withdraw()
	call := legacyTestCall()
	call.Messages[0].Parts[0].Text = ""
	call.Messages[0].Parts[0].TextBlob = blob

	neg := backendplugin.Negotiation{
		Compatible:      true,
		NegotiatedMinor: 12,
		EnabledFeatures: []string{"streaming_blobs_v1"},
	}
	inv, err := adapter.InvocationForExecute(call, testCand(), neg)
	require.NoError(t, err)
	require.Len(t, inv.Blobs, 1)
	require.NotNil(t, inv.Messages[0].Parts[0].Text)
	require.Empty(t, *inv.Messages[0].Parts[0].Text,
		"negotiated streaming peer must not receive a materialized %d-byte payload", len(text))
}
