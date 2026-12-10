package backend_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	chat "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	frontchat "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
)

func TestChatHistoryRoundTrip_PreservesMessageBoundariesAndParticipants(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		history string
	}{
		{
			name: "trailing reasoning stays separate",
			history: `{"role":"assistant","content":"answer-one","reasoning_content":"reason-one"},` +
				`{"role":"assistant","content":"","reasoning_content":"reason-two"}`,
		},
		{
			name: "named reasoning cannot name an unnamed answer",
			history: `{"role":"assistant","name":"reasoner","content":"","reasoning_content":"reason-one"},` +
				`{"role":"assistant","content":"answer-two"}`,
		},
		{
			name: "named answer cannot name unnamed reasoning",
			history: `{"role":"assistant","content":"","reasoning_content":"reason-one"},` +
				`{"role":"assistant","name":"answerer","content":"answer-two"}`,
		},
		{
			name: "equal names do not prove a shared response",
			history: `{"role":"assistant","name":"same","content":"","reasoning_content":"reason-one"},` +
				`{"role":"assistant","name":"same","content":"answer-two"}`,
		},
		{
			name: "reasoning surrounding one answer stays ordered",
			history: `{"role":"assistant","content":"","reasoning_content":"before"},` +
				`{"role":"assistant","content":"answer","reasoning_content":"during"},` +
				`{"role":"assistant","content":"","reasoning_content":"after"}`,
		},
		{
			name: "interleaved reasoning cannot attach to either answer",
			history: `{"role":"assistant","content":"first"},` +
				`{"role":"assistant","content":"","reasoning_content":"between"},` +
				`{"role":"assistant","content":"second"}`,
		},
		{
			name: "reasoning and tool identity retain their message",
			history: `{"role":"assistant","content":"","reasoning_content":"separate"},` +
				`{"role":"assistant","name":"caller","content":null,"reasoning_content":"think\\opaque\n\"bytes\"","tool_calls":[{"id":"call_exact-01","type":"function","function":{"name":"find","arguments":"{ \"q\" : \"a\\\\b\" }"}}]},` +
				`{"role":"tool","tool_call_id":"call_exact-01","content":"found"},` +
				`{"role":"assistant","content":"done","reasoning_content":"conclude"}`,
		},
		{
			name:    "same-message reasoning and content remain grouped",
			history: `{"role":"assistant","name":"answerer","content":"answer","reasoning_content":"think"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := []byte(`{"model":"deepseek-flash","messages":[{"role":"user","content":"hi"},` + tc.history + `,{"role":"user","content":"continue"}]}`)
			var want struct {
				Messages []map[string]any `json:"messages"`
			}
			if err := json.Unmarshal(body, &want); err != nil {
				t.Fatal(err)
			}
			for round := range 2 {
				decoded, err := frontchat.DecodeChatRequest(body, frontchat.DecodeOptions{RouteSelector: "stub:deepseek-flash"})
				if err != nil {
					t.Fatalf("round %d decode: %v", round, err)
				}
				params, err := chat.ParamsForCall(decoded.Call, routing.AttemptCandidate{Primary: routing.Primary{Model: "deepseek-flash"}})
				if err != nil {
					t.Fatalf("round %d encode: %v", round, err)
				}
				body, err = json.Marshal(params)
				if err != nil {
					t.Fatal(err)
				}
				var got struct {
					Messages []map[string]any `json:"messages"`
				}
				if err := json.Unmarshal(body, &got); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got.Messages, want.Messages) {
					t.Fatalf("round %d changed history:\n got: %#v\nwant: %#v\nwire: %s", round, got.Messages, want.Messages, body)
				}
			}
		})
	}
}
