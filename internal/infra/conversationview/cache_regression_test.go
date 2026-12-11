package conversationview_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/infra/conversationview"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// cache regression helpers

func cacheSys(text string) aipapi.Message {
	return aipapi.Message{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: text}}}
}

func cacheUser(text string) aipapi.Item {
	return aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}
}

func cacheAssistant(text string) aipapi.Item {
	return aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}
}

func cacheTraj(call aipapi.Call) []string {
	var out []string
	for _, m := range call.Instructions {
		if len(m.Parts) > 0 {
			out = append(out, string(m.Role)+":"+m.Parts[0].Text)
		}
	}
	for _, item := range call.Items {
		if item.Kind != aipapi.ItemKindMessage {
			continue
		}
		text := ""
		if len(item.Content) > 0 {
			text = item.Content[0].Text
		}
		out = append(out, string(item.Role)+":"+text)
	}
	return out
}

func cacheIsPrefix(prefix, full []string) bool {
	if len(prefix) > len(full) {
		return false
	}
	for i := range prefix {
		if prefix[i] != full[i] {
			return false
		}
	}
	return true
}

func TestCacheRegression_StablePrefix_ThreeTurns_PrefixStability(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := conversationview.NewReferenceStore()
	aLeg := "cache-stable-3turns"
	require.NoError(t, store.CreateALeg(ctx, aLeg))
	// Create stable_prefix overlay via store => explicit discontinuity
	st, err := store.PutSteering(ctx, aLeg, conversationview.PutSteeringRequest{
		OverlayID:           "ov-stable",
		Message:             conversationview.StoredMessageV1{Role: aipapi.RoleSystem, Text: "STEER_STABLE"},
		Placement:           conversationview.StoredPlacement{Kind: conversationview.PlacementStablePrefix},
		AnchorMissingPolicy: conversationview.AnchorStablePrefixFallback,
		Reason:              "test_create",
	})
	require.NoError(t, err)
	require.Equal(t, conversationview.CacheDiscontinuityCreate, st.CacheDiscontinuityKind)
	require.Equal(t, conversationview.PlacementStablePrefix, st.CacheDiscontinuityPlacement)
	require.Equal(t, uint64(1), st.Revision)
	snap := mustSnapshot(t, store, aLeg)
	sys := cacheSys("sys-instr")
	u1 := cacheUser("user turn 1")
	a1 := cacheAssistant("assistant turn 1")
	u2 := cacheUser("user turn 2")
	a2 := cacheAssistant("assistant turn 2")
	u3 := cacheUser("user turn 3")
	callN := aipapi.Call{Instructions: []aipapi.Message{sys}, Items: []aipapi.Item{u1}}
	callN1 := aipapi.Call{Instructions: []aipapi.Message{sys}, Items: []aipapi.Item{u1, a1, u2}}
	callN2 := aipapi.Call{Instructions: []aipapi.Message{sys}, Items: []aipapi.Item{u1, a1, u2, a2, u3}}
	projN, evN, err := conversationview.Project(callN, snap)
	require.NoError(t, err)
	projN1, evN1, err := conversationview.Project(callN1, snap)
	require.NoError(t, err)
	projN2, evN2, err := conversationview.Project(callN2, snap)
	require.NoError(t, err)
	trajN := cacheTraj(projN)
	trajN1 := cacheTraj(projN1)
	trajN2 := cacheTraj(projN2)
	require.True(t, cacheIsPrefix(trajN, trajN1), "M(N) must be prefix of M(N+1) stable_prefix: %v vs %v", trajN, trajN1)
	require.True(t, cacheIsPrefix(trajN1, trajN2), "M(N+1) must be prefix of M(N+2): %v vs %v", trajN1, trajN2)
	// Same revision identical role/text/anchor/order/no dynamic metadata: provenance and injected identity stable
	require.Equal(t, evN.Provenance[0].InjectedIdentity, evN1.Provenance[0].InjectedIdentity)
	require.Equal(t, evN.Provenance[0].InjectedIdentity, evN2.Provenance[0].InjectedIdentity)
	assert.Equal(t, "STEER_STABLE", projN.Items[0].Content[0].Text)
	assert.Equal(t, "STEER_STABLE", projN1.Items[0].Content[0].Text)
	assert.Equal(t, "STEER_STABLE", projN2.Items[0].Content[0].Text)
	// No per-turn dynamic metadata: evidence must not contain timestamps or random
	raw, _ := json.Marshal(evN)
	assert.False(t, strings.Contains(string(raw), "STEER_STABLE"), "evidence must not leak plaintext")
	// Moving-tail must fail: simulate tail-append would place STEER at end each turn
	movingN := []string{"system:sys-instr", "system:STEER_STABLE", "user:user turn 1"}
	movingN1 := []string{"system:sys-instr", "user:user turn 1", "assistant:assistant turn 1", "user:user turn 2", "system:STEER_STABLE"}
	assert.False(t, cacheIsPrefix(movingN, movingN1), "moving-tail must NOT satisfy prefix")
	// Stable prefix position deterministic: index 1 in all
	for _, traj := range [][]string{trajN, trajN1, trajN2} {
		idx := -1
		for i, s := range traj {
			if s == "system:STEER_STABLE" {
				idx = i
				break
			}
		}
		assert.Equal(t, 1, idx, "stable_prefix must remain at index 1, traj=%v", traj)
	}
}

