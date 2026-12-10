package openailegacy_test

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	cp "github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	frontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	refbackend "github.com/aiproxer/aiproxer/internal/refbackend/openaichat"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestOrderedChatDecodeExactArguments(t *testing.T) {
	for _, flavor := range []string{"function_call", "tool_calls"} {
		for _, arguments := range []string{"not JSON {", "", " \n\t ", "{ \"x\": 1 }", "\"quoted\""} {
			t.Run(flavor+"/"+arguments, func(t *testing.T) {
				args, err := json.Marshal(arguments)
				require.NoError(t, err)
				field := `"function_call":{"name":"work","arguments":` + string(args) + `}`
				wantID := "chat-function-0"
				if flavor == "tool_calls" {
					field = `"tool_calls":[{"id":"explicit","type":"function","function":{"name":"work","arguments":` + string(args) + `}}]`
					wantID = "explicit"
				}
				decoded, err := frontend.DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"assistant","content":null,`+field+`}]}`), frontend.DecodeOptions{RouteSelector: "openai-legacy:m"})
				require.NoError(t, err)
				call := decoded.Call
				require.True(t, call.HasItemAuthority(), "Chat must emit Items directly")
				require.Empty(t, call.Messages)
				require.Len(t, call.Items, 1)
				require.Equal(t, &aipapi.ToolCallItem{CallID: wantID, Name: "work", Arguments: arguments}, call.Items[0].ToolCall)
				require.NoError(t, call.Validate())
				require.Equal(t, flavor == "tool_calls", decoded.DirectiveSourceMappingComplete, "only known source correspondence may establish directive evidence")
				params, err := backend.ParamsForCall(call, routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}})
				require.NoError(t, err)
				wire, err := json.Marshal(params.Messages)
				require.NoError(t, err)
				var messages []struct {
					FunctionCall json.RawMessage `json:"function_call"`
					ToolCalls    []struct {
						ID       string `json:"id"`
						Function struct {
							Name      string
							Arguments string
						} `json:"function"`
					} `json:"tool_calls"`
				}
				require.NoError(t, json.Unmarshal(wire, &messages))
				require.Empty(t, messages[0].FunctionCall)
				require.Len(t, messages[0].ToolCalls, 1)
				require.Equal(t, wantID, messages[0].ToolCalls[0].ID)
				require.Equal(t, arguments, messages[0].ToolCalls[0].Function.Arguments)
			})
		}
	}
}

func TestOrderedChatCandidateOpaqueArguments(t *testing.T) {
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "assigned", Name: "work", Arguments: "not JSON {"}}}}
	var body []byte
	server := httptest.NewServer(refbackend.NewHandler(refbackend.Config{OnRequestBody: func(b []byte) { body = append([]byte(nil), b...) }}))
	defer server.Close()
	be := backend.New(backend.Config{BaseURL: server.URL + "/v1", APIKey: "sk-test"})
	target := aipapi.DefaultLegacyProjectionTarget(be.Caps, be.ReplaySupport)
	require.NoError(t, aipapi.CheckProjectionFeasibility(call, target))
	_, err := aipapi.DeriveCandidateRequirements(call, be.Caps, target)
	require.NoError(t, err)
	adapted, err := aipapi.AdaptCallForCandidate(call, target)
	require.NoError(t, err, "opaque text must not be reverse-projected to PartJSON")
	require.True(t, adapted.HasItemAuthority())
	stream, err := be.Open(t.Context(), adapted, routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}})
	require.NoError(t, err)
	_, err = aipapi.Collect(t.Context(), stream)
	require.NoError(t, err)
	require.JSONEq(t, `{"messages":[{"content":null,"role":"assistant","tool_calls":[{"id":"assigned","type":"function","function":{"name":"work","arguments":"not JSON {"}}]}],"model":"m","stream":true,"stream_options":{"include_usage":true}}`, string(body))
}

func TestOrderedChatProjectedSourceIdentityKeepsOpaqueArguments(t *testing.T) {
	decoded, err := frontend.DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"assistant","content":"before","tool_calls":[{"id":"x","type":"function","function":{"name":"work","arguments":"not JSON {"}}]}]}`), frontend.DecodeOptions{RouteSelector: "openai-legacy:m"})
	require.NoError(t, err)
	id, err := cp.MessageIdentityOf(aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
		aipapi.TextPart("before"), {Kind: aipapi.PartJSON, ToolCallID: "x", ToolName: "work", Content: []byte(`"not JSON {"`)},
	}})
	require.NoError(t, err)
	snap := cp.Snapshot{Steering: []cp.Overlay{{
		OverlayID: "steer", Revision: 1, SlotOrdinal: 1, Active: true,
		Message:             cp.OverlayMessage{Role: aipapi.RoleSystem, Text: "after"},
		Placement:           cp.Placement{Kind: cp.PlacementAfterMessage, Anchor: &cp.MessageAnchor{Identity: id, Occurrence: 1}},
		AnchorMissingPolicy: cp.AnchorFailClosed,
	}}}
	projected, evidence, err := cp.Project(*decoded.Call, snap)
	require.NoError(t, err)
	require.Empty(t, evidence.Fallbacks)
	require.Equal(t, "not JSON {", projected.Items[1].ToolCall.Arguments)
	var body []byte
	server := httptest.NewServer(refbackend.NewHandler(refbackend.Config{OnRequestBody: func(b []byte) { body = append([]byte(nil), b...) }}))
	defer server.Close()
	be := backend.New(backend.Config{BaseURL: server.URL + "/v1", APIKey: "sk-test"})
	target := aipapi.DefaultLegacyProjectionTarget(be.Caps, be.ReplaySupport)
	adapted, err := aipapi.AdaptCallForCandidate(projected, target)
	require.NoError(t, err)
	require.NoError(t, cp.VerifyAdaptationPreservesProjection(projected, adapted, snap, evidence.Provenance))
	stream, err := be.Open(t.Context(), adapted, routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}})
	require.NoError(t, err)
	_, err = aipapi.Collect(t.Context(), stream)
	require.NoError(t, err)
	require.JSONEq(t, `{"messages":[{"content":"before","role":"assistant","tool_calls":[{"id":"x","type":"function","function":{"name":"work","arguments":"not JSON {"}}]},{"role":"system","content":"after"}],"model":"m","stream":true,"stream_options":{"include_usage":true}}`, string(body))
}

