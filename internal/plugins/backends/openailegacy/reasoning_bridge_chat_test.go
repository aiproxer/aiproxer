package openailegacy_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/stretchr/testify/require"
)

func bridgeWireMessages(t *testing.T, call aipapi.Call) []orderedWireMessage {
	t.Helper()
	params, err := backend.ParamsForCall(&call, routing.AttemptCandidate{Primary: routing.Primary{Backend: "openai-legacy", Model: "deepseek-r1"}})
	require.NoError(t, err)
	wire, err := json.Marshal(params.Messages)
	require.NoError(t, err)
	var messages []orderedWireMessage
	require.NoError(t, json.Unmarshal(wire, &messages))
	return messages
}

func bareResponsesReasoningItem(id, text string) aipapi.Item {
	summary, err := jsoncodec.Marshal([]map[string]string{{"type": "summary_text", "text": text}})
	if err != nil {
		panic(err)
	}
	return aipapi.Item{
		Kind:   aipapi.ItemKindReasoning,
		ID:     id,
		Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
			ID:             id,
			Text:           text,
			Summary:        summary,
			SummaryPresent: true,
		}},
	}
}

// Claim: Pi-shaped history (bare rs_ reasoning item with summary text
// followed by an assistant tool call) reaches a Chat backend as
// reasoning_content on the tool-call message instead of being
// stripped before the upstream request.
// Source: #3402 headline defect (Responses FE -> Chat backend).
// Mutant: bridge only embedded parts, or fold bare items nowhere ->
// reasoning_content missing on the strict-backend tool message -> FAIL.
func TestParamsForCall_BareResponsesReasoningFoldsIntoToolCall(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		bareResponsesReasoningItem("rs_1", "plan the lookup"),
		{Kind: aipapi.ItemKindToolCall, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "lookup", Arguments: `{"q":1}`}},
		{Kind: aipapi.ItemKindToolResult, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Output: "found"}},
		userTextItem("next"),
	}}
	// userTextItem reuses ID m1; give the tail its own ID for validity.
	call.Items[4].ID = "m4"
	messages := bridgeWireMessages(t, call)
	require.Len(t, messages, 4)
	require.Equal(t, "plan the lookup", messages[1].ReasoningContent)
	require.NotEmpty(t, messages[1].ToolCalls)
	require.Equal(t, aipapi.ReasoningDialectOpenAIResponsesItemV1, call.Items[1].Reasoning.Reasoning.Dialect,
		"ParamsForCall must not mutate the caller's call")
}

// Claim: a bare responses reasoning item followed by a visible
// assistant turn folds its summary text into that turn's
// reasoning_content, keeping the visible content intact.
// Source: #3402 ordered-history fold must keep working with bridged parts.
// Mutant: convert only in the message encoder, bypassing the ordered
// projection that rejects non-chat dialects first -> FAIL.
func TestParamsForCall_BareResponsesReasoningFoldsIntoAssistantText(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		bareResponsesReasoningItem("rs_1", "bare plan"),
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
	}}
	messages := bridgeWireMessages(t, call)
	require.Len(t, messages, 2)
	require.Equal(t, "answer", messages[1].Content)
	require.Equal(t, "bare plan", messages[1].ReasoningContent)
}

// Claim: envelope-grouped history carrying an embedded
// responses-dialect part (content-only, Text empty) encodes its
// reasoning_text as reasoning_content.
// Source: #3402 — content-only Responses items carry plaintext only
// in Content; Text-only extraction would miss them.
// Mutant: extract only from Text -> empty reasoning_content -> FAIL.
func TestParamsForCall_EnvelopeResponsesContentOnlyReasoningEncodes(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		{
			Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			MessageEnvelope: namedEnvelope("turn-1", nil, aipapi.RoleAssistant),
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
					Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
					Content:        jsoncodec.RawMessage(`[{"type":"reasoning_text","text":"content plan"}]`),
					ContentPresent: true,
				}},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			},
		},
	}}
	messages := bridgeWireMessages(t, call)
	require.Len(t, messages, 2)
	require.Equal(t, "answer", messages[1].Content)
	require.Equal(t, "content plan", messages[1].ReasoningContent)
}