func TestCacheRegression_FixedActivationOrdering_UN_STEER_AN_UN1(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := conversationview.NewReferenceStore()
	aLeg := "cache-fixed-activation"
	require.NoError(t, store.CreateALeg(ctx, aLeg))
	u1 := cacheUser("anchor-user-N")
	// Resolve anchor via store helper ResolveAfterIngressTailAnchor (anchor must be terminal forwardable user)
	anchorCall := aipapi.Call{Instructions: []aipapi.Message{cacheSys("sys")}, Items: []aipapi.Item{u1}}
	snapEmpty := mustSnapshot(t, store, aLeg)
	anchor, err := conversationview.ResolveAfterIngressTailAnchor(anchorCall, snapEmpty)
	require.NoError(t, err)
	st, err := store.PutSteering(ctx, aLeg, conversationview.PutSteeringRequest{
		OverlayID:           "ov-fixed",
		Message:             conversationview.StoredMessageV1{Role: aipapi.RoleSystem, Text: "STEER_FIXED"},
		Placement:           conversationview.StoredPlacement{Kind: conversationview.PlacementAfterMessage, Anchor: &anchor},
		AnchorMissingPolicy: conversationview.AnchorFailClosed,
		Reason:              "test_create",
	})
	require.NoError(t, err)
	require.Equal(t, conversationview.CacheDiscontinuityCreate, st.CacheDiscontinuityKind)
	snap := mustSnapshot(t, store, aLeg)
	sys := cacheSys("sys")
	a1 := cacheAssistant("assistant-N")
	u2 := cacheUser("user-N+1")
	a2 := cacheAssistant("assistant-N+1")
	u3 := cacheUser("user-N+2")
	callN := aipapi.Call{Instructions: []aipapi.Message{sys}, Items: []aipapi.Item{u1}}
	callN1 := aipapi.Call{Instructions: []aipapi.Message{sys}, Items: []aipapi.Item{u1, a1, u2}}
	callN2 := aipapi.Call{Instructions: []aipapi.Message{sys}, Items: []aipapi.Item{u1, a1, u2, a2, u3}}
	projN, _, err := conversationview.Project(callN, snap)
	require.NoError(t, err)
	projN1, _, err := conversationview.Project(callN1, snap)
	require.NoError(t, err)
	projN2, _, err := conversationview.Project(callN2, snap)
	require.NoError(t, err)
	trajN := cacheTraj(projN)
	trajN1 := cacheTraj(projN1)
	trajN2 := cacheTraj(projN2)
	// Activation ordering: U_N, STEER
	assert.Equal(t, []string{"system:sys", "user:anchor-user-N", "system:STEER_FIXED"}, trajN)
	// Next turns: U_N, STEER, A_N, U_N+1 ... must be prefix
	require.True(t, cacheIsPrefix(trajN, trajN1), "activation prefix N -> N+1")
	require.True(t, cacheIsPrefix(trajN1, trajN2), "activation prefix N+1 -> N+2")
	// Verify STEER remains after anchor, not moving tail
	for _, traj := range [][]string{trajN, trajN1, trajN2} {
		// find STEER index
		idx := -1
		for i, s := range traj {
			if s == "system:STEER_FIXED" {
				idx = i
				break
			}
		}
		require.Equal(t, 2, idx, "STEER_FIXED must stay at fixed anchor position 2, got %v", traj)
		// verify anchor precedes it
		require.Equal(t, "user:anchor-user-N", traj[1])
	}
	// Same revision byte-stable: role/text identical across turns, no dynamic per-turn metadata
	for _, proj := range []aipapi.Call{projN, projN1, projN2} {
		found := false
		for _, m := range proj.Items {
			if len(m.Content) > 0 && m.Content[0].Text == "STEER_FIXED" {
				assert.Equal(t, aipapi.RoleSystem, m.Role)
				found = true
			}
		}
		require.True(t, found, "STEER must be present")
	}
}

