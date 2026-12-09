package conversationprojection_test

// The empty-view projection carries no exclusion tag and no steering overlay, so
// no phase of it can consume a trajectory identity and it derives none. These
// tests pin what that path must keep identical to the identity-consuming path:
// rendering, clone/emptiness shape, evidence shape, validation failures, blob
// read/close failures and non-message item order.

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unrelatedNeverBackendTag is a valid identity no fixture message can carry, so
// the projection takes the identity-deriving path without excluding anything.
func unrelatedNeverBackendTag() conversationprojection.Tag {
	return conversationprojection.Tag{
		Identity: conversationprojection.MessageIdentity("v1:" + strings.Repeat("0", 64)),
		Reason:   "unanchored",
	}
}

func emptyViewLegacyCall(blob *aipapi.ContentBlob) aipapi.Call {
	userPart := aipapi.Part{Kind: aipapi.PartText, Text: "hello"}
	if blob != nil {
		userPart = aipapi.Part{Kind: aipapi.PartText, TextBlob: blob}
	}
	return aipapi.Call{
		Instructions: []aipapi.Message{textMessage(aipapi.RoleSystem, "directive")},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{userPart}},
			textMessage(aipapi.RoleAssistant, "hi"),
			textMessage(aipapi.RoleUser, "again"),
		},
	}
}

func emptyViewItemCall() aipapi.Call {
	return aipapi.Call{Items: []aipapi.Item{
		textItem(aipapi.RoleUser, "m1", "hello"),
		{
			Kind: aipapi.ItemKindToolCall, ID: "c1", Status: aipapi.ItemStatusCompleted,
			ToolCall: &aipapi.ToolCallItem{CallID: "call-1", Name: "read_file"},
		},
		{
			Kind: aipapi.ItemKindToolResult, ID: "r1", Status: aipapi.ItemStatusCompleted,
			ToolResult: &aipapi.ToolResultItem{CallID: "call-1", Name: "read_file", Output: "ok"},
		},
		textItem(aipapi.RoleAssistant, "m2", "done"),
		{
			Kind: aipapi.ItemKindItemReference, ID: "ref1", Status: aipapi.ItemStatusCompleted,
			Reference: &aipapi.ItemReference{ID: "m1"},
		},
	}}
}

// TestEmptyViewProjectionRendersLikeTheIdentityPath pins that skipping the digest
// changes nothing observable: the same call, cloned the same way, with the same
// evidence, for both authorities and for blob-backed content.
func TestEmptyViewProjectionRendersLikeTheIdentityPath(t *testing.T) {
	t.Parallel()
	blob, err := aipapi.NewContentBlob(identityBlobSource{text: "blob-backed", length: int64(len("blob-backed"))})
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		call aipapi.Call
	}{
		{name: "legacy", call: emptyViewLegacyCall(nil)},
		{name: "legacy spill", call: emptyViewLegacyCall(blob)},
		{name: "item", call: emptyViewItemCall()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			input := aipapi.CloneCall(tc.call)
			unhashed, unhashedEvidence, err := conversationprojection.Project(tc.call, conversationprojection.Snapshot{})
			require.NoError(t, err)
			hashed, hashedEvidence, err := conversationprojection.Project(tc.call, conversationprojection.Snapshot{
				NeverBackend: []conversationprojection.Tag{unrelatedNeverBackendTag()},
			})
			require.NoError(t, err)

			assert.Equal(t, tc.call, input, "projection must not mutate its input")
			assert.Equal(t, hashed, unhashed, "empty-view rendering must match the identity path")
			assert.Equal(t, hashedEvidence, unhashedEvidence, "empty-view evidence must match the identity path")
			assert.Equal(t, 0, unhashedEvidence.FilteredCount)
			assert.Equal(t, 0, unhashedEvidence.InjectedCount)

			filtered, err := conversationprojection.FilterNeverBackend(tc.call, conversationprojection.Snapshot{})
			require.NoError(t, err)
			assert.Equal(t, hashed, filtered, "FilterNeverBackend must match the identity path")

			// The renderer returns fresh region slices with the input element values.
			switch {
			case tc.call.HasItemAuthority():
				require.NotNil(t, filtered.Items)
				assert.Equal(t, tc.call.Items, filtered.Items)
			default:
				require.NotNil(t, filtered.Instructions)
				require.NotNil(t, filtered.Messages)
				assert.Equal(t, tc.call.Instructions, filtered.Instructions)
				assert.Equal(t, tc.call.Messages, filtered.Messages)
			}
			// Assigning into the returned region must not reach the input slice.
			if tc.call.HasItemAuthority() {
				filtered.Items[0] = aipapi.Item{}
				assert.Equal(t, "m1", tc.call.Items[0].ID)
			} else {
				filtered.Messages[0] = aipapi.Message{}
				assert.Equal(t, aipapi.RoleUser, tc.call.Messages[0].Role)
			}
		})
	}
}

// TestEmptyViewProjectionPreservesEmptyRegionPresence pins nil-versus-empty shape
// on the only empty-region input an item-authority call admits.
func TestEmptyViewProjectionPreservesEmptyRegionPresence(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{}, PreviousResponseID: "resp-earlier"}
	out, _, err := conversationprojection.Project(call, conversationprojection.Snapshot{})
	require.NoError(t, err)
	require.NotNil(t, out.Items, "projected item region stays present and empty")
	assert.Empty(t, out.Items)
	clone := aipapi.CloneCall(call)
	assert.Equal(t, clone.Instructions, out.Instructions)
	assert.Equal(t, clone.Messages, out.Messages)
	assert.Equal(t, "resp-earlier", out.PreviousResponseID)
}

