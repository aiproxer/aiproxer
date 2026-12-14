//go:build integration

package runtimebundle_test

import (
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

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/stretchr/testify/require"
)

func TestCanonicalSpillHost_OpenResponsesFileAndToolResults(t *testing.T) {
	dir := canonicalSpillTestDir(t)
	t.Setenv("AIP_SPILL_HOST_FIXTURE_KEY", "fixture")
	type upload struct {
		body     []byte
		resident int
		err      error
		length   int64
	}
	var ledger *spill.Ledger
	sends := make(chan upload, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"fixture"}]}`)
		case "/v1/responses":
			data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			select {
			case sends <- upload{data, canonicalSpillResident(ledger), err, r.ContentLength}:
			default:
				http.Error(w, "unexpected attempt", http.StatusInternalServerError)
				return
			}
			writeOpenResponsesSpillFixture(w, "fixture-ok")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	const workspace = "/home/dev/projects/aiproxer-example-project"
	const virtual = "/.__aip_v1__/w_hr7xnivm5at2ku356qya/"
	const suffix = "pkg/aipapi/call.go"
	var blobs [3]int64
	handler, ledger := canonicalSpillTestHandler(t, fmt.Sprintf(`server:
  address: "127.0.0.1:0"
continuity:
  in_memory: true
  store: memory
diagnostics:
  enabled: false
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
        models:
          source: inline
          items:
            - canonical_id: target/fixture
              native_id: fixture
  features:
    - id: ref-workspace-guard
      enabled: true
      config:
        project_root: %q
    - id: path_virtualization
      enabled: true
      config:
        enabled: true
        mode: rewrite
        tool_profiles:
          - names: [lookup]
            opaque_result_mode: path_tokens