// Claim: signed Anthropic thinking fails the Chat encode closed:
// the signature has no Chat slot, so crossing only the text would
// drop it under a lossless admission claim. In the full executor
// flow admission withholds the dialect and degrades explicitly
// instead; a direct encoder call must still never emit the text as
// if the signature had been preserved, nor leak signature bytes.
// Source: #3402 capsule boundary + VISION.md no-hidden-degradation.
// Mutant: cross text and drop signature silently -> FAIL.
func TestParamsForCall_AnthropicThinkingWithSignatureFailsClosed(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		{
			Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
					Dialect:   aipapi.ReasoningDialectAnthropicThinkingV1,
					Text:      "anthropic plan",
					Signature: "sig-secret-blob",
				}},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			},
		},
	}}
	_, err := backend.ParamsForCall(&call, routing.AttemptCandidate{Primary: routing.Primary{Model: "deepseek-r1"}})
	require.Error(t, err)
	if err != nil {
		require.NotContains(t, err.Error(), "sig-secret-blob")
	}
}

// Claim: an encrypted-only responses part fails the chat encode
// closed instead of silently dropping or forwarding ciphertext.
// In the full executor flow admission withholds the dialect and the
// attempt is stripped before this encoder runs; a direct encoder
// call must still never emit capsule bytes.
// Source: #3402 capsule boundary + admission≡execution.
// Mutant: skip unbridgeable parts and encode the rest -> silent loss -> FAIL.
func TestParamsForCall_EncryptedOnlyPartFailsClosed(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		{
			Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
					Dialect:                 aipapi.ReasoningDialectOpenAIResponsesItemV1,
					EncryptedContent:        jsoncodec.RawMessage(`"cipher-blob"`),
					EncryptedContentPresent: true,
				}},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			},
		},
	}}
	_, err := backend.ParamsForCall(&call, routing.AttemptCandidate{Primary: routing.Primary{Model: "deepseek-r1"}})
	require.Error(t, err)
	if err != nil {
		require.NotContains(t, err.Error(), "cipher-blob")
	}
}

// Claim: admission through the builtin legacy backend is lossless for
// a bare bridgeable responses reasoning item on an eligible model,
// downgrades (strips) instead for an encrypted-only item, and keeps
// the eligibility gate for ineligible models.
// Source: #3402 — both admission gates (replay dialects and the
// item-dialect obligation for the ordered-items backend) must agree
// with execution.
// Mutant: declare bridged dialects only in replay support -> the
// item-dialect requirement rejects the bare item -> FAIL.
func TestBuiltinLegacyAdmission_BareResponsesReasoningLosslessWhenBridgeable(t *testing.T) {
	t.Parallel()
	be := backend.New(backend.Config{BaseURL: "http://127.0.0.1/v1", APIKey: "sk-test"})
	admit := func(call aipapi.Call, model string) aipapi.CandidateAdmissionResult {
		cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "openai-legacy", Model: model}}
		caps := be.ResolveCaps(t.Context(), call, cand)
		replay, dialect := execbackend.EffectiveReplayDialectSupport(t.Context(), be, call, cand)
		return aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
			Call:             call,
			Invocation:       call.Invocation,
			BackendCaps:      caps,
			ReplaySupport:    replay,
			DialectSupport:   dialect,
			ProjectionTarget: aipapi.LegacyProjectionTargetFromCaps(caps, replay),
			AttemptPolicy:    aipapi.AttemptLogSkip,
		})
	}
	bridgeable := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		bareResponsesReasoningItem("rs_1", "plan"),
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
	}}
	res := admit(bridgeable, "deepseek-r1")
	require.Equal(t, aipapi.NegotiationLossless, res.Kind, "bridgeable bare responses item must admit losslessly: %+v", res)

	encrypted := bridgeable
	encrypted.Items = append([]aipapi.Item(nil), bridgeable.Items...)
	encItem := bareResponsesReasoningItem("rs_1", "plan")
	encItem.Reasoning.Reasoning.Text = ""
	encItem.Reasoning.Reasoning.Summary = nil
	encItem.Reasoning.Reasoning.SummaryPresent = false
	encItem.Reasoning.Reasoning.EncryptedContent = jsoncodec.RawMessage(`"cipher-blob"`)
	encItem.Reasoning.Reasoning.EncryptedContentPresent = true
	encrypted.Items[1] = encItem
	res = admit(encrypted, "deepseek-r1")
	require.Equal(t, aipapi.NegotiationDowngrade, res.Kind, "encrypted-only bare item must downgrade (explicit strip), got %+v", res)
	require.True(t, slices.Contains(res.Capability.Downgraded, aipapi.CapabilityReasoningReplay),
		"downgrade must name reasoning_replay, got %+v", res.Capability)

	res = admit(bridgeable, "gpt-5.6")
	require.NotEqual(t, aipapi.NegotiationLossless, res.Kind, "ineligible model must keep the reasoning gate: %+v", res)
}

