package conversationprojection_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestMessageAnchor_ValidationAndString(t *testing.T) {
	t.Parallel()

	validID := conversationprojection.MessageIdentity("v1:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")

	tests := []struct {
		name      string
		anchor    conversationprojection.MessageAnchor
		wantValid bool
		wantStr   string
	}{
		{
			name: "valid 1st occurrence anchor",
			anchor: conversationprojection.MessageAnchor{
				Identity:   validID,
				Occurrence: 1,
			},
			wantValid: true,
			wantStr:   fmt.Sprintf("%s#1", validID),
		},
		{
			name: "valid 3rd occurrence anchor",
			anchor: conversationprojection.MessageAnchor{
				Identity:   validID,
				Occurrence: 3,
			},
			wantValid: true,
			wantStr:   fmt.Sprintf("%s#3", validID),
		},
		{
			name: "invalid 0 occurrence anchor",
			anchor: conversationprojection.MessageAnchor{
				Identity:   validID,
				Occurrence: 0,
			},
			wantValid: false,
		},
		{
			name: "invalid identity",
			anchor: conversationprojection.MessageAnchor{
				Identity:   "invalid-id",
				Occurrence: 1,
			},
			wantValid: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.anchor.Validate()
			if tc.wantValid {
				require.NoError(t, err)
				assert.Equal(t, tc.wantStr, tc.anchor.String())
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestMessageAnchor_RepeatedIdenticalMessagesAndOccurrenceOrdinals(t *testing.T) {
	t.Parallel()

	// 5 items with 3 identical "Hello" messages and 2 "World" messages interleaved
	helloItem := func(id string) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindMessage,
			ID:   id,
			Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "Hello"},
			},
		}
	}

	worldItem := func(id string) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindMessage,
			ID:   id,
			Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "World"},
			},
		}
	}

	items := []aipapi.Item{
		helloItem("item-1"), // Hello #1 (index 0)
		worldItem("item-2"), // World #1 (index 1)
		helloItem("item-3"), // Hello #2 (index 2)
		worldItem("item-4"), // World #2 (index 3)
		helloItem("item-5"), // Hello #3 (index 4)
	}

	anchors, err := conversationprojection.ComputeItemAnchors(items)
	require.NoError(t, err)
	require.Len(t, anchors, 5)

	helloID, err := conversationprojection.ItemIdentityOf(items[0])
	require.NoError(t, err)
	worldID, err := conversationprojection.ItemIdentityOf(items[1])
	require.NoError(t, err)

	// Verify occurrence ordinals
	assert.Equal(t, conversationprojection.MessageAnchor{Identity: helloID, Occurrence: 1}, anchors[0])
	assert.Equal(t, conversationprojection.MessageAnchor{Identity: worldID, Occurrence: 1}, anchors[1])
	assert.Equal(t, conversationprojection.MessageAnchor{Identity: helloID, Occurrence: 2}, anchors[2])
	assert.Equal(t, conversationprojection.MessageAnchor{Identity: worldID, Occurrence: 2}, anchors[3])
	assert.Equal(t, conversationprojection.MessageAnchor{Identity: helloID, Occurrence: 3}, anchors[4])

	// Test ItemAnchorAt
	anchor0, err := conversationprojection.ItemAnchorAt(items, 0)
	require.NoError(t, err)
	assert.Equal(t, conversationprojection.MessageAnchor{Identity: helloID, Occurrence: 1}, anchor0)

	anchor4, err := conversationprojection.ItemAnchorAt(items, 4)
	require.NoError(t, err)
	assert.Equal(t, conversationprojection.MessageAnchor{Identity: helloID, Occurrence: 3}, anchor4)

	// Test ResolveAnchor
	idx, found, err := conversationprojection.ResolveAnchor(items, conversationprojection.MessageAnchor{Identity: helloID, Occurrence: 1})
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, 0, idx)

	idx, found, err = conversationprojection.ResolveAnchor(items, conversationprojection.MessageAnchor{Identity: helloID, Occurrence: 2})
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, 2, idx)

	idx, found, err = conversationprojection.ResolveAnchor(items, conversationprojection.MessageAnchor{Identity: helloID, Occurrence: 3})
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, 4, idx)

	// Occurrence 4 does not exist -> found = false
	idx, found, err = conversationprojection.ResolveAnchor(items, conversationprojection.MessageAnchor{Identity: helloID, Occurrence: 4})
	require.NoError(t, err)
	assert.False(t, found)
	assert.Equal(t, -1, idx)
}