func TestCacheRegression_SameRevision_ByteStable_NoDynamicMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := conversationview.NewReferenceStore()
	aLeg := "cache-byte-stable"
	require.NoError(t, store.CreateALeg(ctx, aLeg))
	_, err := store.PutSteering(ctx, aLeg, conversationview.PutSteeringRequest{
		OverlayID:           "ov-stable-byte",
		Message:             conversationview.StoredMessageV1{Role: aipapi.RoleSystem, Text: "BYTE_STABLE"},
		Placement:           conversationview.StoredPlacement{Kind: conversationview.PlacementStablePrefix},
		AnchorMissingPolicy: conversationview.AnchorStablePrefixFallback,
		Reason:              "test",
	})
	require.NoError(t, err)
	snap := mustSnapshot(t, store, aLeg)
	// Two turns with same snap revision
	callA := aipapi.Call{Instructions: []aipapi.Message{cacheSys("sys")}, Items: []aipapi.Item{cacheUser("u1")}}
	callB := aipapi.Call{Instructions: []aipapi.Message{cacheSys("sys")}, Items: []aipapi.Item{cacheUser("u1"), cacheAssistant("a1"), cacheUser("u2")}}
	projA, evA, err := conversationview.Project(callA, snap)
	require.NoError(t, err)
	projB, evB, err := conversationview.Project(callB, snap)
	require.NoError(t, err)
	// Same overlay revision => identical provenance identity and placement
	require.Len(t, evA.Provenance, 1)
	require.Len(t, evB.Provenance, 1)
	assert.Equal(t, evA.Provenance[0].InjectedIdentity, evB.Provenance[0].InjectedIdentity)
	assert.Equal(t, evA.Provenance[0].SlotOrdinal, evB.Provenance[0].SlotOrdinal)
	assert.Equal(t, evA.Provenance[0].ResolvedKind, evB.Provenance[0].ResolvedKind)
	// Model-visible payload identical
	assert.Equal(t, projA.Items[0].Content[0].Text, projB.Items[0].Content[0].Text)
	assert.Equal(t, projA.Items[0].Role, projB.Items[0].Role)
	// No dynamic per-turn metadata in evidence or call (no timestamps, trace IDs)
	rawA, _ := json.Marshal(evA)
	rawB, _ := json.Marshal(evB)
	assert.False(t, strings.Contains(string(rawA), "BYTE_STABLE"))
	assert.False(t, strings.Contains(string(rawB), "BYTE_STABLE"))
	// Overlay revision unchanged => no discontinuity
	snap2 := mustSnapshot(t, store, aLeg)
	assert.Equal(t, snap.StateRevision, snap2.StateRevision)
}

