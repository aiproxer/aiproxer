package openresponsescompat

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/stretchr/testify/require"
)

// Characterization: requireItemAuthority rejects non-item-authority calls
// with the Messages ValidationError and accepts item-authority calls.
// Call-extension admission is not performed here (it was never reachable);
// checkRequirements owns that gate downstream.
func TestRequireItemAuthority_authorityGuards(t *testing.T) {
	t.Parallel()

	nonItem := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("be brief")}}},
	}
	err := requireItemAuthority("test-backend", nonItem)
	require.Error(t, err)
	var validationErr *aipapi.ValidationError
	require.True(t, errors.As(err, &validationErr), "err=%v want ValidationError", err)
	require.Equal(t, "Messages", validationErr.Field)

	itemCall := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("be brief")}}},
		Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}},
		Extensions:   map[string]jsoncodec.RawMessage{"unsupported.example": jsoncodec.RawMessage(`"x"`)},
	}
	require.NoError(t, requireItemAuthority("test-backend", itemCall))
}