func TestMessageAnchor_CallAnchorsEquivalence(t *testing.T) {
	t.Parallel()

	// Enveloped call: instructions envelope plus enveloped items.
	instructions := []aipapi.Message{
		{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "System prompt"}}},
	}
	legacyMsgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "Hello"}}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "Hi there!"}}},
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "Hello"}}},
	}
	legacyCall := itemsCallFromMessages(instructions, legacyMsgs...)

	// Item authority call with exact same semantic messages
	itemCall := aipapi.Call{
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "System prompt"}}},
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "Hello"}}},
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "Hi there!"}}},
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "Hello"}}},
		},
	}

	legacyAnchors, err := conversationprojection.ComputeCallAnchors(legacyCall)
	require.NoError(t, err)

	itemAnchors, err := conversationprojection.ComputeCallAnchors(itemCall)
	require.NoError(t, err)

	require.Len(t, legacyAnchors, 4)
	require.Len(t, itemAnchors, 4)
	assert.Equal(t, legacyAnchors, itemAnchors, "enveloped and item call anchors must match exactly")
	envelopeCall := aipapi.Call{Instructions: instructions, Items: itemCall.Items[1:]}
	envelopeAnchors, err := conversationprojection.ComputeCallAnchors(envelopeCall)
	require.NoError(t, err)
	assert.Equal(t, legacyAnchors, envelopeAnchors, "explicit envelope participates in the same occurrence domain")
	assert.Equal(t, uint32(1), itemAnchors[1].Occurrence)
	assert.Equal(t, uint32(2), itemAnchors[3].Occurrence)
	assert.Equal(t, itemAnchors[1].Identity, itemAnchors[3].Identity)
}

func TestMessageAnchor_InstructionOnlyEnvelopeKeepsPinnedV1Identity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		role aipapi.Role
		id   conversationprojection.MessageIdentity
	}{
		{aipapi.RoleSystem, "v1:426acae3ed09c79038f72a7394ed6b4c24da2b311c7da56f84dfbb04032312fb"},
		{aipapi.RoleDeveloper, "v1:8560130c3cf7854f71926f22b4db4f15bb666e045ea03a9ae5be797c20834ae8"},
	} {
		t.Run(string(tc.role), func(t *testing.T) {
			msg := textMessage(tc.role, "You are concise.")
			envelope := aipapi.Call{Instructions: []aipapi.Message{msg}, Items: []aipapi.Item{}, PreviousResponseID: "resp-earlier"}
			embedded := aipapi.Call{Items: []aipapi.Item{textItem(tc.role, "instruction", "You are concise.")}}
			want := []conversationprojection.MessageAnchor{{Identity: tc.id, Occurrence: 1}}
			for _, call := range []aipapi.Call{envelope, embedded, {Instructions: []aipapi.Message{msg}}} {
				got, err := conversationprojection.ComputeCallAnchors(call)
				require.NoError(t, err)
				assert.Equal(t, want, got)
			}
		})
	}
}