func TestOrderedChatAcceptedHistoryAndExpansion(t *testing.T) {
	for _, tc := range []struct {
		name, messages string
		want           int
	}{
		{"orphan", `{"role":"user","content":"hi"},{"role":"tool","tool_call_id":"past","content":"result"}`, 2},
		{"repeat", strings.TrimSuffix(strings.Repeat(`{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"work","arguments":"{}"}}]},`, 2), ","), 2},
		{"expansion", `{"role":"assistant","content":"before","tool_calls":[{"id":"a","type":"function","function":{"name":"work","arguments":"{}"}}]},` + strings.TrimSuffix(strings.Repeat(`{"role":"user","content":"x"},`, 4095), ","), 4097},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := frontend.DecodeChatRequest([]byte(`{"model":"m","messages":[`+tc.messages+`]}`), frontend.DecodeOptions{RouteSelector: "openai-legacy:m"})
			require.NoError(t, err)
			require.True(t, d.Call.HasItemAuthority())
			require.Len(t, d.Call.Items, tc.want)
			require.NoError(t, d.Call.Validate())
			require.Equal(t, tc.name == "expansion", d.DirectiveSourceMappingComplete)
			require.Len(t, aipapi.AuthorityOccurrences(*d.Call), tc.want)
			var body []byte
			server := httptest.NewServer(refbackend.NewHandler(refbackend.Config{OnRequestBody: func(b []byte) { body = append([]byte(nil), b...) }}))
			defer server.Close()
			be := backend.New(backend.Config{BaseURL: server.URL + "/v1", APIKey: "sk-test"})
			adapted, err := aipapi.AdaptCallForCandidate(*d.Call, aipapi.DefaultLegacyProjectionTarget(be.Caps, be.ReplaySupport))
			require.NoError(t, err)
			stream, err := be.Open(t.Context(), adapted, routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}})
			require.NoError(t, err)
			_, err = aipapi.Collect(t.Context(), stream)
			require.NoError(t, err)
			var wire struct{ Messages []json.RawMessage }
			require.NoError(t, json.Unmarshal(body, &wire))
			count := tc.want
			if tc.name == "expansion" {
				count = 4096
			}
			require.Len(t, wire.Messages, count)
			if tc.name == "orphan" {
				require.Contains(t, string(wire.Messages[1]), `"tool_call_id":"past"`)
			}
			if tc.name == "repeat" {
				require.Contains(t, string(wire.Messages[0]), `"id":"a"`)
				require.Contains(t, string(wire.Messages[1]), `"id":"a"`)
			}
		})
	}
}