// Claim: the real Pi frontend shape — a Responses reasoning input
// item decoded by the Responses frontend as an embedded
// reasoning-only assistant message, followed by a separate
// function_call item — folds its reasoning onto the tool-call
// message. Strict thinking-mode backends require reasoning_content
// on the tool-calling message itself; a separate empty assistant
// turn carrying it instead is the defect.
// Source: #3402 S1-1. The frontend decodes reasoning input items to
// assistant messages with an embedded reasoning part
// (openairesponses parseReasoningInputItem), never to bare
// ItemKindReasoning items, so the bare-item fold alone misses this
// shape. Placement: openailegacy_test imports the frontend directly
// — go list shows the frontend has no dependency on openailegacy,
// so the external test package stays acyclic and the decode->wire
// path is exercised end to end in one test.
// Mutant: defer only bare ItemKindReasoning groups -> reasoning-
// only message becomes its own empty assistant turn before the
// tool call, tool-call message has no reasoning_content -> FAIL.
func TestParamsForCall_PiFrontendReasoningFoldsOntoToolCall(t *testing.T) {
	t.Parallel()
	body := `{"model":"deepseek-r1","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"Step one: "},{"type":"summary_text","text":"run it"}]},` +
		`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{\"q\":1}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"found"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}` +
		`]}`
	decoded, err := openairesponses.DecodeCreateRequest([]byte(body), openairesponses.DecodeOptions{RouteSelector: "stub:m"})
	require.NoError(t, err)
	// Pin the decoded shape this test exists for: reasoning arrives
	// as an embedded reasoning-only assistant message, not a bare
	// reasoning item.
	require.GreaterOrEqual(t, len(decoded.Call.Items), 2)
	require.Equal(t, aipapi.ItemKindMessage, decoded.Call.Items[1].Kind)
	require.Equal(t, aipapi.RoleAssistant, decoded.Call.Items[1].Role)

	// The decoded Pi shape must also admit losslessly through the
	// builtin backend's full admission pair, not only encode:
	// admission and execution share the bridge predicate.
	be := backend.New(backend.Config{BaseURL: "http://127.0.0.1/v1", APIKey: "sk-test"})
	res := admitLegacyCallForTest(t, be, *decoded.Call, "deepseek-r1")
	require.Equal(t, aipapi.NegotiationLossless, res.Kind, "decoded Pi shape must admit losslessly: %+v", res)

	messages := bridgeWireMessages(t, *decoded.Call)
	require.Len(t, messages, 4, "want user + tool-call assistant + tool + user, no separate reasoning turn: %+v", messages)
	// No separate empty assistant turn: every assistant wire message
	// must carry the tool call.
	for _, m := range messages {
		if m.Role == string(aipapi.RoleAssistant) {
			require.NotEmpty(t, m.ToolCalls, "assistant turn without tool_calls is the misplaced separate reasoning turn: %+v", messages)
		}
	}
	require.Equal(t, "Step one: \n\nrun it", messages[1].ReasoningContent)
	require.NotEmpty(t, messages[1].ToolCalls)
	require.Equal(t, string(aipapi.RoleTool), messages[2].Role)
}