func TestMessageAnchor_EnvelopeReassertionUsesExistingRegionLineage(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"envelope", "history_duplicate", "envelope_occurrence_drift", "ambiguous_envelope"} {
		t.Run(name, func(t *testing.T) {
			call := aipapi.Call{
				Instructions: []aipapi.Message{textMessage(aipapi.RoleSystem, "You are concise.")},
				Items:        []aipapi.Item{textItem(aipapi.RoleSystem, "inline", "You are concise."), textItem(aipapi.RoleUser, "user", "hello")},
			}
			anchor := conversationprojection.MessageAnchor{Identity: "v1:426acae3ed09c79038f72a7394ed6b4c24da2b311c7da56f84dfbb04032312fb", Occurrence: 1}
			switch name {
			case "history_duplicate", "envelope_occurrence_drift":
				anchor.Occurrence = 2
			case "ambiguous_envelope":
				call.Instructions = append(call.Instructions, textMessage(aipapi.RoleSystem, "another directive"))
				call.Items = call.Items[1:]
			}
			snap := snapshotWithTagsAndOverlays(nil, []conversationprojection.Overlay{{
				OverlayID: "steer", Active: true, SlotOrdinal: 1,
				Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleSystem, Text: "steering"},
				Placement:           conversationprojection.Placement{Kind: conversationprojection.PlacementAfterMessage, Anchor: &anchor},
				AnchorMissingPolicy: conversationprojection.AnchorFailClosed,
			}})
			projected, evidence, err := conversationprojection.Project(call, snap)
			require.NoError(t, err)
			late := aipapi.CloneCall(projected)
			if name == "history_duplicate" {
				late.Items[0].Content[0].Text = "rewritten"
			} else {
				late.Instructions[0].Parts[0].Text = "rewritten"
			}
			reasserted, finalEvidence, err := conversationprojection.Reassert(late, snap, evidence.Provenance, call)
			if name == "ambiguous_envelope" {
				require.ErrorIs(t, err, conversationprojection.ErrAnchorMissing, "equal-shaped envelope slots cannot prove a rewritten boundary")
				return
			}
			require.NoError(t, err)
			assert.Empty(t, finalEvidence.Fallbacks)
			require.Len(t, finalEvidence.Provenance, 1)
			if name == "envelope_occurrence_drift" {
				assert.Equal(t, anchor.Identity, finalEvidence.Provenance[0].ResolvedAnchor.Identity)
				assert.Equal(t, uint32(1), finalEvidence.Provenance[0].ResolvedAnchor.Occurrence)
			} else {
				assert.NotEqual(t, anchor.Identity, finalEvidence.Provenance[0].ResolvedAnchor.Identity)
			}
			if name == "history_duplicate" || name == "envelope_occurrence_drift" {
				require.Len(t, reasserted.Instructions, 1)
				assert.Equal(t, "steering", reasserted.Items[1].Content[0].Text)
			} else {
				require.Len(t, reasserted.Instructions, 2)
				assert.Equal(t, "steering", reasserted.Instructions[1].Parts[0].Text)
				assert.Equal(t, "You are concise.", reasserted.Items[0].Content[0].Text, "do not carry to the now-first exact history duplicate")
			}
			require.NoError(t, conversationprojection.VerifyOrderedProjection(reasserted, snap, finalEvidence.Provenance))
		})
	}
}

func TestMessageAnchor_NegativesAndNonMessageItems(t *testing.T) {
	t.Parallel()

	mixedItems := []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "Run tool"}}},
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "bash"}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "bash", Output: "done"}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "Done!"}}},
	}

	// Asking for anchor of non-message item at index 1 (tool call) must return ErrNonMessageItem
	_, err := conversationprojection.ItemAnchorAt(mixedItems, 1)
	require.ErrorIs(t, err, conversationprojection.ErrNonMessageItem)

	// Asking for anchor of non-message item at index 2 (tool result) must return ErrNonMessageItem
	_, err = conversationprojection.ItemAnchorAt(mixedItems, 2)
	require.ErrorIs(t, err, conversationprojection.ErrNonMessageItem)

	// Index out of bounds
	_, err = conversationprojection.ItemAnchorAt(mixedItems, 10)
	require.Error(t, err)

	_, err = conversationprojection.ItemAnchorAt(mixedItems, -1)
	require.Error(t, err)
}

func TestMessageAnchor_NoPlaintextInString(t *testing.T) {
	t.Parallel()

	validID := conversationprojection.MessageIdentity("v1:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
	anchor := conversationprojection.MessageAnchor{
		Identity:   validID,
		Occurrence: 2,
	}

	str := anchor.String()
	assert.False(t, strings.Contains(str, "Hello"), "anchor string must only contain digest and ordinal")
	assert.Equal(t, fmt.Sprintf("%s#2", validID), str)
}