func TestOrderedChatExcludedCallRemainsDispatchable(t *testing.T) {
	legacy := aipapi.Call{Messages: []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("q")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, ToolCallID: "x", ToolName: "work", Content: []byte("{}")}}},
		{Role: aipapi.RoleTool, Parts: []aipapi.Part{{Kind: aipapi.PartToolResult, ToolCallID: "x", Content: []byte(`"answer"`)}}},
	}}
	decoded, err := frontend.DecodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"q"},{"role":"assistant","tool_calls":[{"id":"x","type":"function","function":{"name":"work","arguments":"{}"}}]},{"role":"tool","tool_call_id":"x","content":"answer"}]}`), frontend.DecodeOptions{RouteSelector: "openai-legacy:m"})
	require.NoError(t, err)
	id, err := cp.MessageIdentityOf(legacy.Messages[1])
	require.NoError(t, err)
	snap := cp.Snapshot{NeverBackend: []cp.Tag{{Identity: id}}}
	for _, tc := range []struct {
		name string
		call aipapi.Call
	}{{"legacy", legacy}, {"ordered", *decoded.Call}} {
		t.Run(tc.name, func(t *testing.T) {
			before := aipapi.CloneCall(tc.call)
			projected, evidence, baseline, baselineErr, err := cp.ProjectWithFilteredBaseline(tc.call, snap)
			require.NoError(t, err)
			require.NoError(t, baselineErr)
			var body []byte
			server := httptest.NewServer(refbackend.NewHandler(refbackend.Config{OnRequestBody: func(b []byte) { body = append([]byte(nil), b...) }}))
			defer server.Close()
			be := backend.New(backend.Config{BaseURL: server.URL + "/v1", APIKey: "sk-test"})
			adapted := projected
			if projected.HasItemAuthority() {
				adapted, err = aipapi.AdaptCallForCandidate(projected, aipapi.DefaultLegacyProjectionTarget(be.Caps, be.ReplaySupport))
				require.NoError(t, err)
			}
			final, _, err := cp.Reassert(adapted, snap, evidence.Provenance, baseline)
			require.NoError(t, err)
			require.NoError(t, cp.VerifyAdaptationPreservesProjection(projected, final, snap, evidence.Provenance))
			stream, err := be.Open(t.Context(), final, routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}})
			require.NoError(t, err)
			_, err = aipapi.Collect(t.Context(), stream)
			require.NoError(t, err)
			// judge/F1 pins retained history, not live-provider acceptance of an orphan result.
			require.JSONEq(t, `{"messages":[{"role":"user","content":"q"},{"role":"tool","tool_call_id":"x","content":"answer"}],"model":"m","stream":true,"stream_options":{"include_usage":true}}`, string(body))
			require.Equal(t, before, tc.call)
		})
	}
}

func TestOrderedChatNativeValidationRemainsStrict(t *testing.T) {
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "orphan", Output: "result"}}}}
	require.ErrorContains(t, call.Validate(), "orphan tool result")
	item := aipapi.Item{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "repeat", Name: "work", Arguments: "{}"}}
	call.Items = []aipapi.Item{item, item}
	require.ErrorContains(t, call.Validate(), "duplicate call ID")
	call.Items = make([]aipapi.Item, aipapi.MaxItems+1)
	require.ErrorContains(t, call.Validate(), "at most 4096 items")
}

func bareReasoningItem(text string) aipapi.Item {
	return aipapi.Item{
		Kind:   aipapi.ItemKindReasoning,
		Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: text,
		}},
	}
}

func insertItemAt(items []aipapi.Item, at int, item aipapi.Item) []aipapi.Item {
	out := append([]aipapi.Item{}, items[:at]...)
	out = append(out, item)
	return append(out, items[at:]...)
}

type orderedWireMessage struct {
	Role             string          `json:"role"`
	Name             string          `json:"name"`
	Content          any             `json:"content"`
	ReasoningContent string          `json:"reasoning_content"`
	ToolCalls        json.RawMessage `json:"tool_calls"`
}

func orderedWireMessages(t *testing.T, call aipapi.Call) []orderedWireMessage {
	t.Helper()
	params, err := backend.ParamsForCall(&call, routing.AttemptCandidate{Primary: routing.Primary{Backend: "openai-legacy", Model: "moonshot-v1-8k"}})
	require.NoError(t, err)
	wire, err := json.Marshal(params.Messages)
	require.NoError(t, err)
	var messages []orderedWireMessage
	require.NoError(t, json.Unmarshal(wire, &messages))
	return messages
}

func TestOrderedChatBareReasoningItemSpelling(t *testing.T) {
	decode := func(body string) aipapi.Call {
		t.Helper()
		d, err := frontend.DecodeChatRequest([]byte(body), frontend.DecodeOptions{RouteSelector: "openai-legacy:moonshot-v1-8k"})
		require.NoError(t, err)
		return *d.Call
	}

	t.Run("folds into following visible assistant", func(t *testing.T) {
		call := decode(`{"model":"moonshot-v1-8k","messages":[{"role":"user","content":"ask-1"},{"role":"assistant","content":"answer-one"},{"role":"user","content":"ask-2"}]}`)
		call.Items = insertItemAt(call.Items, 1, bareReasoningItem("think-one"))
		messages := orderedWireMessages(t, call)
		require.Len(t, messages, 3)
		require.Equal(t, "answer-one", messages[1].Content)
		require.Equal(t, "think-one", messages[1].ReasoningContent)
	})

	t.Run("folds into following tool-calling assistant", func(t *testing.T) {
		call := decode(`{"model":"moonshot-v1-8k","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"checking","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":1}"}}]},{"role":"tool","tool_call_id":"call_1","content":"found"},{"role":"user","content":"next"}]}`)
		call.Items = insertItemAt(call.Items, 1, bareReasoningItem("think-one"))
		messages := orderedWireMessages(t, call)
		require.Len(t, messages, 4)
		require.Equal(t, "checking", messages[1].Content)
		require.Equal(t, "think-one", messages[1].ReasoningContent)
		require.NotEmpty(t, messages[1].ToolCalls)
		require.Empty(t, messages[2].ToolCalls)
	})

	t.Run("trailing bare reasoning stays its own message", func(t *testing.T) {
		call := decode(`{"model":"moonshot-v1-8k","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"answer"}]}`)
		call.Items = append(call.Items, bareReasoningItem("late"))
		messages := orderedWireMessages(t, call)
		require.Len(t, messages, 3)
		require.Equal(t, "answer", messages[1].Content)
		require.Empty(t, messages[1].ReasoningContent)
		require.Equal(t, "late", messages[2].ReasoningContent)
	})

	t.Run("does not fold into named assistant", func(t *testing.T) {
		call := decode(`{"model":"moonshot-v1-8k","messages":[{"role":"user","content":"hi"},{"role":"assistant","name":"answerer","content":"answer"},{"role":"user","content":"next"}]}`)
		call.Items = insertItemAt(call.Items, 1, bareReasoningItem("think-one"))
		messages := orderedWireMessages(t, call)
		require.Len(t, messages, 4)
		require.Equal(t, "think-one", messages[1].ReasoningContent)
		require.Equal(t, "", messages[1].Name)
		require.Equal(t, "answerer", messages[2].Name)
		require.Equal(t, "answer", messages[2].Content)
		require.Empty(t, messages[2].ReasoningContent)
	})
}