func reasoningOnlyAssistantItem(id, text string) aipapi.Item {
	return aipapi.Item{
		Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Text:    text,
		}}},
	}
}

// Claim: a reasoning-only assistant group that is not followed by
// an assistant turn keeps its own turn — at end of history via the
// tail emit, and before a non-assistant group via the pending emit.
// Source: #3402 S1-1 preserved semantics for the extended deferral.
// Mutant: drop trailing pending reasoning, or fold it onto a user
// turn -> FAIL.
func TestParamsForCall_ReasoningOnlyAssistantStaysOwnTurnWhenNotBeforeAssistant(t *testing.T) {
	t.Parallel()
	t.Run("trailing", func(t *testing.T) {
		t.Parallel()
		call := aipapi.Call{Items: []aipapi.Item{
			userTextItem("hi"),
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
			reasoningOnlyAssistantItem("m3", "late plan"),
		}}
		messages := bridgeWireMessages(t, call)
		require.Len(t, messages, 3)
		require.Equal(t, "late plan", messages[2].ReasoningContent)
	})
	t.Run("before user", func(t *testing.T) {
		t.Parallel()
		call := aipapi.Call{Items: []aipapi.Item{
			userTextItem("hi"),
			reasoningOnlyAssistantItem("m2", "early plan"),
			{Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "next"}}},
		}}
		messages := bridgeWireMessages(t, call)
		require.Len(t, messages, 3)
		require.Equal(t, string(aipapi.RoleAssistant), messages[1].Role)
		require.Equal(t, "early plan", messages[1].ReasoningContent)
		require.Equal(t, string(aipapi.RoleUser), messages[2].Role)
		require.Empty(t, messages[2].ReasoningContent)
	})
}

func toolResultReasoningWireCall(rp *aipapi.ReasoningPart) aipapi.Call {
	return aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		{Kind: aipapi.ItemKindToolCall, ID: "tc1", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "lookup", Arguments: `{}`}},
		{Kind: aipapi.ItemKindToolResult, ID: "tr1", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "c1", Parts: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: rp},
			{Kind: aipapi.ContentPartText, Text: "kept"},
		}}},
	}}
}

func admitLegacyCallForTest(t *testing.T, be execbackend.Backend, call aipapi.Call, model string) aipapi.CandidateAdmissionResult {
	t.Helper()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "openai-legacy", Model: model}}
	caps := be.ResolveCaps(t.Context(), call, cand)
	replay, dialect := execbackend.EffectiveReplayDialectSupport(t.Context(), be, call, cand)
	return aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
		Call:             call,
		Invocation:       call.Invocation,
		BackendCaps:      caps,
		ReplaySupport:    replay,
		DialectSupport:   dialect,
		ProjectionTarget: aipapi.LegacyProjectionTargetFromCaps(caps, replay),
		AttemptPolicy:    aipapi.AttemptLogSkip,
	})
}

