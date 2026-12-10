package backend_test

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	filestore "github.com/aiproxer/aiproxer/internal/infra/continuation"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	frontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	refanthropic "github.com/aiproxer/aiproxer/internal/refbackend/anthropicmessages"
	"github.com/aiproxer/aiproxer/internal/testkit/tempdir"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/stretchr/testify/require"
)

// The empty-result normalization oracle is TestAnthropicEmptyResults_CandidateRecordedBodies.
// Inline system placement and text/tool ordering follow the pinned Anthropic Messages fixtures.
func TestOrderedAnthropic_RecordReplayProviderBodies(t *testing.T) {
	for _, content := range []string{"", `,"content":null`, `,"content":""`, `,"content":[]`, `,"content":[{"type":"text","text":" first\n"},{"type":"text","text":"second " }]`} {
		t.Run(content, func(t *testing.T) {
			body := `{"model":"fixture","max_tokens":64,"system":"stale request policy","metadata":{"user_id":"application-user"},"messages":[
				{"role":"user","content":"question"},
				{"role":"system","content":"inline policy"},
				{"role":"assistant","content":[{"type":"thinking","thinking":"think","signature":"signed"},{"type":"text","text":"I cannot comply"},{"type":"tool_use","id":"c","name":"work","input":{ "b":2, "a":1 }},{"type":"text","text":"after","cache_control":{"type":"ephemeral"}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"c"` + content + `},{"type":"text","text":"continue","cache_control":{"type":"ephemeral"}}]}]}`
			d, err := frontend.DecodeMessageRequest([]byte(body), frontend.DecodeOptions{RouteSelector: "backend:fixture"})
			require.NoError(t, err)
			require.True(t, d.Call.HasItemAuthority())
			require.Zero(t, len(d.Call.Messages))
			require.NoError(t, d.Call.Validate())
			parent := d.Call
			for i := range parent.Items {
				parent.Items[i].MessageEnvelope.Metadata = map[string]string{"proxy-only": "must-not-leak"}
			}

			path := filepath.Join(tempdir.Canonical(t), "records.json")
			store, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
			require.NoError(t, err)
			scope := aipcont.Scope{TenantID: "tenant", PrincipalID: "alice"}
			policy := aipcont.StoragePolicy{Mode: aipcont.PersistencePersistent}
			id, err := store.Reserve(t.Context(), scope, policy)
			require.NoError(t, err)
			recorder := aipcont.NewStreamRecorder(aipcont.TerminalRecorder{Store: store}, aipcont.ContinuationRecord{ID: id, Scope: scope, Policy: policy, InputItems: parent.Items}, func() {})
			recorder.Observe(t.Context(), aipapi.Event{Kind: aipapi.EventResponseFinished})
			require.NoError(t, recorder.Close())
			require.NoError(t, store.Close())
			reopened, err := filestore.NewFileStore(path, aipcont.DefaultStorageLimits())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			record, err := aipcont.Lookup(t.Context(), reopened, scope, id)
			require.NoError(t, err)
			require.Len(t, record.InputItems, len(parent.Items))
			encoded, err := json.Marshal(record)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), "stale request policy")
			active := aipapi.CloneCall(*parent)
			active.Instructions[0].Parts[0].Text = "active request policy"
			active.Items = []aipapi.Item{}
			resumed, _, err := aipcont.MaterializeCall(t.Context(), aipcont.MaterializeInput{Store: reopened, Scope: scope, StartID: id}, active)
			require.NoError(t, err)
			require.NoError(t, resumed.Validate())
			require.NoError(t, aipapi.ResolveOrderedCacheBreakpoints(resumed))
			require.Equal(t, active.Instructions, resumed.Instructions)
			require.Zero(t, len(resumed.Messages))

			handler := refanthropic.NewHandler(refanthropic.Config{})
			server := httptest.NewServer(handler)
			defer server.Close()
			be := backend.NewBackend(backend.Config{BaseURL: server.URL, APIKey: "fixture", SupportsClientOrderedCacheBreakpoints: true})
			direct := aipapi.CloneCall(*parent)
			direct.Instructions = active.Instructions
			for _, input := range []aipapi.Call{direct, resumed} {
				target := aipapi.DefaultLegacyProjectionTarget(be.Caps, be.ReplaySupport)
				target.SupportedExtensions = be.DialectSupport.ExtensionTypes
				adapted, err := aipapi.AdaptCallForCandidate(input, target)
				require.NoError(t, err)
				stream, err := be.Open(t.Context(), adapted, routing.AttemptCandidate{Primary: routing.Primary{Model: "fixture"}})
				require.NoError(t, err)
				collected, err := aipapi.Collect(t.Context(), stream)
				require.NoError(t, err)
				require.True(t, collected.FinishReceived)
				require.Nil(t, collected.TerminalError)
			}
			recorded := handler.Requests()
			require.Len(t, recorded, 2)
			require.Equal(t, recorded[0].Body, recorded[1].Body)
			provider := string(recorded[1].Body)
			require.Contains(t, provider, "active request policy")
			require.NotContains(t, provider, "stale request policy")
			require.NotContains(t, provider, "must-not-leak")
			require.NotContains(t, provider, "message_envelope")
			var wire struct {
				System   []map[string]any
				Metadata map[string]string
				Messages []struct {
					Role    string
					Content []map[string]json.RawMessage
				}
			}
			require.NoError(t, json.Unmarshal(recorded[1].Body, &wire))
			require.Len(t, wire.System, 1)
			require.Equal(t, "active request policy", wire.System[0]["text"])
			require.Equal(t, "application-user", wire.Metadata["user_id"])
			require.Len(t, wire.Messages, 4)
			require.Equal(t, "system", wire.Messages[1].Role)
			require.JSONEq(t, `"inline policy"`, string(wire.Messages[1].Content[0]["text"]))
			require.Len(t, wire.Messages[2].Content, 4)
			require.JSONEq(t, `"signed"`, string(wire.Messages[2].Content[0]["signature"]))
			require.JSONEq(t, `"I cannot comply"`, string(wire.Messages[2].Content[1]["text"]))
			require.JSONEq(t, `"work"`, string(wire.Messages[2].Content[2]["name"]))
			require.JSONEq(t, `{"a":1,"b":2}`, string(wire.Messages[2].Content[2]["input"]))
			require.Contains(t, wire.Messages[2].Content[3], "cache_control")
			require.Contains(t, wire.Messages[3].Content[1], "cache_control")
			if !strings.Contains(content, "first") {
				require.NotContains(t, wire.Messages[3].Content[0], "content")
			} else {
				require.JSONEq(t, `[{"type":"text","text":" first\nsecond "}]`, string(wire.Messages[3].Content[0]["content"]))
			}
		})
	}
}
