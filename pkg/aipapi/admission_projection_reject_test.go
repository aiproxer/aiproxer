package aipapi_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// Flipped (item-authority) calls carrying reasoning a legacy candidate cannot
// replay must surface exactly like their legacy-authority twins: a capability
// reject under the reject policy, and the logged log_skip strip downgrade
// under AttemptLogSkip. Before the restatement they surfaced as raw
// ProjectionErrors (client 500s) and skipped the downgrade path entirely.
func TestAdmitCandidate_reasoningReplayProjectionRejectMatchesLegacyTwin(t *testing.T) {
	t.Parallel()

	for _, dialect := range []aipapi.ReasoningDialect{
		aipapi.ReasoningDialectOpenAIChatTextV1,
		aipapi.ReasoningDialectAnthropicThinkingV1,
	} {
		reasoning := &aipapi.ReasoningPart{Dialect: dialect, Text: "thought"}
		itemCall := aipapi.Call{Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "m-user", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "m-assistant", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartReasoning, Reasoning: reasoning},
					{Kind: aipapi.ContentPartText, Text: "answer"},
				},
			},
		}}
		legacyCall := aipapi.Call{Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
				{Kind: aipapi.PartReasoning, Reasoning: reasoning},
				aipapi.TextPart("answer"),
			}},
		}}
		// The legacy candidate cannot replay this dialect: no replay support,
		// no reasoning_replay capability, no declared reasoning dialect.
		caps := profileCandidateCaps()
		target := aipapi.LegacyProjectionTargetFromCaps(caps, aipapi.ReasoningReplaySupport{})

		admit := func(call aipapi.Call, policy aipapi.AttemptPolicy, frozen bool) aipapi.CandidateAdmissionResult {
			in := aipapi.CandidateAdmissionInput{
				Call:             call,
				BackendCaps:      caps,
				ProjectionTarget: target,
				AttemptPolicy:    policy,
			}
			if frozen {
				req := aipapi.DeriveProtocolRequirements(call)
				in.FrozenRequirements = &req
			}
			return aipapi.AdmitCandidate(in)
		}

		for _, frozen := range []bool{false, true} {
			for _, policy := range []aipapi.AttemptPolicy{aipapi.AttemptLogSkip, aipapi.AttemptReject, ""} {
				flipped := admit(itemCall, policy, frozen)
				legacy := admit(legacyCall, policy, frozen)
				require.Equal(t, legacy.Kind, flipped.Kind,
					"dialect %s frozen=%v policy %q: flipped kind must match legacy twin (flipped=%+v legacy=%+v)", dialect, frozen, policy, flipped, legacy)
				require.Equal(t, legacy.Capability.Missing, flipped.Capability.Missing,
					"dialect %s frozen=%v policy %q: missing mismatch", dialect, frozen, policy)
				require.Equal(t, legacy.Capability.Downgraded, flipped.Capability.Downgraded,
					"dialect %s frozen=%v policy %q: downgraded mismatch", dialect, frozen, policy)
				require.Nil(t, flipped.ProjectionError,
					"dialect %s frozen=%v policy %q: projection error must be restated, got %v", dialect, frozen, policy, flipped.ProjectionError)
				if flipped.Kind == aipapi.NegotiationReject {
					require.ErrorIs(t, flipped.Err(), aipapi.ErrCapabilityReject,
						"dialect %s frozen=%v policy %q: reject must be capability-class, got %v", dialect, frozen, policy, flipped.Err())
					require.Contains(t, flipped.Capability.Missing, aipapi.CapabilityReasoningReplay)
				} else {
					require.Equal(t, aipapi.NegotiationDowngrade, flipped.Kind,
						"dialect %s frozen=%v policy %q: legacy twin downgrades, flipped must too", dialect, frozen, policy)
					require.Contains(t, flipped.Capability.Downgraded, aipapi.CapabilityReasoningReplay)
					require.NoError(t, flipped.Err())
				}
			}
		}

		// The downgrade strips reasoning only from the attempt clone.
		clone := aipapi.CloneCall(itemCall)
		require.True(t, aipapi.StripReasoningForAttempt(&clone))
		for _, item := range clone.Items {
			for _, part := range item.Content {
				require.NotEqual(t, aipapi.ContentPartReasoning, part.Kind)
			}
		}
		require.NoError(t, clone.Validate())
		// The baseline is untouched by admission.
		require.Equal(t, aipapi.ContentPartReasoning, itemCall.Items[1].Content[0].Kind)
	}
}