`, upstream.URL+"/v1", workspace), func(_ context.Context, call *aipapi.Call) {
		for _, item := range call.Items {
			for _, part := range item.Content {
				if part.FileDataBlob != nil {
					blobs[0] += part.FileDataLen()
				}
			}
			if tr := item.ToolResult; tr != nil {
				if tr.OutputBlob != nil {
					blobs[1] += tr.OutputLen()
				}
				for _, part := range tr.Parts {
					if part.TextBlob != nil {
						blobs[2] += part.TextLen()
					}
				}
			}
		}
	})

	fileData := strings.Repeat("YWJj", 16<<10) + "ZA=="
	result := strings.Repeat("out ", 18<<10) + "\nend <é>"
	pathResult := result + "\n" + workspace + "/" + suffix
	const ref = "https://example.test/fixture.pdf"
	const fixture = `{"model":"target:fixture","stream":true,"store":false,"input":[
		{"type":"message","role":"user","content":[{"type":"input_file","file_data":%q,"file_url":%q,"filename":"fixture.pdf"}]},
		{"type":"function_call","call_id":"call_a","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_a","output":%q},
		{"type":"function_call","call_id":"call_b","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_b","output":[{"type":"input_text","text":%q}]}
	]}`
	rec := postCanonicalSpill(t, handler, "/openresponses/v1/responses", fmt.Sprintf(fixture, fileData, ref, result, pathResult))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "fixture-ok")
	require.Contains(t, rec.Body.String(), "response.completed")
	require.Equal(t, [3]int64{int64(len(fileData)), int64(len(result)), int64(len(pathResult))}, blobs)
	var got upload
	select {
	case got = <-sends:
	default:
		t.Fatal("no upstream upload")
	}
	require.NoError(t, got.err)
	require.Equal(t, 1, got.resident)
	require.Equal(t, int64(len(got.body)), got.length)
	var wire struct {
		Input []struct {
			Type, Role      string
			CallID          string `json:"call_id"`
			Name            string
			Content, Output json.RawMessage
		}
	}
	require.NoError(t, json.Unmarshal(got.body, &wire))
	require.Len(t, wire.Input, 5)
	var files []struct {
		FileData string `json:"file_data"`
		FileURL  string `json:"file_url"`
		Filename string
	}
	require.NoError(t, json.Unmarshal(wire.Input[0].Content, &files))
	require.Len(t, files, 1)
	require.True(t, files[0].FileData == fileData, "file bytes changed")
	require.Equal(t, ref, files[0].FileURL)
	require.Equal(t, "fixture.pdf", files[0].Filename)
	require.Equal(t, "function_call", wire.Input[1].Type)
	require.Equal(t, "call_a", wire.Input[1].CallID)
	require.Equal(t, "lookup", wire.Input[1].Name)
	require.Equal(t, "function_call_output", wire.Input[2].Type)
	require.Equal(t, "call_a", wire.Input[2].CallID)
	var plain string
	require.NoError(t, json.Unmarshal(wire.Input[2].Output, &plain))
	require.True(t, plain == result, "ordinary result bytes changed")
	require.Equal(t, "function_call", wire.Input[3].Type)
	require.Equal(t, "call_b", wire.Input[3].CallID)
	require.Equal(t, "lookup", wire.Input[3].Name)
	require.Equal(t, "function_call_output", wire.Input[4].Type)
	require.Equal(t, "call_b", wire.Input[4].CallID)
	var parts []struct{ Type, Text string }
	require.NoError(t, json.Unmarshal(wire.Input[4].Output, &parts))
	require.Len(t, parts, 1)
	require.Equal(t, "input_text", parts[0].Type)
	require.True(t, parts[0].Text == result+"\n"+virtual+suffix, "structured result lost bytes or missed path virtualization: tail=%q", parts[0].Text[max(0, len(parts[0].Text)-120):])
	assertNoCanonicalSpillFiles(t, dir)
}

func TestCanonicalSpillHost_RawResultCrossAuthorityCandidate(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name, backendKind := "responses-ordered-target", "custom-openresponses-compatible"
		if legacy {
			name, backendKind = "responses-cross-authority-chat-target", "custom-openai-legacy-compatible"
		}
		t.Run(name, func(t *testing.T) {
			dir := canonicalSpillTestDir(t)
			received := make(chan []byte, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, "read body", http.StatusBadRequest)
					return
				}
				received <- body
				if legacy {
					w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
					_, _ = io.WriteString(w, "data: {\"id\":\"chatcmpl-fixture\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"raw-result-ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				} else {
					writeOpenResponsesSpillFixture(w, "raw-result-ok")
				}
			}))
			t.Cleanup(upstream.Close)
			var source *aipapi.ContentBlob
			handler, _ := canonicalSpillTestHandler(t, fmt.Sprintf(`server:
  address: "127.0.0.1:0"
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
    - kind: %s
      id: target
      enabled: true
      config:
        backend_prefix: target
        base_url: %q
        models:
          source: inline
          items:
            - canonical_id: target/fixture
              native_id: fixture