// Claim: tool-result reasoning admits as an explicit downgrade
// (strip), never lossless, for foreign and native dialects alike —
// and the stripped attempt encodes, while the unstripped call fails
// closed at the bridge instead of reaching the encoder's
// structured-tool-result error mid-attempt.
// Source: #3402 S1-2, admission ≡ execution.
// Mutant: claim the dialect (bridge converts tool-result parts) ->
// admission lossless, encoder hard error -> FAIL.
func TestBuiltinLegacyAdmission_ToolResultReasoningDowngrades(t *testing.T) {
	t.Parallel()
	be := backend.New(backend.Config{BaseURL: "http://127.0.0.1/v1", APIKey: "sk-test"})
	for name, rp := range map[string]*aipapi.ReasoningPart{
		"foreign": {
			Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Text:           "hidden plan",
			Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"hidden plan"}]`),
			SummaryPresent: true,
		},
		"native chat": {
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1,
			Text:    "hidden plan",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			call := toolResultReasoningWireCall(rp)
			res := admitLegacyCallForTest(t, be, call, "deepseek-r1")
			require.Equal(t, aipapi.NegotiationDowngrade, res.Kind, "%s tool-result reasoning must downgrade, got %+v", name, res)
			require.True(t, slices.Contains(res.Capability.Downgraded, aipapi.CapabilityReasoningReplay),
				"downgrade must name reasoning_replay, got %+v", res.Capability)
			// The downgraded (stripped) attempt encodes without the
			// reasoning part; the baseline call is never mutated.
			stripped := aipapi.CloneCall(call)
			require.True(t, aipapi.StripReasoningForAttempt(&stripped))
			messages := bridgeWireMessages(t, stripped)
			require.Len(t, messages, 3)
			require.Equal(t, string(aipapi.RoleTool), messages[2].Role)
			require.Equal(t, "kept", messages[2].Content)
			require.Empty(t, messages[2].ReasoningContent)
			if got := call.Items[2].ToolResult.Parts[0].Reasoning; got == nil {
				t.Fatalf("%s admission/strip mutated the baseline call", name)
			}
		})
	}
}

func admitLegacyCallWithPolicy(t *testing.T, be execbackend.Backend, call aipapi.Call, model string, policy aipapi.AttemptPolicy) aipapi.CandidateAdmissionResult {
	t.Helper()
	cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "openai-legacy", Model: model}}
	caps := be.ResolveCaps(t.Context(), call, cand)
	replay, dialect := execbackend.EffectiveReplayDialectSupport(t.Context(), be, call, cand)
	return aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
		Call:             call,
		Invocation:       call.Invocation,
		BackendCaps:      caps,
		ReplaySupport:    replay,
		DialectSupport:   dialect,
		ProjectionTarget: aipapi.LegacyProjectionTargetFromCaps(caps, replay),
		AttemptPolicy:    policy,
	})
}

// Claim: a bare reasoning item whose plaintext rides beside a
// non-null encrypted capsule is never admitted lossless: log_skip
// downgrades naming reasoning_replay (explicit strip), reject
// refuses. The capsule must not vanish under NegotiationLossless.
// Source: #3402 capsule boundary + VISION.md no-hidden-degradation.
// Mutant: keep the responses claim and bridge text only -> FAIL.
func TestBuiltinLegacyAdmission_CapsuleBearingPartIsNotLossless(t *testing.T) {
	t.Parallel()
	be := backend.New(backend.Config{BaseURL: "http://127.0.0.1/v1", APIKey: "sk-test"})
	item := bareResponsesReasoningItem("rs_1", "plan")
	item.Reasoning.Reasoning.EncryptedContent = jsoncodec.RawMessage(`"cipher-blob"`)
	item.Reasoning.Reasoning.EncryptedContentPresent = true
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		item,
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
	}}
	res := admitLegacyCallWithPolicy(t, be, call, "deepseek-r1", aipapi.AttemptLogSkip)
	require.Equal(t, aipapi.NegotiationDowngrade, res.Kind, "capsule-bearing part must downgrade under log_skip, got %+v", res)
	require.True(t, slices.Contains(res.Capability.Downgraded, aipapi.CapabilityReasoningReplay),
		"downgrade must name reasoning_replay, got %+v", res.Capability)
	res = admitLegacyCallWithPolicy(t, be, call, "deepseek-r1", aipapi.AttemptReject)
	require.Equal(t, aipapi.NegotiationReject, res.Kind, "capsule-bearing part must refuse under reject, got %+v", res)
}

// Claim: reasoning on a user message item has no Chat wire slot and
// is never admitted lossless: log_skip downgrades naming
// reasoning_replay, reject refuses, instead of claiming support the
// user encoder then rejects mid-attempt.
// Source: #3402 S1-2 slot rule generalized to non-assistant items.
// Mutant: claim the dialect regardless of item role -> FAIL.
func TestBuiltinLegacyAdmission_UserReasoningIsNotLossless(t *testing.T) {
	t.Parallel()
	be := backend.New(backend.Config{BaseURL: "http://127.0.0.1/v1", APIKey: "sk-test"})
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1, Text: "hidden plan"}}, {Kind: aipapi.ContentPartText, Text: "hi"}}},
	}}
	res := admitLegacyCallWithPolicy(t, be, call, "deepseek-r1", aipapi.AttemptLogSkip)
	require.Equal(t, aipapi.NegotiationDowngrade, res.Kind, "user-item reasoning must downgrade under log_skip, got %+v", res)
	require.True(t, slices.Contains(res.Capability.Downgraded, aipapi.CapabilityReasoningReplay),
		"downgrade must name reasoning_replay, got %+v", res.Capability)
	res = admitLegacyCallWithPolicy(t, be, call, "deepseek-r1", aipapi.AttemptReject)
	require.Equal(t, aipapi.NegotiationReject, res.Kind, "user-item reasoning must refuse under reject, got %+v", res)
}

// Claim: envelope-grouped client assistant messages keep their
// original turn boundaries: a reasoning-only envelope message stays
// its own turn instead of folding onto the following envelope turn.
// Source: MessageEnvelope retains conversion-owned original-message
// provenance; bare-item folding applies only to unenveloped items.
// Mutant: defer reasoning-only assistant messages regardless of
// envelope -> FAIL.
func TestParamsForCall_EnvelopeReasoningOnlyAssistantStaysSeparate(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, MessageEnvelope: namedEnvelope("g1", nil, aipapi.RoleAssistant), Content: []aipapi.ContentPart{reasoningContentPart(aipapi.ReasoningDialectOpenAIChatTextV1, "think")}},
		{Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, MessageEnvelope: namedEnvelope("g2", nil, aipapi.RoleAssistant), Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "answer"}}},
	}}
	messages := bridgeWireMessages(t, call)
	require.Len(t, messages, 3, "envelope turns must stay separate: %+v", messages)
	require.Equal(t, "think", messages[1].ReasoningContent)
	require.Equal(t, "answer", messages[2].Content)
	require.Empty(t, messages[2].ReasoningContent)
}

// Claim: an invalid native-Chat call (reasoning content part with no
// payload) reports the canonical validation diagnostic, not a
// bridge failure: the bridge must not mask Call.Validate errors.
// Source: #3402 — ParamsForCall runs the bridge before projection
// validation; invalid native calls keep their validation surface.
// Mutant: surface "cannot be bridged" for invalid native calls -> FAIL.
func TestParamsForCall_InvalidNativeReasoningReportsValidationError(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartReasoning}, {Kind: aipapi.ContentPartText, Text: "answer"}}},
	}}
	_, err := backend.ParamsForCall(&call, routing.AttemptCandidate{Primary: routing.Primary{Model: "deepseek-r1"}})
	require.Error(t, err)
	if err != nil {
		require.Contains(t, err.Error(), "reasoning part requires Reasoning")
		require.NotContains(t, err.Error(), "cannot be bridged")
	}
}

// Claim: multiple reasoning parts folded onto one assistant turn
// join with a blank line and keep their text verbatim (no trimming),
// matching the bridge segment join instead of gluing trimmed texts.
// Source: #3402 Pi shape with two reasoning items before one tool
// call; DeepSeek requires reasoning_content on that message.
// Mutant: reasoningText += trimmed text -> "firstsecond" -> FAIL.
func TestParamsForCall_MultipleFoldedReasoningPartsJoinWithBlankLine(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		userTextItem("hi"),
		bareResponsesReasoningItem("rs_1", "first"),
		bareResponsesReasoningItem("rs_2", "second"),
		{Kind: aipapi.ItemKindToolCall, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "lookup", Arguments: `{}`}},
	}}
	messages := bridgeWireMessages(t, call)
	require.Len(t, messages, 2)
	require.Equal(t, "first\n\nsecond", messages[1].ReasoningContent)
}