func TestOrderedChatRestoredReasoningItemAdmissionLossless(t *testing.T) {
	d, err := frontend.DecodeChatRequest([]byte(`{"model":"moonshot-v1-8k","messages":[{"role":"user","content":"ask-1"},{"role":"assistant","content":"answer-one"},{"role":"user","content":"ask-2"}]}`), frontend.DecodeOptions{RouteSelector: "openai-legacy:moonshot-v1-8k"})
	require.NoError(t, err)
	baseline := *d.Call
	restored := baseline
	restored.Items = insertItemAt(baseline.Items, 1, bareReasoningItem("think-one"))

	be := backend.New(backend.Config{BaseURL: "http://127.0.0.1/v1", APIKey: "sk-test"})
	for _, tc := range []struct {
		model    string
		lossless bool
	}{
		{model: "moonshot-v1-8k", lossless: true},
		{model: "gpt-5.6", lossless: false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			cand := routing.AttemptCandidate{Primary: routing.Primary{Backend: "openai-legacy", Model: tc.model}}
			caps := be.ResolveCaps(t.Context(), restored, cand)
			replay, dialect := execbackend.EffectiveReplayDialectSupport(t.Context(), be, restored, cand)
			frozen := aipapi.DeriveProtocolRequirements(baseline)
			res := aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
				Call:               restored,
				Invocation:         restored.Invocation,
				BackendCaps:        caps,
				ReplaySupport:      replay,
				DialectSupport:     dialect,
				ProjectionTarget:   aipapi.LegacyProjectionTargetFromCaps(caps, replay),
				FrozenRequirements: &frozen,
				AttemptPolicy:      aipapi.AttemptLogSkip,
			})
			if tc.lossless {
				require.Equal(t, aipapi.NegotiationLossless, res.Kind, "restored reasoning must not downgrade-strip: %+v", res)
				require.Equal(t, aipapi.NegotiationLossless, res.Capability.Kind)
			} else {
				require.NotEqual(t, aipapi.NegotiationLossless, res.Kind, "ineligible model must keep the reasoning gate: %+v", res)
			}
		})
	}
}