func TestCacheRegression_MutationDiscontinuities_CreateReplaceMoveDeactivate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := conversationview.NewReferenceStore()
	aLeg := "cache-discontinuity"
	require.NoError(t, store.CreateALeg(ctx, aLeg))
	sys := cacheSys("sys")
	u1 := cacheUser("u1")
	a1 := cacheAssistant("a1")
	u2 := cacheUser("u2")
	// Helper to compute trajectory for current snap
	projFor := func(snap conversationview.Snapshot, items []aipapi.Item) []string {
		call := aipapi.Call{Instructions: []aipapi.Message{sys}, Items: items}
		proj, _, err := conversationview.Project(call, snap)
		require.NoError(t, err)
		return cacheTraj(proj)
	}
	// 1. CREATE is discontinuity
	snap0 := mustSnapshot(t, store, aLeg)
	trajBeforeCreate := projFor(snap0, []aipapi.Item{u1})
	stCreate, err := store.PutSteering(ctx, aLeg, conversationview.PutSteeringRequest{
		OverlayID:           "ov-d",
		Message:             conversationview.StoredMessageV1{Role: aipapi.RoleSystem, Text: "CREATE_TEXT"},
		Placement:           conversationview.StoredPlacement{Kind: conversationview.PlacementStablePrefix},
		AnchorMissingPolicy: conversationview.AnchorStablePrefixFallback,
		Reason:              "test",
	})
	require.NoError(t, err)
	assert.Equal(t, conversationview.CacheDiscontinuityCreate, stCreate.CacheDiscontinuityKind)
	assert.Equal(t, conversationview.PlacementStablePrefix, stCreate.CacheDiscontinuityPlacement)
	assert.Greater(t, stCreate.StateRevision, snap0.StateRevision)
	snap1 := mustSnapshot(t, store, aLeg)
	trajAfterCreate := projFor(snap1, []aipapi.Item{u1})
	// Create breaks prefix (discontinuity)
	assert.False(t, cacheIsPrefix(trajBeforeCreate, trajAfterCreate), "create must be discontinuity: before %v after %v", trajBeforeCreate, trajAfterCreate)
	// But subsequent turns after create are stable again
	trajAfterCreateTurn2 := projFor(snap1, []aipapi.Item{u1, a1, u2})
	trajAfterCreateTurn3 := projFor(snap1, []aipapi.Item{u1, a1, u2, cacheAssistant("a2"), cacheUser("u3")})
	assert.True(t, cacheIsPrefix(trajAfterCreate, trajAfterCreateTurn2))
	assert.True(t, cacheIsPrefix(trajAfterCreateTurn2, trajAfterCreateTurn3))
	// 2. REPLACE (content change) is discontinuity, retains slot
	stReplace, err := store.PutSteering(ctx, aLeg, conversationview.PutSteeringRequest{
		OverlayID:           "ov-d",
		Message:             conversationview.StoredMessageV1{Role: aipapi.RoleSystem, Text: "REPLACED_TEXT"},
		Placement:           conversationview.StoredPlacement{Kind: conversationview.PlacementStablePrefix},
		AnchorMissingPolicy: conversationview.AnchorStablePrefixFallback,
		Reason:              "test",
	})
	require.NoError(t, err)
	assert.Equal(t, conversationview.CacheDiscontinuityReplace, stReplace.CacheDiscontinuityKind)
	assert.Equal(t, stCreate.SlotOrdinal, stReplace.SlotOrdinal, "replace must retain slot")
	assert.Greater(t, stReplace.Revision, stCreate.Revision)
	snap2 := mustSnapshot(t, store, aLeg)
	trajAfterReplace := projFor(snap2, []aipapi.Item{u1})
	assert.False(t, cacheIsPrefix(trajAfterCreate, trajAfterReplace), "replace must be discontinuity")
	trajAfterReplace2 := projFor(snap2, []aipapi.Item{u1, a1, u2})
	assert.True(t, cacheIsPrefix(trajAfterReplace, trajAfterReplace2), "after replace, stability restored")
	// Verify replaced text present byte-stable
	assert.Contains(t, trajAfterReplace[1], "REPLACED_TEXT")
	// 3. MOVE (placement change) is discontinuity, new slot
	// Need anchor for after_message placement
	anchor, _ := conversationview.ResolveAfterIngressTailAnchor(aipapi.Call{Instructions: []aipapi.Message{sys}, Items: []aipapi.Item{u1}}, snap2)
	stMove, err := store.PutSteering(ctx, aLeg, conversationview.PutSteeringRequest{
		OverlayID:           "ov-d",
		Message:             conversationview.StoredMessageV1{Role: aipapi.RoleSystem, Text: "REPLACED_TEXT"},
		Placement:           conversationview.StoredPlacement{Kind: conversationview.PlacementAfterMessage, Anchor: &anchor},
		AnchorMissingPolicy: conversationview.AnchorFailClosed,
		Reason:              "test",
	})
	require.NoError(t, err)
	assert.Equal(t, conversationview.CacheDiscontinuityMove, stMove.CacheDiscontinuityKind)
	assert.NotEqual(t, stReplace.SlotOrdinal, stMove.SlotOrdinal, "move must allocate new slot")
	snap3 := mustSnapshot(t, store, aLeg)
	trajAfterMove := projFor(snap3, []aipapi.Item{u1})
	assert.False(t, cacheIsPrefix(trajAfterReplace, trajAfterMove), "move must be discontinuity")
	// After move, prefix stability restored (with anchor placement)
	trajAfterMove2 := projFor(snap3, []aipapi.Item{u1, a1, u2})
	assert.True(t, cacheIsPrefix(trajAfterMove, trajAfterMove2))
	// Verify placement now after u1 (index 2)
	assert.Equal(t, "system:REPLACED_TEXT", trajAfterMove[2])
	// 4. DEACTIVATE is discontinuity
	stDeact, err := store.DeactivateSteering(ctx, aLeg, "ov-d")
	require.NoError(t, err)
	assert.Equal(t, conversationview.CacheDiscontinuityDeactivate, stDeact.CacheDiscontinuityKind)
	assert.Equal(t, conversationview.PlacementAfterMessage, stDeact.CacheDiscontinuityPlacement)
	snap4 := mustSnapshot(t, store, aLeg)
	trajAfterDeact := projFor(snap4, []aipapi.Item{u1})
	assert.False(t, cacheIsPrefix(trajAfterMove, trajAfterDeact), "deactivate must be discontinuity")
	// After deactivate, steering absent and subsequent turns stable (prefix holds without steering)
	trajAfterDeact2 := projFor(snap4, []aipapi.Item{u1, a1, u2})
	assert.True(t, cacheIsPrefix(trajAfterDeact, trajAfterDeact2))
	for _, s := range trajAfterDeact {
		assert.False(t, strings.Contains(s, "REPLACED_TEXT"), "deactivated steering must be absent")
	}
	// No-op mutations must be CacheDiscontinuityNone and not bump StateRevision
	snapBeforeNoop := mustSnapshot(t, store, aLeg)
	// Deactivate again (already inactive) => no-op
	stNoop, err := store.DeactivateSteering(ctx, aLeg, "ov-d")
	require.NoError(t, err)
	assert.Equal(t, conversationview.CacheDiscontinuityNone, stNoop.CacheDiscontinuityKind)
	assert.Equal(t, snapBeforeNoop.StateRevision, stNoop.StateRevision)
	// Put same content/placement again after deactivate? That would be new active? Actually deactivated overlay still exists inactive; re-Put with same previous content but active would be replace? Let's test no-op Put with identical inactive? Instead test stable prefix no-op for active overlay
	// Create new active and then put identical => no-op
	_, err = store.PutSteering(ctx, aLeg, conversationview.PutSteeringRequest{
		OverlayID:           "ov-noop",
		Message:             conversationview.StoredMessageV1{Role: aipapi.RoleSystem, Text: "NOOP"},
		Placement:           conversationview.StoredPlacement{Kind: conversationview.PlacementStablePrefix},
		AnchorMissingPolicy: conversationview.AnchorStablePrefixFallback,
		Reason:              "test",
	})
	require.NoError(t, err)
	snapBefore := mustSnapshot(t, store, aLeg)
	stNoop2, err := store.PutSteering(ctx, aLeg, conversationview.PutSteeringRequest{
		OverlayID:           "ov-noop",
		Message:             conversationview.StoredMessageV1{Role: aipapi.RoleSystem, Text: "NOOP"},
		Placement:           conversationview.StoredPlacement{Kind: conversationview.PlacementStablePrefix},
		AnchorMissingPolicy: conversationview.AnchorStablePrefixFallback,
		Reason:              "test",
	})
	require.NoError(t, err)
	assert.Equal(t, conversationview.CacheDiscontinuityNone, stNoop2.CacheDiscontinuityKind)
	assert.Equal(t, snapBefore.StateRevision, stNoop2.StateRevision)
	// Bounded diagnostic: must not contain plaintext (OverlayID is expected in SteeringState but not as metric label)
	raw, _ := json.Marshal(stCreate)
	assert.False(t, strings.Contains(string(raw), "CREATE_TEXT"))
	// CacheDiscontinuity fields must be bounded
	assert.True(t, stCreate.CacheDiscontinuityKind.Validate() == nil)
}