func TestAdmitCandidate_refusalProjectionRejectMatchesLegacyTwin(t *testing.T) {
	t.Parallel()

	itemCall := aipapi.Call{Items: []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, ID: "m-user", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		},
		{
			Kind: aipapi.ItemKindMessage, ID: "m-assistant", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, Refusal: "no"}},
		},
	}}
	legacyCall := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartRefusal, Text: "no"}}},
	}}
	caps := profileCandidateCaps() // no assistant_refusal capability
	target := aipapi.LegacyProjectionTargetFromCaps(caps, aipapi.ReasoningReplaySupport{})

	for _, frozen := range []bool{false, true} {
		for _, policy := range []aipapi.AttemptPolicy{aipapi.AttemptLogSkip, aipapi.AttemptReject, ""} {
			admit := func(call aipapi.Call) aipapi.CandidateAdmissionResult {
				in := aipapi.CandidateAdmissionInput{
					Call:             call,
					BackendCaps:      caps,
					ProjectionTarget: target,
					AttemptPolicy:    policy,
				}
				if frozen {
					req := aipapi.DeriveProtocolRequirements(call)
					in.FrozenRequirements = &req
				}
				return aipapi.AdmitCandidate(in)
			}
			flipped := admit(itemCall)
			legacy := admit(legacyCall)
			require.Equal(t, aipapi.NegotiationReject, flipped.Kind, "frozen=%v policy %q", frozen, policy)
			require.Equal(t, legacy.Kind, flipped.Kind, "frozen=%v policy %q: kind must match legacy twin", frozen, policy)
			require.Equal(t, legacy.Capability.Missing, flipped.Capability.Missing, "frozen=%v policy %q", frozen, policy)
			require.Contains(t, flipped.Capability.Missing, aipapi.CapabilityAssistantRefusal)
			require.Nil(t, flipped.ProjectionError, "frozen=%v policy %q: got %v", frozen, policy, flipped.ProjectionError)
			require.ErrorIs(t, flipped.Err(), aipapi.ErrCapabilityReject, "frozen=%v policy %q: got %v", frozen, policy, flipped.Err())
			var projErr *aipapi.ProjectionError
			require.False(t, errors.As(flipped.Err(), &projErr), "reject must not surface as projection error")
		}
	}
}

// Mixed incapability (refusal plus reasoning replay, in either part
// order) must restate with the full negotiation Missing set the legacy
// twin computes, not just the capability behind the first projection
// failure.
func TestAdmitCandidate_mixedRefusalAndReasoningRejectMatchesLegacyTwin(t *testing.T) {
	t.Parallel()

	reasoning := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "thought"}
	orders := map[string]struct {
		itemParts   []aipapi.ContentPart
		legacyParts []aipapi.Part
	}{
		"reasoning_first": {
			itemParts: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: reasoning},
				{Kind: aipapi.ContentPartRefusal, Refusal: "no"},
			},
			legacyParts: []aipapi.Part{
				{Kind: aipapi.PartReasoning, Reasoning: reasoning},
				{Kind: aipapi.PartRefusal, Text: "no"},
			},
		},
		"refusal_first": {
			itemParts: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartRefusal, Refusal: "no"},
				{Kind: aipapi.ContentPartReasoning, Reasoning: reasoning},
			},
			legacyParts: []aipapi.Part{
				{Kind: aipapi.PartRefusal, Text: "no"},
				{Kind: aipapi.PartReasoning, Reasoning: reasoning},
			},
		},
	}
	caps := profileCandidateCaps() // no assistant_refusal or reasoning_replay capability
	target := aipapi.LegacyProjectionTargetFromCaps(caps, aipapi.ReasoningReplaySupport{})

	for name, order := range orders {
		itemCall := aipapi.Call{Items: []aipapi.Item{
			{
				Kind: aipapi.ItemKindMessage, ID: "m-user", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
			},
			{
				Kind: aipapi.ItemKindMessage, ID: "m-assistant", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
				Content: order.itemParts,
			},
		}}
		legacyCall := aipapi.Call{Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hi")}},
			{Role: aipapi.RoleAssistant, Parts: order.legacyParts},
		}}
		for _, frozen := range []bool{false, true} {
			for _, policy := range []aipapi.AttemptPolicy{aipapi.AttemptLogSkip, aipapi.AttemptReject, ""} {
				admit := func(call aipapi.Call) aipapi.CandidateAdmissionResult {
					in := aipapi.CandidateAdmissionInput{
						Call:             call,
						BackendCaps:      caps,
						ProjectionTarget: target,
						AttemptPolicy:    policy,
					}
					if frozen {
						req := aipapi.DeriveProtocolRequirements(call)
						in.FrozenRequirements = &req
					}
					return aipapi.AdmitCandidate(in)
				}
				flipped := admit(itemCall)
				legacy := admit(legacyCall)
				require.Equal(t, legacy.Kind, flipped.Kind, "%s frozen=%v policy %q: kind mismatch (flipped=%+v legacy=%+v)", name, frozen, policy, flipped, legacy)
				require.Equal(t, legacy.Capability.Missing, flipped.Capability.Missing, "%s frozen=%v policy %q: missing mismatch", name, frozen, policy)
				require.Equal(t, legacy.Capability.Downgraded, flipped.Capability.Downgraded, "%s frozen=%v policy %q: downgraded mismatch", name, frozen, policy)
				require.Nil(t, flipped.ProjectionError, "%s frozen=%v policy %q: got %v", name, frozen, policy, flipped.ProjectionError)
				require.Equal(t, aipapi.NegotiationReject, flipped.Kind, "%s frozen=%v policy %q: mixed incapability must reject", name, frozen, policy)
				require.Contains(t, flipped.Capability.Missing, aipapi.CapabilityAssistantRefusal, "%s frozen=%v policy %q", name, frozen, policy)
			}
		}
	}
}

