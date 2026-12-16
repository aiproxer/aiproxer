//go:build integration

package runtimebundle_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/stretchr/testify/require"
)

func TestCanonicalSpillHost_ResponsesToChatParityAndReplay(t *testing.T) {
	spillDir := canonicalSpillTestDir(t)
	t.Setenv("AIP_SPILL_HOST_FIXTURE_KEY", "fixture")
	const token = "spill-fixture-client-token-not-a-credential"
	type send struct {
		body      []byte
		first     bool
		spill     int
		length    int64
		readError error
	}
	sends := make(chan send, 2)
	var ledger *spill.Ledger
	firstRead := make(chan struct{}, 1)
	firstCanceled := make(chan struct{}, 1)
	releaseHeld := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+token {
			http.Error(w, "ingress authentication leaked upstream", http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/v1/models", "/first/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"fixture"}]}`)
		case "/v1/chat/completions", "/first/v1/chat/completions":
			first := strings.HasPrefix(r.URL.Path, "/first/")
			body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			select {
			case sends <- send{body: body, first: first, spill: canonicalSpillResident(ledger), length: r.ContentLength, readError: err}:
			default:
				http.Error(w, "unexpected attempt", http.StatusInternalServerError)
				return
			}
			parallel := bytes.Contains(body, []byte("parallel-fixture"))
			if first && bytes.Contains(body, []byte("held-fixture")) {
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-fixture\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"held-out\"}}]}\n\n")
				_ = http.NewResponseController(w).Flush()
				select {
				case <-releaseHeld:
				case <-r.Context().Done():
				}
				return
			}
			if first {
				if parallel {
					firstRead <- struct{}{}
					<-r.Context().Done()
					firstCanceled <- struct{}{}
				} else {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = io.WriteString(w, `{"error":{"message":"fixture unavailable","type":"server_error"}}`)
				}
				return
			}
			if parallel {
				select {
				case <-firstRead:
				case <-r.Context().Done():
					return
				}
			}
			if bytes.Contains(body, []byte("repair-fixture")) {
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				_, _ = io.WriteString(w, `data: {"id":"chatcmpl-fixture","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_weather","type":"function","function":{"name":"get_weather","arguments":"{\"location\":\"NYC\""}}]}}]}`+"\n\n"+
					`data: {"id":"chatcmpl-fixture","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
				return
			}
			if !bytes.Contains(body, []byte(`"stream":true`)) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"chatcmpl-fixture","object":"chat.completion","model":"fixture","choices":[{"index":0,"message":{"role":"assistant","content":"fixture-ok"},"finish_reason":"stop"}]}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-fixture\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fixture-ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	cfgPath := filepath.Join(t.TempDir(), "canonical-spill-host.yaml")
	cfg := fmt.Sprintf(`server:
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
routing:
  max_attempts: 2
continuity:
  in_memory: true
  store: memory
diagnostics:
  enabled: false
plugins:
  frontends:
    - id: openai-responses
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: target
      enabled: true
      config:
        backend_prefix: target
        base_url: %q
    - kind: custom-openai-legacy-compatible
      id: first
      enabled: true
      config:
        backend_prefix: first
        api_key_env_var_root: AIP_SPILL_HOST_FIXTURE_KEY
        base_url: %q
  features:
    - id: tool-call-repair
      enabled: true
      config:
        mode: conservative
        on_unrepairable: error
`, token, upstream.URL+"/v1", upstream.URL+"/first/v1")
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))
	type lengths struct{ text, raw int64 }
	observed := make(chan lengths, 1)
	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath: cfgPath,
		Mandatory:  aipsdk.StandardDistributionRequirements(),
		LogWriter:  io.Discard,
		HandlerComposer: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
			ledger = in.Frontends.SpillLedger
			in.Frontends.Executor = canonicalSpillObserver{in.Frontends.Executor, func(_ context.Context, call *aipapi.Call) {
				stored := lengths{text: canonicalSpilledTextLen(*call)}
				for _, item := range aipapi.NormalizedItems(*call) {
					if item.ToolResult != nil && item.ToolResult.OutputBlob != nil {
						stored.raw += item.ToolResult.OutputLen()
					}
				}
				observed <- stored
			}}
			return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
		},
	})
	require.NoError(t, err)
	hostServeCleanup(t, host)

	prompt := strings.Repeat("sample", 16<<10) + ` end \ <é>`
	t.Run("unauthenticated large create never reaches ingress execution", func(t *testing.T) {
		payload := fmt.Sprintf(`{"model":"target:fixture","input":%q}`, prompt)
		rec := postCanonicalSpill(t, host.HTTPHandler(), "/v1/responses", payload)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.Empty(t, observed)
		require.Empty(t, sends)
		assertNoCanonicalSpillFiles(t, spillDir)
	})
	postAuthenticated := func(t *testing.T, payload string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		host.HTTPHandler().ServeHTTP(rec, req)
		return rec
	}
	var oracle []byte
	for _, tc := range []struct {
		name       string
		prompt     string
		gzip       bool
		firstRoute string
		wantSpill  int
	}{
		{name: "below threshold", prompt: prompt[:32<<10]},
		{name: "spills identity", prompt: prompt, wantSpill: 1},
		{name: "spills gzip", prompt: prompt, gzip: true, wantSpill: 1},
		{name: "sequential inline", prompt: prompt[:32<<10], firstRoute: "first:fixture|"},
		{name: "sequential spilled", prompt: prompt, firstRoute: "first:fixture|", wantSpill: 1},
		{name: "parallel inline", prompt: "parallel-fixture " + prompt[:32<<10], firstRoute: "first:fixture!"},
		{name: "parallel spilled", prompt: "parallel-fixture " + prompt, firstRoute: "first:fixture!", wantSpill: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			defer func() {
				for len(sends) != 0 {
					<-sends
				}
			}()
			payload := fmt.Sprintf(`{"model":%q,"stream":%t,"input":%q}`, tc.firstRoute+"target:fixture", tc.firstRoute == "", tc.prompt)
			var body io.Reader = strings.NewReader(payload)
			if tc.gzip {
				var buf bytes.Buffer
				gz := gzip.NewWriter(&buf)
				_, err := io.WriteString(gz, payload)
				require.NoError(t, err)
				require.NoError(t, gz.Close())
				body = &buf
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", body)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			if tc.gzip {
				req.Header.Set("Content-Encoding", "gzip")
			}
			rec := httptest.NewRecorder()
			host.HTTPHandler().ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "fixture-ok")
			select {
			case stored := <-observed:
				require.Equal(t, lengths{text: int64(tc.wantSpill * len(tc.prompt))}, stored)
			default:
				t.Fatal("no canonical call reached the executor")
			}
			wantAttempts := 1
			if tc.firstRoute != "" {
				wantAttempts = 2
			}
			sawFirst := false
			var firstSend []byte
			for range wantAttempts {
				var got send
				select {
				case got = <-sends:
				default:
					t.Fatal("missing expected upstream Chat send")
				}
				if got.first {
					require.False(t, sawFirst, "first candidate must be attempted only once")
					sawFirst = true
				}
				require.NoError(t, got.readError)
				require.Equal(t, int64(len(got.body)), got.length)
				require.Equal(t, tc.wantSpill, got.spill)
				assertSpillHostPrompt(t, got.body, tc.prompt)
				if firstSend == nil {
					firstSend = got.body
				} else {
					require.True(t, bytes.Equal(firstSend, got.body), "candidate did not replay the same upstream bytes")
				}
				if tc.prompt == prompt && tc.firstRoute == "" {
					if oracle == nil {
						oracle = got.body
					} else {
						require.True(t, bytes.Equal(oracle, got.body), "upstream bytes changed with storage or compression")
					}
				}
			}
			require.Equal(t, tc.firstRoute != "", sawFirst)
			require.Empty(t, sends, "unexpected additional upstream attempts")
			if strings.HasSuffix(tc.firstRoute, "!") {
				select {
				case <-firstCanceled:
				case <-ctx.Done():
					t.Fatal("race loser was not canceled")
				}
			}
			assertNoCanonicalSpillFiles(t, spillDir)
		})
	}

	t.Run("raw tool result translates intact", func(t *testing.T) {
		text := strings.Repeat("result", 12<<10) + " <é>"
		output := fmt.Sprintf(`{"value":%q}`, text)
		payload := fmt.Sprintf(`{"model":"target:fixture","stream":true,"input":[{"type":"message","role":"user","content":"original question"},{"type":"function_call","call_id":"call_a","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"call_a","output":%s}]}`, output)
		rec := postAuthenticated(t, payload)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "fixture-ok")
		select {
		case stored := <-observed:
			require.Equal(t, lengths{raw: int64(len(output))}, stored)
		default:
			t.Fatal("no canonical call reached the executor")
		}
		select {
		case got := <-sends:
			require.NoError(t, got.readError)
			require.Equal(t, 1, got.spill)
			var request struct {
				Messages []struct {
					Role    string
					CallID  string `json:"tool_call_id"`
					Content json.RawMessage
				}
			}
			require.NoError(t, json.Unmarshal(got.body, &request))
			require.Len(t, request.Messages, 3)
			result := request.Messages[2]
			require.Equal(t, "tool", result.Role)
			require.Equal(t, "call_a", result.CallID)
			var data string
			require.NoError(t, json.Unmarshal(result.Content, &data))
			require.True(t, data == output, "raw tool result bytes changed")
		default:
			t.Fatal("missing upstream upload")
		}
		assertNoCanonicalSpillFiles(t, spillDir)
	})

	t.Run("tool call repair on spilled history", func(t *testing.T) {
		text := "repair-fixture " + prompt
		payload := fmt.Sprintf(`{"model":"target:fixture","stream":true,"input":%q,"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"location":{"type":"string"}},"required":["location"],"additionalProperties":false}}]}`, text)
		rec := postAuthenticated(t, payload)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), `"arguments":"{\"location\":\"NYC\"}"`)
		require.Contains(t, rec.Body.String(), "response.completed")
		select {
		case stored := <-observed:
			require.Equal(t, lengths{text: int64(len(text))}, stored)
		default:
			t.Fatal("no canonical call reached the executor")
		}
		select {
		case got := <-sends:
			require.Len(t, sends, 0)
			require.NoError(t, got.readError)
			require.Equal(t, 1, got.spill)
			assertSpillHostPrompt(t, got.body, text)
		default:
			t.Fatal("missing upstream upload")
		}
		assertNoCanonicalSpillFiles(t, spillDir)
	})

	t.Run("committed stream releases spill at first visible commit without failover", func(t *testing.T) {
		finished := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(finished)
			host.HTTPHandler().ServeHTTP(w, r)
		}))
		defer server.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		text := "held-fixture " + prompt
		body := fmt.Sprintf(`{"model":"first:fixture|target:fixture","stream":true,"input":%q}`, text)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/responses", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := server.Client().Do(req)
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		require.Equal(t, http.StatusOK, res.StatusCode)
		reader := bufio.NewReader(res.Body)
		for {
			line, err := reader.ReadString('\n')
			require.NoError(t, err)
			if strings.Contains(line, "held-out") {
				break
			}
		}
		// First visible content commits the turn: the spill session is
		// released at commit (#2712) even though the upstream stream is
		// still open, because the upstream already consumed the body
		// and visible output forbids failover.
		require.NotNil(t, ledger)
		require.Zero(t, ledger.UsedBytes(), "spill must release at first visible commit")
		select {
		case stored := <-observed:
			require.Equal(t, lengths{text: int64(len(text))}, stored)
		default:
			t.Fatal("no canonical call reached the executor")
		}
		select {
		case got := <-sends:
			require.True(t, got.first)
			require.NoError(t, got.readError)
			require.Equal(t, 1, got.spill, "spill must be resident during the upstream upload")
			assertSpillHostPrompt(t, got.body, text)
		default:
			t.Fatal("missing committed upstream upload")
		}
		releaseHeld <- struct{}{}
		_, err = io.Copy(io.Discard, reader)
		require.NoError(t, err)
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("host did not finish disconnected stream")
		}
		require.Empty(t, sends, "visible output must prevent failover after provider disconnect")
		assertNoCanonicalSpillFiles(t, spillDir)
	})
}

type canonicalSpillObserver struct {
	aipsdk.ExecutorView
	observe func(context.Context, *aipapi.Call)
}

func (o canonicalSpillObserver) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	o.observe(ctx, call)
	return o.ExecutorView.Execute(ctx, call)
}

func assertSpillHostPrompt(t *testing.T, body []byte, want string) {
	t.Helper()
	var decoded struct {
		Messages []struct {
			Role    string
			Content json.RawMessage
		}
	}
	require.NoError(t, json.Unmarshal(body, &decoded))
	for _, msg := range decoded.Messages {
		if msg.Role != "user" {
			continue
		}
		var text string
		if json.Unmarshal(msg.Content, &text) == nil {
			if text == want {
				return
			}
			continue
		}
		var parts []struct{ Text string }
		require.NoError(t, json.Unmarshal(msg.Content, &parts))
		if len(parts) == 1 && parts[0].Text == want {
			return
		}
	}
	t.Fatalf("Chat payload did not preserve the full user prompt (%d bytes)", len(want))
}