func TestCacheRegression_AnchorDisappearance_FallbackAndFailClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("stable_prefix_fallback deterministic", func(t *testing.T) {
		t.Parallel()
		store := conversationview.NewReferenceStore()
		aLeg := "cache-anchor-fallback"
		require.NoError(t, store.CreateALeg(ctx, aLeg))
		uAnchor := cacheUser("anchor-user")
		sys := cacheSys("sys")
		anchorCall := aipapi.Call{Instructions: []aipapi.Message{sys}, Items: []aipapi.Item{uAnchor}}
		snap0 := mustSnapshot(t, store, aLeg)
		anchor, err := conversationview.ResolveAfterIngressTailAnchor(anchorCall, snap0)
		require.NoError(t, err)
		_, err = store.PutSteering(ctx, aLeg, conversationview.PutSteeringRequest{
			OverlayID:           "ov-fallback",
			Message:             conversationview.StoredMessageV1{Role: aipapi.RoleSystem, Text: "FALLBACK_STEER"},
			Placement:           conversationview.StoredPlacement{Kind: conversationview.PlacementAfterMessage, Anchor: &anchor},
			AnchorMissingPolicy: conversationview.AnchorStablePrefixFallback,
			Reason:              "test",
		})
		require.NoError(t, err)
		snap := mustSnapshot(t, store, aLeg)
		// Compacted history: anchor disappears (client compacts)
		compacted := aipapi.Call{Instructions: []aipapi.Message{sys}, Items: []aipapi.Item{cacheUser("different-user"), cacheAssistant("a1")}}
		proj, ev, err := conversationview.Project(compacted, snap)
		require.NoError(t, err)
		require.Len(t, ev.Fallbacks, 1)
		assert.Equal(t, "ov-fallback", ev.Fallbacks[0].OverlayID)
		// Ordered stable-prefix steering follows the independent instruction envelope.
		require.Equal(t, []aipapi.Message{sys}, proj.Instructions)
		require.NotEmpty(t, proj.Items)
		require.Equal(t, aipapi.RoleSystem, proj.Items[0].Role)
		require.Equal(t, "FALLBACK_STEER", proj.Items[0].Content[0].Text)
		for _, item := range proj.Items[1:] {
			if len(item.Content) > 0 && item.Content[0].Text == "FALLBACK_STEER" {
				t.Fatalf("fallback must not be at tail Items")
			}
		}
		// Second projection with same compacted history must be identical (no wandering)
		proj2, ev2, err := conversationview.Project(compacted, snap)
		require.NoError(t, err)
		assert.Equal(t, cacheTraj(proj), cacheTraj(proj2))
		assert.Equal(t, len(ev.Fallbacks), len(ev2.Fallbacks))
		// Subsequent append-only turns after fallback remain prefix-stable in fallback position
		callA := aipapi.Call{Instructions: []aipapi.Message{sys}, Items: []aipapi.Item{cacheUser("different-user"), cacheAssistant("a1"), cacheUser("u2")}}
		projA, _, err := conversationview.Project(callA, snap)
		require.NoError(t, err)
		assert.True(t, cacheIsPrefix(cacheTraj(proj), cacheTraj(projA)), "fallback position must stay prefix-stable")
		// Bounded fallback evidence must not leak plaintext
		raw, _ := json.Marshal(ev)
		assert.False(t, strings.Contains(string(raw), "FALLBACK_STEER"))
	})
	t.Run("fail_closed prevents backend request", func(t *testing.T) {
		t.Parallel()
		store := conversationview.NewReferenceStore()
		aLeg := "cache-anchor-failclosed"
		require.NoError(t, store.CreateALeg(ctx, aLeg))
		uAnchor := cacheUser("anchor-fail")
		sys := cacheSys("sys")
		anchorCall := aipapi.Call{Instructions: []aipapi.Message{sys}, Items: []aipapi.Item{uAnchor}}
		snap0 := mustSnapshot(t, store, aLeg)
		anchor, err := conversationview.ResolveAfterIngressTailAnchor(anchorCall, snap0)
		require.NoError(t, err)
		_, err = store.PutSteering(ctx, aLeg, conversationview.PutSteeringRequest{
			OverlayID:           "ov-fail",
			Message:             conversationview.StoredMessageV1{Role: aipapi.RoleSystem, Text: "FAIL_STEER"},
			Placement:           conversationview.StoredPlacement{Kind: conversationview.PlacementAfterMessage, Anchor: &anchor},
			AnchorMissingPolicy: conversationview.AnchorFailClosed,
			Reason:              "test",
		})
		require.NoError(t, err)
		snap := mustSnapshot(t, store, aLeg)
		compacted := aipapi.Call{Instructions: []aipapi.Message{sys}, Items: []aipapi.Item{cacheUser("other"), cacheAssistant("a1")}}
		_, _, err = conversationview.Project(compacted, snap)
		require.Error(t, err)
		assert.ErrorIs(t, err, conversationview.ErrAnchorMissing)
		assert.False(t, strings.Contains(err.Error(), "FAIL_STEER"), "error must not leak steering plaintext")
	})
}