// Other projection failures keep their projection surface: only the two
// capability-shaped reasons are restated.
func TestAdmitCandidate_otherProjectionRejectsStayProjectionErrors(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{Items: []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartSummary, Summary: "tl;dr"}},
		},
	}}
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityStructuredOutputs)
	got := aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
		Call:             call,
		BackendCaps:      caps,
		ProjectionTarget: aipapi.LegacyProjectionTargetFromCaps(caps, aipapi.ReasoningReplaySupport{}),
		AttemptPolicy:    aipapi.AttemptLogSkip,
	})
	require.Equal(t, aipapi.NegotiationReject, got.Kind)
	require.NotNil(t, got.ProjectionError)
	var projErr *aipapi.ProjectionError
	require.True(t, errors.As(got.ProjectionError, &projErr))
	require.Equal(t, aipapi.ProjectionReasonSummary, projErr.Reason)
	require.False(t, slices.Contains(got.Capability.Missing, aipapi.CapabilityReasoningReplay))
}

func projectionRejectFacts(caps aipapi.BackendCaps) capabilities.CandidateFacts {
	return capabilities.CandidateFacts{
		Caps:             caps,
		ProjectionTarget: aipapi.LegacyProjectionTargetFromCaps(caps, aipapi.ReasoningReplaySupport{}),
	}
}

// The restatement must hold at the capabilities admission layer too: both
// non-strict paths (direct admission and the cache-serve downgrade path)
// surface the missing-capability reject, never a raw projection error. The
// strict-cache branch is untouched by construction (it never reaches
// aipapi admission). These tests live here rather than in the capabilities
// package because that package carries pre-existing SA1019 lint debt from
// the Messages deprecation that blocks its pre-commit lint gate.
func TestCapabilitiesAdmit_refusalProjectionRejectIsCapabilityReject(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{Items: []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, ID: "m-user", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		},
		{
			Kind: aipapi.ItemKindMessage, ID: "m-assistant", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartRefusal, Refusal: "no"}},
		},
	}}
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)

	res := capabilities.AdmitCandidate(context.Background(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, projectionRejectFacts(caps))
	require.Equal(t, aipapi.NegotiationReject, res.Kind)
	require.Nil(t, res.ProjectionError)
	require.Equal(t, []aipapi.Capability{aipapi.CapabilityAssistantRefusal}, res.Capability.Missing)
	require.ErrorIs(t, res.Err(), aipapi.ErrCapabilityReject)
	var projErr *aipapi.ProjectionError
	require.False(t, errors.As(res.Err(), &projErr))

	ext, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTL5m)
	require.NoError(t, err)
	call.SemanticExtensions = []aipapi.SemanticExtension{ext}
	res = capabilities.AdmitCandidate(context.Background(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, projectionRejectFacts(caps))
	require.Equal(t, aipapi.NegotiationReject, res.Kind, "cache-serve path must inherit the restatement")
	require.Nil(t, res.ProjectionError)
	require.Equal(t, []aipapi.Capability{aipapi.CapabilityAssistantRefusal}, res.Capability.Missing)
	require.ErrorIs(t, res.Err(), aipapi.ErrCapabilityReject)
}

func TestCapabilitiesAdmit_reasoningReplayProjectionRejectMatchesPolicy(t *testing.T) {
	t.Parallel()

	reasoning := &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "thought"}
	call := aipapi.Call{Items: []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, ID: "m-user", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		},
		{
			Kind: aipapi.ItemKindMessage, ID: "m-assistant", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: reasoning},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			},
		},
	}}
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming)

	for _, tc := range []struct {
		name        string
		policy      aipapi.AttemptPolicy
		wantKind    aipapi.NegotiationKind
		wantMissing []aipapi.Capability
		wantDown    []aipapi.Capability
	}{
		{"log_skip downgrades", aipapi.AttemptLogSkip, aipapi.NegotiationDowngrade, nil, []aipapi.Capability{aipapi.CapabilityReasoningReplay}},
		{"reject refuses", aipapi.AttemptReject, aipapi.NegotiationReject, []aipapi.Capability{aipapi.CapabilityReasoningReplay}, nil},
		{"empty refuses", "", aipapi.NegotiationReject, []aipapi.Capability{aipapi.CapabilityReasoningReplay}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			facts := projectionRejectFacts(caps)
			facts.AttemptPolicy = tc.policy
			res := capabilities.AdmitCandidate(context.Background(), call, aipapi.Invocation{}, routing.AttemptCandidate{}, facts)
			require.Equal(t, tc.wantKind, res.Kind)
			require.Nil(t, res.ProjectionError)
			require.Equal(t, tc.wantMissing, res.Capability.Missing)
			require.Equal(t, tc.wantDown, res.Capability.Downgraded)
			if tc.wantKind == aipapi.NegotiationReject {
				require.ErrorIs(t, res.Err(), aipapi.ErrCapabilityReject)
			} else {
				require.NoError(t, res.Err())
			}
		})
	}
}
