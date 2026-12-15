package openailegacy_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	filestore "github.com/aiproxer/aiproxer/internal/infra/continuation"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	frontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/testkit/tempdir"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/stretchr/testify/require"
)

func TestOrderedChatRecordReplay(t *testing.T) {
	largeArguments := `{"patch":"` + strings.Repeat("x", 300*1024) + `"}`
	require.Len(t, largeArguments, 307212)
	quotedLarge, err := json.Marshal(largeArguments)
	require.NoError(t, err)
	for i, tc := range []struct {
		name                    string
		assistant               string
		deprecatedArgumentsJSON string
	}{
		{assistant: `{"role":"assistant","name":"agent","content":"before","reasoning_content":"thought","tool_calls":[{"id":"c","type":"function","function":{"name":"work","arguments":" {\"x\": 1} "}}]}`},
		{assistant: `{"role":"assistant","name":"agent","content":null,"refusal":"  no\n","tool_calls":[{"id":"c","type":"function","function":{"name":"work","arguments":"not JSON {"}}]}`},
		{assistant: `{"role":"assistant","content":[{"type":"text","text":"first"},{"type":"text","text":" \n "}],"refusal":""}`},
		{assistant: `{"role":"assistant","refusal":""}`},
		{assistant: `{"role":"assistant","content":[{"type":"refusal","refusal":""}]}`},
		{assistant: `{"role":"assistant","function_call":{"name":"old","arguments":"not JSON {"}}`, deprecatedArgumentsJSON: `"not JSON {"`},
		{name: "large-modern", assistant: `{"role":"assistant","content":null,"tool_calls":[{"id":"c","type":"function","function":{"name":"work","arguments":` + string(quotedLarge) + `}}]}`},
		{name: "large-deprecated", assistant: `{"role":"assistant","function_call":{"name":"old","arguments":` + string(quotedLarge) + `}}`, deprecatedArgumentsJSON: string(quotedLarge)},
	} {
		name := tc.name
		if name == "" {
			name = fmt.Sprintf("case-%d", i)
		}
		t.Run(name, func(t *testing.T) {
			assistant := tc.assistant
			source := `{"model":"m","messages":[{"role":"user","name":"","content":"question"},` + assistant + `,{"role":"tool","tool_call_id":"c","content":{"value":[1,true]}},{"role":"assistant","content":"same"},{"role":"assistant","content":"same"}]}`
			decoded, err := frontend.DecodeChatRequest([]byte(source), frontend.DecodeOptions{RouteSelector: "openai-legacy:m"})
			require.NoError(t, err)
			parent := decoded.Call
			parent.Instructions = []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("stale request policy")}}}
			for i := range parent.Items {
				parent.Items[i].MessageEnvelope.Metadata = map[string]string{"proxy-only": "must-not-leak"}
			}
			require.NoError(t, parent.Validate())

			path := filepath.Join(tempdir.Canonical(t), "records.json")
			store, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
			require.NoError(t, err)
			owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "alice"}
			policy := aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent}
			id, err := store.Reserve(t.Context(), owner, policy)
			require.NoError(t, err)
			recorder := aipcont.NewStreamRecorder(aipcont.TerminalRecorder{Store: store}, aipcont.ContinuationRecord{ID: id, Scope: owner, Policy: policy, InputItems: parent.Items}, func() {})
			recorder.Observe(t.Context(), aipapi.Event{Kind: aipapi.EventResponseFinished})
			require.NoError(t, recorder.Close())
			require.NoError(t, store.Close())
			reopened, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			record, err := aipcont.Lookup(t.Context(), reopened, owner, id)
			require.NoError(t, err)
			require.Len(t, record.InputItems, len(parent.Items))
			encoded, err := json.Marshal(record)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), "stale request policy")
			require.Contains(t, string(encoded), "message_envelope")

			active := aipapi.CloneCall(*parent)
			active.Instructions[0].Parts[0].Text = "active request policy"
			active.Items = []aipapi.Item{}
			resumed, _, err := aipcont.MaterializeCall(t.Context(), aipcont.MaterializeInput{Store: reopened, Scope: owner, StartID: id}, active)
			require.NoError(t, err)
			require.NoError(t, resumed.Validate())
			require.True(t, resumed.HasItemAuthority())
			require.Equal(t, active.Instructions, resumed.Instructions)
			// Proxy metadata is deliberately not persisted; message boundaries/names/content are.
			expected := aipapi.CloneCall(*parent)
			expected.Instructions = active.Instructions
			for i := range expected.Items {
				expected.Items[i].MessageEnvelope.Metadata = nil
			}
			expectedJSON, err := json.Marshal(expected.Items)
			require.NoError(t, err)
			resumedJSON, err := json.Marshal(resumed.Items)
			require.NoError(t, err)
			require.JSONEq(t, string(expectedJSON), string(resumedJSON))

			bodies := make(chan []byte, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					http.Error(w, "read", 400)
					return
				}
				bodies <- body
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl_test\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer server.Close()
			be := backend.New(backend.Config{BaseURL: server.URL + "/v1", APIKey: "sk-test"})
			candidate := routing.AttemptCandidate{Primary: routing.Primary{Model: "deepseek-r1"}}
			direct := aipapi.CloneCall(*parent)
			direct.Instructions = active.Instructions
			for _, input := range []aipapi.Call{direct, resumed} {
				support := be.ResolveCaps(t.Context(), input, candidate)
				replay := be.ResolveReplaySupport(t.Context(), input, candidate)
				adapted, err := aipapi.AdaptCallForCandidate(input, aipapi.DefaultLegacyProjectionTarget(support, replay))
				require.NoError(t, err)
				require.True(t, adapted.HasItemAuthority())
				stream, err := be.Open(t.Context(), adapted, candidate)
				require.NoError(t, err)
				_, err = aipapi.Collect(t.Context(), stream)
				require.NoError(t, err)
			}
			before, after := <-bodies, <-bodies
			require.Equal(t, before, after, "record/reopen/materialize must preserve full provider bytes")
			require.NotContains(t, string(after), "stale request policy")
			require.NotContains(t, string(after), "must-not-leak")
			require.NotContains(t, string(after), "message_envelope")
			require.Contains(t, string(after), "active request policy")
			var wire struct{ Messages []map[string]json.RawMessage }
			require.NoError(t, json.Unmarshal(after, &wire))
			require.Len(t, wire.Messages, 6, "two adjacent equal assistant messages must stay separate")
			require.JSONEq(t, `""`, string(wire.Messages[1]["name"]))
			require.JSONEq(t, `"same"`, string(wire.Messages[4]["content"]))
			require.JSONEq(t, `"same"`, string(wire.Messages[5]["content"]))
			require.JSONEq(t, `"{\"value\":[1,true]}"`, string(wire.Messages[3]["content"]))
			if tc.deprecatedArgumentsJSON != "" {
				require.JSONEq(t, `{"role":"assistant","content":null,"tool_calls":[{"id":"chat-function-1","type":"function","function":{"name":"old","arguments":`+tc.deprecatedArgumentsJSON+`}}]}`, string(mustMarshalOrderedRecordMessage(t, wire.Messages[2])))
			} else {
				require.JSONEq(t, assistant, string(mustMarshalOrderedRecordMessage(t, wire.Messages[2])))
			}
		})
	}
}

func mustMarshalOrderedRecordMessage(t *testing.T, message map[string]json.RawMessage) []byte {
	t.Helper()
	raw, err := json.Marshal(message)
	require.NoError(t, err)
	return raw
}
