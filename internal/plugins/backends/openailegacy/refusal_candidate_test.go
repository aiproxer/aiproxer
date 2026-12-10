package openailegacy_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	frontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestRefusalCandidatePreservesChatBody(t *testing.T) {
	for _, tc := range []struct{ name, assistant, extra string }{
		{"omitted", `{"role":"assistant","refusal":"  no\n"}`, ""},
		{"null", `{"role":"assistant","content":null,"refusal":"  no\n"}`, ""},
		{"text", `{"role":"assistant","content":" \n ","refusal":"  no\n"}`, ""},
		{"array", `{"role":"assistant","content":[{"type":"text","text":"first"},{"type":"text","text":" \n "},{"type":"text","text":"last"}],"refusal":"  no\n"}`, ""},
		{"omitted empty refusal", `{"role":"assistant","refusal":""}`, ""},
		{"null empty refusal", `{"role":"assistant","content":null,"refusal":""}`, ""},
		{"text empty refusal", `{"role":"assistant","content":"text","refusal":""}`, ""},
		{"array empty refusal", `{"role":"assistant","content":[{"type":"text","text":"text"}],"refusal":""}`, ""},
		{"empty string content", `{"role":"assistant","content":"","refusal":""}`, ""},
		{"content refusal", `{"role":"assistant","content":[{"type":"refusal","refusal":"  no\n"}]}`, ""},
		{"empty content refusal", `{"role":"assistant","content":[{"type":"refusal","refusal":""}]}`, ""},
		{"top and content refusal", `{"role":"assistant","content":[{"type":"refusal","refusal":""}],"refusal":"top"}`, ""},
		{"tool companion", `{"role":"assistant","content":null,"refusal":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]}`, `,{"role":"tool","tool_call_id":"c1","content":"done"}`},
		{"reasoning companion", `{"role":"assistant","content":null,"refusal":"no","reasoning_content":"think"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoded, err := frontend.DecodeChatRequest([]byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"question"},`+tc.assistant+tc.extra+`,{"role":"user","content":"follow-up"}]}`), frontend.DecodeOptions{RouteSelector: "openai:gpt-4o-mini"})
			require.NoError(t, err)
			call := *decoded.Call
			requests := make(chan []byte, 2)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read upstream request: %v", err)
					http.Error(w, "read", http.StatusBadRequest)
					return
				}
				requests <- body
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl_test\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"stream-ok\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"chatcmpl_test\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			t.Cleanup(srv.Close)
			be := backend.New(backend.Config{BaseURL: srv.URL + "/v1", APIKey: "sk-test"})
			model := "gpt-4o-mini"
			if tc.name == "reasoning companion" {
				model = "deepseek-r1"
			}
			candidate := routing.AttemptCandidate{Primary: routing.Primary{Model: model}}
			replay := be.ResolveReplaySupport(t.Context(), call, candidate)
			send := func(input aipapi.Call) []byte {
				stream, err := be.Open(t.Context(), input, candidate)
				require.NoError(t, err)
				collected, err := aipapi.Collect(t.Context(), stream)
				require.NoError(t, err)
				require.Contains(t, collected.Text.String(), "stream-ok")
				return <-requests
			}
			direct := send(call)
			var body struct{ Messages []json.RawMessage }
			require.NoError(t, json.Unmarshal(direct, &body))
			require.JSONEq(t, tc.assistant, string(body.Messages[1]), "direct source characterization")

			ordered, err := aipapi.AdaptCallForCandidate(call, aipapi.DefaultLegacyProjectionTarget(aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems), replay))
			require.NoError(t, err)
			require.NoError(t, ordered.Validate())
			materialized, err := aipapi.MaterializeBlobs(aipapi.CloneCall(ordered))
			require.NoError(t, err)
			restored, err := aipapi.AdaptCallForCandidate(materialized, aipapi.DefaultLegacyProjectionTarget(be.Caps, replay))
			require.NoError(t, err)
			require.Len(t, restored.Items, len(call.Items), "no lost, merged or fabricated turns")
			require.Equal(t, call.Items, restored.Items, "assistant refusal and raw tool-result items stay exact")
			replayed := send(restored)
			require.Equal(t, direct, replayed, "candidate path must preserve the entire SDK request byte-for-byte")
			require.Empty(t, requests)
		})
	}
}
