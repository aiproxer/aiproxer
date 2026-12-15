//go:build integration

package runtimebundle_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestCanonicalSpillHost_ProxyMemoryCapturesAndRecalls(t *testing.T) {
	dir := canonicalSpillTestDir(t)
	t.Setenv("AIP_SPILL_HOST_FIXTURE_KEY", "fixture")
	const (
		token     = "memory-fixture-client-token"
		workspace = "/workspace/aip-spill-memory-fixture"
		visible   = "turn completed"
		learned   = "learned fixture memory summary"
		phaseOne  = `{"raw_memory":"fixture memory extraction","rollout_summary":"fixture rollout summary","rollout_slug":"spill-fixture"}`
		phaseTwo  = `{"memory_md":"# Fixture project memory","memory_summary":"` + learned + `"}`
	)
	type upload struct {
		Model  string
		Stream bool
		Input  []struct {
			Role    string
			Content []struct{ Text string }
		}
	}
	sends := make(chan upload, 12)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		var got upload
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&got); err != nil {
			http.Error(w, "invalid Responses request", http.StatusBadRequest)
			return
		}
		select {
		case sends <- got:
		default:
			http.Error(w, "unexpected attempt", http.StatusInternalServerError)
			return
		}
		text := visible
		switch got.Model {
		case "extract":
			text = phaseOne
		case "consolidate":
			text = phaseTwo
		}
		if got.Stream {
			writeOpenResponsesSpillFixture(w, text)
			return
		}
		encoded, _ := json.Marshal(text)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"resp_fixture","object":"response","status":"completed","model":%q,"output":[{"id":"msg_fixture","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":%s}]}],"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}`, got.Model, encoded)
	}))
	t.Cleanup(upstream.Close)

	observed := make(chan int64, 2)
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
continuity:
  store: sqlite
  sqlite_path: %q
secure_session:
  store: memory
  non_durable_warning: silent
plugins:
  frontends:
    - id: openresponses
      enabled: true
      config: {}
  backends:
    - kind: custom-openresponses-compatible
      id: target
      enabled: true
      config:
        backend_prefix: target
        api_key_env_var_root: AIP_SPILL_HOST_FIXTURE_KEY
        base_url: %q
        capabilities: [streaming, tools, vision, documents, reasoning, parallel_tool_calls, ordered_items, assistant_phase, item_references, compaction, opaque_extensions, structured_outputs]
        models:
          source: inline
          items:
            - canonical_id: target/fixture
              native_id: fixture
            - canonical_id: target/extract
              native_id: extract
            - canonical_id: target/consolidate
              native_id: consolidate
  features:
    - id: proxy-memory
      enabled: true
      config:
        principals: [spill-fixture]
        extract_route: target:extract
        consolidate_route: target:consolidate
        sqlite_path: %q
        min_idle: 30ms
        poll_interval: 30ms
        recall_timeout: 2s
`, token, filepath.Join(dir, "continuity.db"), upstream.URL+"/v1", filepath.Join(dir, "fixture-memory.db")), func(_ context.Context, call *aipapi.Call) {
		observed <- canonicalSpilledTextLen(*call)
	})

	containsText := func(got upload, role, content string) bool {
		for _, msg := range got.Input {
			if role != "" && role != msg.Role {
				continue
			}
			for _, part := range msg.Content {
				if strings.Contains(part.Text, content) {
					return true
				}
			}
		}
		return false
	}
	next := func(model string) upload {
		t.Helper()
		select {
		case got := <-sends:
			require.Equal(t, model, got.Model)
			return got
		case <-time.After(5 * time.Second):
			t.Fatalf("no upstream request for %s", model)
			return upload{}
		}
	}
	instruction := strings.Repeat("fixture instruction\n", 4<<10) + "Working directory: " + workspace
	post := func(prompt string) {
		t.Helper()
		body := fmt.Sprintf(`{"model":"target:fixture","stream":true,"store":false,"instructions":%q,"input":%q}`,
			instruction, prompt)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/openresponses/v1/responses", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", "codex_cli_rs/1.2.3")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), visible)
		require.Contains(t, rec.Body.String(), "event: response.completed")
		require.NotContains(t, rec.Body.String(), learned)
		assertNoCanonicalSpillFiles(t, dir)
	}

	prompt := "fixture-head " + strings.Repeat("sample ", 11<<10) + "fixture-tail"
	post(prompt)
	require.Len(t, observed, 1)
	require.Equal(t, int64(len(prompt)+len(instruction)), <-observed)
	first := next("fixture")
	require.True(t, containsText(first, "user", prompt), "first upstream turn lost prompt")
	require.False(t, containsText(first, "", learned), "new project unexpectedly recalled memory")
	extract := next("extract")
	require.True(t, containsText(extract, "", prompt), "extraction missed the exact persisted spill-backed prompt")
	consolidate := next("consolidate")
	require.True(t, containsText(consolidate, "", "fixture memory extraction"), "consolidation missed extraction")

	const bank = "/v1/aip/memory/"
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	require.Eventually(t, func() bool {
		list := get(strings.TrimSuffix(bank, "/"))
		var state struct{ Banks []struct{ Scope string } }
		if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &state) != nil || len(state.Banks) != 1 {
			return false
		}
		detail := get(bank + state.Banks[0].Scope)
		return detail.Code == http.StatusOK && strings.Contains(detail.Body.String(), learned)
	}, 5*time.Second, 25*time.Millisecond, "consolidation never published the caller's bank")

	const nextPrompt = "New session in the same project."
	post(nextPrompt)
	require.Len(t, observed, 1)
	require.Equal(t, int64(len(instruction)), <-observed)
	recall := next("fixture")
	require.True(t, containsText(recall, "system", learned) || containsText(recall, "developer", learned), "published summary was not injected as an instruction")
	require.True(t, containsText(recall, "user", nextPrompt), "recall changed the user prompt")
}
