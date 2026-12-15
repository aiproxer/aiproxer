//go:build integration

package runtimebundle_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/stretchr/testify/require"
)

func TestCanonicalSpillHost_ReasoningReplayClassificationAndInterleaved(t *testing.T) {
	dir := canonicalSpillTestDir(t)
	t.Setenv("OPENAI_API_KEY", "fixture")
	const (
		token        = "spill-session-fixture-token"
		reasoning    = "reasoning for the first answer"
		answer       = "fixture-answer"
		memo         = "private fixture memo"
		instructions = "Fixture thinker instructions."
		executor     = "moonshot-v1-8k"
		thinker      = "thinker-fixture"
	)
	type message struct {
		Role, Content string
		Reasoning     string `json:"reasoning_content"`
	}
	type upload struct {
		Model    string
		Messages []message
	}
	sends := make(chan upload, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"moonshot-v1-8k"},{"id":"thinker-fixture"}]}`)
		case "/v1/chat/completions":
			var got upload
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&got); err != nil {
				http.Error(w, "invalid Chat request", http.StatusBadRequest)
				return
			}
			select {
			case sends <- got:
			default:
				http.Error(w, "unexpected attempt", http.StatusInternalServerError)
				return
			}
			text, thought := answer, reasoning
			if got.Model == thinker {
				text, thought = memo, ""
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, `data: {"id":"chatcmpl-fixture","object":"chat.completion.chunk","model":%q,"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":%q}}]}`+"\n\n"+
				`data: {"id":"chatcmpl-fixture","object":"chat.completion.chunk","model":%q,"choices":[{"index":0,"delta":{"content":%q},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n", got.Model, thought, got.Model, text)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	observed := make(chan int64, 4)
	handler, _ := canonicalSpillTestHandler(t, fmt.Sprintf(`server:
  address: "127.0.0.1:0"
  auth_mode: external
access:
  mode: multi_user
auth:
  handler: local_api_key
  required_level: api_key
  local_api_keys:
    - key_id: spill-fixture
      principal_id: spill-fixture
      key: %q
      attribution: {tenant_id: spill-fixture}
observability:
  metrics:
    enabled: true
    path: /metrics
continuity:
  in_memory: true
  store: memory
secure_session:
  enabled: true
  store: memory
  non_durable_warning: silent
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - id: openai-legacy
      enabled: true
      config:
        base_url: %q
  features:
    - id: reasoning-output-preservation
      enabled: true
      config:
        action: restore
        use_builtin_catalog: true
        on_ambiguous: log_skip
        on_unrepresentable: reject
        on_state_error: reject
        state:
          ttl: 1h
          max_turns_per_session: 8
          max_reasoning_bytes_per_turn: 65536
          max_session_bytes: 1048576
    - id: session-classification
      enabled: true
      config:
        mode: heuristic
    - id: interleaved-thinking
      enabled: true
      config:
        enabled: true
        stream_to_client: hidden
        instructions: %q
`, token, upstream.URL+"/v1", instructions), func(_ context.Context, call *aipapi.Call) {
		observed <- canonicalSpilledTextLen(*call)
	})

	type carrier struct{ session, resume string }
	post := func(t *testing.T, route, ua, messages string, parent carrier, wantSpilled int64) (carrier, string) {
		t.Helper()
		body := fmt.Sprintf(`{"model":%q,"stream":true,"messages":[%s]}`, executor, messages)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", ua)
		req.Header.Set(aipsdk.HeaderRoute, route)
		if parent.session != "" {
			req.Header.Set(aipsdk.HeaderSessionID, parent.session)
			req.Header.Set(aipsdk.HeaderResumeToken, parent.resume)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), answer)
		require.Contains(t, rec.Body.String(), "data: [DONE]")
		require.Len(t, observed, 1)
		require.Equal(t, wantSpilled, <-observed)
		assertNoCanonicalSpillFiles(t, dir)
		session := carrier{rec.Header().Get(aipsdk.HeaderSessionID), rec.Header().Get(aipsdk.HeaderResumeToken)}
		require.NotEmpty(t, session.session)
		if parent.session == "" {
			require.NotEmpty(t, session.resume)
		} else {
			require.Equal(t, parent.session, session.session)
		}
		return session, rec.Body.String()
	}

	const user = `{"role":"user","content":%q}`
	prompt := "Preserve the fixture history. " + strings.Repeat("sample ", 11<<10) + " <é>"
	initial := fmt.Sprintf(user, prompt)
	followup := initial + fmt.Sprintf(`,{"role":"assistant","content":%q},`+user, answer, "Continue the fixture.")
	t.Run("restores reasoning and preserves classification on resume", func(t *testing.T) {
		t.Cleanup(func() {
			for len(sends) != 0 {
				<-sends
			}
		})
		model := "openai-legacy:" + executor
		parent, _ := post(t, model, "codex_cli_rs/1.2.3", initial, carrier{}, int64(len(prompt)))
		require.Len(t, sends, 1)
		first := <-sends
		require.Len(t, first.Messages, 1)
		require.True(t, first.Messages[0].Content == prompt, "first turn lost history")
		_, _ = post(t, model, "fixture-resume", followup, parent, int64(len(prompt)))
		require.Len(t, sends, 1)
		replayed := <-sends
		require.Len(t, replayed.Messages, 3)
		require.True(t, replayed.Messages[0].Content == prompt, "replay lost history")
		require.Equal(t, message{Role: "assistant", Content: answer, Reasoning: reasoning}, replayed.Messages[1])
		require.Equal(t, message{Role: "user", Content: "Continue the fixture."}, replayed.Messages[2])

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		var classification []string
		for line := range strings.SplitSeq(rec.Body.String(), "\n") {
			if strings.HasPrefix(line, "aip_session_classification_") {
				classification = append(classification, line)
			}
		}
		require.Contains(t, classification, `aip_session_classification_transitions_total{confidence="high",evidence="client_family.codex",source="local_identity"} 1`)
		require.Contains(t, classification, `aip_session_classification_evaluations_total{mode="heuristic",outcome="restored"} 1`)
	})

	t.Run("hidden thinker memo reaches only executor", func(t *testing.T) {
		hasHistory := func(messages []message) bool {
			return slices.ContainsFunc(messages, func(msg message) bool {
				return msg.Role == "user" && msg.Content == prompt
			})
		}
		model := "[thinker]openai-legacy:" + thinker + "^openai-legacy:" + executor
		parent, _ := post(t, model, "fixture", initial, carrier{}, int64(len(prompt)))
		require.Len(t, sends, 1)
		require.Equal(t, executor, (<-sends).Model)
		_, output := post(t, model, "fixture", followup, parent, int64(len(prompt)))
		require.NotContains(t, output, memo)
		require.Len(t, sends, 2)
		planned, executed := <-sends, <-sends
		require.Equal(t, thinker, planned.Model)
		require.Equal(t, executor, executed.Model)
		require.True(t, hasHistory(planned.Messages), "thinker missed spill history")
		require.Contains(t, planned.Messages[0].Content, instructions)
		require.True(t, hasHistory(executed.Messages), "executor missed spill history")
		require.Contains(t, executed.Messages[len(executed.Messages)-1].Content, memo)
	})
}
