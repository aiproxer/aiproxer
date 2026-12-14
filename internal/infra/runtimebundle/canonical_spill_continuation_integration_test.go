//go:build integration

package runtimebundle_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestCanonicalSpillHost_AgentLoopGuardContinuation(t *testing.T) {
	dir := canonicalSpillTestDir(t)
	type upload struct {
		body     []byte
		resident int
	}
	var ledger *spill.Ledger
	var attempts atomic.Int32
	uploads := make(chan upload, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"fixture"}]}`)
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		n := attempts.Add(1)
		if n > 2 {
			http.Error(w, "unexpected attempt", http.StatusInternalServerError)
			return
		}
		uploads <- upload{data, canonicalSpillResident(ledger)}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		const chunk = "data: {\"id\":\"chatcmpl-fixture\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":%s%s}]}\n\n"
		if n == 1 {
			_, _ = fmt.Fprintf(w, chunk, `{"content":"first-visible"}`, `,"finish_reason":"stop"`)
		} else {
			_, _ = fmt.Fprintf(w, chunk, `{"role":"assistant","content":"second-visible"}`, `,"finish_reason":"stop"`)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)

	var stored int64
	handler, ledger := canonicalSpillTestHandler(t, fmt.Sprintf(`server:
  address: "127.0.0.1:0"
continuity:
  in_memory: true
  store: memory
diagnostics:
  enabled: false
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: target
      enabled: true
      config:
        backend_prefix: target
        base_url: %q
  features:
    - id: agent-loop-guard
      enabled: true
      config:
        enabled: true
        strategy: attempt_completion
        max_protocol_reprompts: 1
`, upstream.URL+"/v1"), func(_ context.Context, call *aipapi.Call) {
		stored = canonicalSpilledTextLen(*call)
	})
	prompt := "Finish the fixture task. " + strings.Repeat("sample ", 11<<10) + " <é>"
	body := fmt.Sprintf(`{"model":"target:fixture","stream":true,"messages":[{"role":"user","content":%q}]}`, prompt)
	rec := postCanonicalSpill(t, handler, "/v1/chat/completions", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, int64(len(prompt)), stored)
	require.Equal(t, int32(2), attempts.Load(), rec.Body.String())
	require.Contains(t, rec.Body.String(), "first-visible")
	require.Contains(t, rec.Body.String(), "second-visible")
	first, next := <-uploads, <-uploads
	for _, got := range []upload{first, next} {
		require.Equal(t, 1, got.resident)
		assertSpillHostPrompt(t, got.body, prompt)
	}
	require.NotContains(t, string(first.body), "<automated-completion-protocol-repair>")
	var request struct{ Messages []struct{ Content string } }
	require.NoError(t, json.Unmarshal(next.body, &request))
	var repair bool
	for _, msg := range request.Messages {
		if strings.Contains(msg.Content, "<automated-completion-protocol-repair>") {
			require.Contains(t, msg.Content, "Retained objective:\nFinish the fixture task.")
			repair = true
		}
	}
	require.True(t, repair, "second attempt lacked the bounded approved recovery instruction")
	assertNoCanonicalSpillFiles(t, dir)
}