// TestEmptyViewProjectionPreservesValidationFailures pins that an element whose
// atom cannot be normalized still fails closed, with the identical error and
// wrap, on the digest-free path.
func TestEmptyViewProjectionPreservesValidationFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		call   aipapi.Call
		target error
	}{
		{
			name: "legacy instruction role",
			call: aipapi.Call{
				Instructions: []aipapi.Message{{Role: "", Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "x"}}}},
				Messages:     []aipapi.Message{textMessage(aipapi.RoleUser, "ok")},
			},
			target: conversationprojection.ErrInvalidRole,
		},
		{
			name: "legacy message role",
			call: aipapi.Call{Messages: []aipapi.Message{
				textMessage(aipapi.RoleUser, "ok"),
				{Role: "", Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "x"}}},
			}},
			target: conversationprojection.ErrInvalidRole,
		},
		{
			name: "legacy empty message",
			call: aipapi.Call{Messages: []aipapi.Message{
				textMessage(aipapi.RoleUser, "ok"),
				{Role: aipapi.RoleAssistant},
			}},
			target: conversationprojection.ErrEmptyMessage,
		},
		{
			name: "item message role",
			call: aipapi.Call{Items: []aipapi.Item{
				textItem(aipapi.RoleUser, "m1", "ok"),
				{
					Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted,
					Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}},
				},
			}},
			target: conversationprojection.ErrInvalidRole,
		},
		{
			name: "item non-message variant on a message item",
			call: aipapi.Call{Items: []aipapi.Item{
				textItem(aipapi.RoleUser, "m1", "ok"),
				{
					Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
					Content:  []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "x"}},
					ToolCall: &aipapi.ToolCallItem{CallID: "call-1", Name: "read_file"},
				},
			}},
			target: conversationprojection.ErrNonMessageItem,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, unhashedErr := conversationprojection.FilterNeverBackend(tc.call, conversationprojection.Snapshot{})
			_, hashedErr := conversationprojection.FilterNeverBackend(tc.call, conversationprojection.Snapshot{
				NeverBackend: []conversationprojection.Tag{unrelatedNeverBackendTag()},
			})
			require.ErrorIs(t, unhashedErr, conversationprojection.ErrProjectionFailed)
			require.ErrorIs(t, unhashedErr, tc.target)
			require.Error(t, hashedErr)
			assert.Equal(t, hashedErr.Error(), unhashedErr.Error(),
				"empty-view validation must fail with the identity path's exact error")
		})
	}
}

// TestEmptyViewProjectionPreservesBlobErrors pins that spilled content is still
// read and closed once, so a source open or close failure is not silently skipped
// when the digest is not computed.
func TestEmptyViewProjectionPreservesBlobErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		source identityBlobSource
	}{
		{name: "open", source: identityBlobSource{openErr: true}},
		{name: "close", source: identityBlobSource{text: "x", length: 1, closeErr: true}},
		{name: "short read", source: identityBlobSource{text: "x", length: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			blob, err := aipapi.NewContentBlob(tc.source)
			require.NoError(t, err)
			call := emptyViewLegacyCall(blob)
			_, unhashedErr := conversationprojection.FilterNeverBackend(call, conversationprojection.Snapshot{})
			_, hashedErr := conversationprojection.FilterNeverBackend(call, conversationprojection.Snapshot{
				NeverBackend: []conversationprojection.Tag{unrelatedNeverBackendTag()},
			})
			require.ErrorIs(t, unhashedErr, aipapi.ErrContentBlobRead)
			require.Error(t, hashedErr)
			assert.Equal(t, hashedErr.Error(), unhashedErr.Error())
		})
	}
}

// TestEmptyViewProjectionKeepsItemOrderAndReferences pins that non-message items
// and item_reference cleanup stay untouched when there is no tag to remove.
func TestEmptyViewProjectionKeepsItemOrderAndReferences(t *testing.T) {
	t.Parallel()
	call := emptyViewItemCall()
	out, err := conversationprojection.FilterNeverBackend(call, conversationprojection.Snapshot{})
	require.NoError(t, err)
	require.Len(t, out.Items, len(call.Items))
	for i := range call.Items {
		assert.Equal(t, call.Items[i], out.Items[i])
	}
}

// TestEmptyTagSnapshotWithSteeringStillFiltersByIdentity guards the other half of
// the split: an empty tag set with active steering still needs trajectory
// identities for anchor resolution, so it keeps the deriving path and must not
// treat non-message items as unidentifiable.
func TestEmptyTagSnapshotWithSteeringStillFiltersByIdentity(t *testing.T) {
	t.Parallel()
	call := emptyViewItemCall()
	snap := conversationprojection.Snapshot{Steering: []conversationprojection.Overlay{{
		OverlayID:           "ov-stable",
		Revision:            1,
		SlotOrdinal:         1,
		Active:              true,
		Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleSystem, Text: "steer"},
		Placement:           conversationprojection.Placement{Kind: conversationprojection.PlacementStablePrefix},
		AnchorMissingPolicy: conversationprojection.AnchorStablePrefixFallback,
	}}}
	out, evidence, err := conversationprojection.Project(call, snap)
	require.NoError(t, err)
	require.Len(t, evidence.Provenance, 1)
	require.Len(t, out.Items, len(call.Items)+1)
	assert.Equal(t, 0, evidence.FilteredCount)
}