`, backendKind, upstream.URL+"/v1"), func(_ context.Context, call *aipapi.Call) {
				require.True(t, call.HasItemAuthority(), "Responses ingress must use item authority")
				require.Len(t, call.Items, 2)
				if legacy {
					require.True(t, aipapi.RequiresProjectionAdaptation(*call, nil), "fixture must exercise actual cross-authority candidate projection")
				}
				source = call.Items[1].ToolResult.OutputBlob
				require.NotNil(t, source, "ordinary raw input must still be spilled at candidate ingress")
			})
			raw := `{"data":"` + strings.Repeat("雪", 24000) + `\u003c<>&"}`
			body := `{"model":"target:fixture","stream":true,"input":[{"type":"function_call","call_id":"c","name":"work","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":` + raw + `}]}`
			rec := postCanonicalSpill(t, handler, "/v1/responses", body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "raw-result-ok")
			require.Contains(t, rec.Body.String(), "response.completed")
			var uploaded []byte
			select {
			case uploaded = <-received:
			default:
				t.Fatal("candidate never reached provider")
			}
			if legacy {
				var wire struct {
					Messages []struct {
						Role, Content string
						CallID        string                `json:"tool_call_id"`
						ToolCalls     []struct{ ID string } `json:"tool_calls"`
					}
				}
				require.NoError(t, json.Unmarshal(uploaded, &wire))
				require.Len(t, wire.Messages, 2)
				require.Equal(t, "assistant", wire.Messages[0].Role)
				require.Len(t, wire.Messages[0].ToolCalls, 1)
				require.Equal(t, "c", wire.Messages[0].ToolCalls[0].ID)
				require.Equal(t, "tool", wire.Messages[1].Role)
				require.Equal(t, "c", wire.Messages[1].CallID)
				require.Equal(t, raw, wire.Messages[1].Content)
			} else {
				var wire struct {
					Input []struct {
						Type, Output string
						CallID       string `json:"call_id"`
					}
				}
				require.NoError(t, json.Unmarshal(uploaded, &wire))
				require.Len(t, wire.Input, 2)
				require.Equal(t, "function_call_output", wire.Input[1].Type)
				require.Equal(t, "c", wire.Input[1].CallID)
				require.Equal(t, raw, wire.Input[1].Output)
			}
			assertNoCanonicalSpillFiles(t, dir)
			r, err := source.Open()
			if r != nil {
				_ = r.Close()
			}
			require.ErrorIs(t, err, aipapi.ErrContentBlobRead, "attempt must not acquire spill ownership")
		})
	}
}

func writeOpenResponsesSpillFixture(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	encoded, _ := json.Marshal(text)
	for _, event := range []struct{ name, data string }{
		{"response.created", `{"type":"response.created","sequence_number":0,"response":{"id":"resp_fixture","object":"response","status":"in_progress","model":"fixture","output":[]}}`},
		{"response.output_item.added", `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"msg_fixture","type":"message","status":"in_progress","role":"assistant","content":[]}}`},
		{"response.content_part.added", `{"type":"response.content_part.added","sequence_number":2,"item_id":"msg_fixture","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`},
		{"response.output_text.delta", `{"type":"response.output_text.delta","sequence_number":3,"item_id":"msg_fixture","output_index":0,"content_index":0,"delta":` + string(encoded) + `}`},
		{"response.output_text.done", `{"type":"response.output_text.done","sequence_number":4,"item_id":"msg_fixture","output_index":0,"content_index":0,"text":` + string(encoded) + `}`},
		{"response.content_part.done", `{"type":"response.content_part.done","sequence_number":5,"item_id":"msg_fixture","output_index":0,"content_index":0,"part":{"type":"output_text","text":` + string(encoded) + `}}`},
		{"response.output_item.done", `{"type":"response.output_item.done","sequence_number":6,"output_index":0,"item":{"id":"msg_fixture","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":` + string(encoded) + `}]}}`},
		{"response.completed", `{"type":"response.completed","sequence_number":7,"response":{"id":"resp_fixture","object":"response","status":"completed","model":"fixture","output":[],"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}}`},
	} {
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.name, event.data)
	}
}

func canonicalSpillTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"TMPDIR", "TEMP", "TMP"} {
		t.Setenv(name, dir)
	}
	return dir
}

func canonicalSpillTestHandler(t *testing.T, cfg string, observe func(context.Context, *aipapi.Call)) (http.Handler, *spill.Ledger) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "canonical-spill-host.yaml")
	require.NoError(t, os.WriteFile(path, []byte(cfg), 0o600))
	var ledger *spill.Ledger
	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath: path,
		Mandatory:  aipsdk.StandardDistributionRequirements(),
		LogWriter:  io.Discard,
		HandlerComposer: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
			ledger = in.Frontends.SpillLedger
			in.Frontends.Executor = canonicalSpillObserver{in.Frontends.Executor, observe}
			return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
		},
	})
	require.NoError(t, err)
	hostServeCleanup(t, host)
	return host.HTTPHandler(), ledger
}

// canonicalSpillResident reports 1 while any spill slab is resident in
// the ledger (the slab-pool successor of the retired aip_spill temp
// file), else 0. Upstream handlers sample it mid-request to pin that a
// spilled request holds its spill until the upstream exchange ends.
func canonicalSpillResident(ledger *spill.Ledger) int {
	if ledger != nil && ledger.UsedBytes() > 0 {
		return 1
	}
	return 0
}

func postCanonicalSpill(t *testing.T, handler http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func assertNoCanonicalSpillFiles(t *testing.T, dir string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "aip_spill_*.tmp"))
	require.NoError(t, err)
	require.Empty(t, paths, "spill must stay in the slab pool, never reach disk")
}