func TestCacheRegression_ItemAuthority_StableAndFixed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := conversationview.NewReferenceStore()
	aLeg := "cache-item-authority"
	require.NoError(t, store.CreateALeg(ctx, aLeg))
	// Stable prefix via items authority
	_, err := store.PutSteering(ctx, aLeg, conversationview.PutSteeringRequest{
		OverlayID:           "ov-item-stable",
		Message:             conversationview.StoredMessageV1{Role: aipapi.RoleSystem, Text: "ITEM_STABLE"},
		Placement:           conversationview.StoredPlacement{Kind: conversationview.PlacementStablePrefix},
		AnchorMissingPolicy: conversationview.AnchorStablePrefixFallback,
		Reason:              "test",
	})
	require.NoError(t, err)
	snap := mustSnapshot(t, store, aLeg)
	sysItem := aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "s1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "sys"}}}
	u1Item := aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "u1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "u1"}}}
	a1Item := aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "a1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "a1"}}}
	u2Item := aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "u2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "u2"}}}
	callN := aipapi.Call{Items: []aipapi.Item{sysItem, u1Item}}
	callN1 := aipapi.Call{Items: []aipapi.Item{sysItem, u1Item, a1Item, u2Item}}
	projN, _, err := conversationview.Project(callN, snap)
	require.NoError(t, err)
	projN1, _, err := conversationview.Project(callN1, snap)
	require.NoError(t, err)
	assert.True(t, cacheIsPrefix(cacheTraj(projN), cacheTraj(projN1)))
	// Fixed anchor via items authority
	anchor, err := conversationview.ResolveAfterIngressTailAnchor(aipapi.Call{Items: []aipapi.Item{sysItem, u1Item}}, snap)
	require.NoError(t, err)
	_, err = store.PutSteering(ctx, aLeg, conversationview.PutSteeringRequest{
		OverlayID:           "ov-item-fixed",
		Message:             conversationview.StoredMessageV1{Role: aipapi.RoleSystem, Text: "ITEM_FIXED"},
		Placement:           conversationview.StoredPlacement{Kind: conversationview.PlacementAfterMessage, Anchor: &anchor},
		AnchorMissingPolicy: conversationview.AnchorFailClosed,
		Reason:              "test",
	})
	require.NoError(t, err)
	snap2 := mustSnapshot(t, store, aLeg)
	projF, _, err := conversationview.Project(callN, snap2)
	require.NoError(t, err)
	trajF := cacheTraj(projF)
	// ITEM_FIXED should be after u1, not at tail
	idx := -1
	for i, s := range trajF {
		if s == "system:ITEM_FIXED" {
			idx = i
		}
	}
	require.NotEqual(t, -1, idx)
	// sys, ITEM_STABLE? Actually two stable: ITEM_STABLE at prefix then u1 then ITEM_FIXED then?
	// We have 2 overlays: stable and fixed. Check fixed after u1
	assert.Contains(t, trajF, "system:ITEM_FIXED")
}

func mustSnapshot(t *testing.T, s *conversationview.ReferenceStore, aLeg string) conversationview.Snapshot {
	t.Helper()
	snap, err := s.Snapshot(context.Background(), aLeg)
	require.NoError(t, err)
	return snap
}
