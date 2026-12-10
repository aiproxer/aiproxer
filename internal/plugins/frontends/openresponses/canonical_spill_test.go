package openresponses_test

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/continuation"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openresponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func TestCreateFileDataSpill(t *testing.T) {
	for _, coding := range []string{"identity", "gzip"} {
		t.Run(coding, func(t *testing.T) {
			exec := &orderingOpenResponsesExec{}
			h := openResponsesAuthedHandler(exec, nil)
			payload := strings.Repeat("YQ==", 16<<10)
			wire := `{"model":"gpt-4o","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"` + payload + `","file_url":"https://example.test/a"}]}]}`
			var body bytes.Buffer
			if coding == "gzip" {
				z := gzip.NewWriter(&body)
				if _, err := z.Write([]byte(wire)); err != nil {
					t.Fatal(err)
				}
				if err := z.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				body.WriteString(wire)
			}
			req := httptest.NewRequestWithContext(frontendpipe.WithCanonicalSpillLedger(t.Context(), spill.NewLedger()), http.MethodPost, "/openresponses/v1/responses", &body)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Content-Encoding", coding)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if exec.lastCall == nil {
				t.Fatalf("executor not reached: %d %s", rec.Code, rec.Body)
			}
			p := exec.lastCall.Items[0].Content[0]
			if p.Kind != aipapi.ContentPartFileRef || p.FileRef != "https://example.test/a" || p.FileDataBlob == nil || p.FileData != "" {
				t.Fatalf("file_data not spilled independently of file reference: kind=%s ref=%q inline=%d", p.Kind, p.FileRef, len(p.FileData))
			}
			if p.FileDataBlob.Len() != int64(len(payload)) || p.FileDataBlob.SHA256() != sha256.Sum256([]byte(payload)) {
				t.Fatal("file data changed representation instead of preserving encoded bytes")
			}
		})
	}
}

func TestCreateSpillPreservesStoredContinuation(t *testing.T) {
	largeFirst := strings.Repeat("αx", spill.Threshold/3+1)
	largeNext := strings.Repeat("next", spill.Threshold/4)
	for _, tc := range []struct {
		name, first, next       string
		injectFirst, injectNext bool
	}{
		{"ordinary", largeFirst, largeNext, false, false},
		{"stored input", largeFirst, "follow-up", true, true},
		{"new parent input", "first", largeNext, false, true},
		{"both inputs", largeFirst, largeNext, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := continuation.NewMemoryStore()
			exec := &scriptedContinuationExecutor{stream: func() aipapi.EventStream { return &responseStream{} }}
			h := openresponses.NewHandler(openresponses.HandlerConfig{AllowUnauthenticated: true, Authorizer: continuationAuth{}, Executor: exec, ContinuationStore: store})
			ledger := spill.NewLedger()
			done := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Test-Spill") == "yes" {
					r = r.WithContext(frontendpipe.WithCanonicalSpillLedger(r.Context(), ledger))
				}
				h.ServeHTTP(w, r)
				done <- struct{}{}
			}))
			defer server.Close()
			post := func(body string, inject bool) string {
				t.Helper()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/openresponses/v1/responses", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				if inject {
					req.Header.Set("X-Test-Spill", "yes")
				}
				res, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = res.Body.Close() }()
				var resource struct {
					ID    string          `json:"id"`
					Error json.RawMessage `json:"error"`
				}
				if err := json.NewDecoder(res.Body).Decode(&resource); err != nil {
					t.Fatal(err)
				}
				if res.StatusCode != http.StatusOK || resource.ID == "" {
					t.Fatalf("HTTP=%d id=%q error=%s", res.StatusCode, resource.ID, resource.Error)
				}
				<-done
				return resource.ID
			}
			assertRecord := func(id, want string) {
				t.Helper()
				record, err := store.Get(t.Context(), aipcont.Scope{TenantID: "tenant-1", PrincipalID: "principal-1"}, aipcont.ResponseID(id))
				if err != nil {
					t.Fatal(err)
				}
				if len(record.InputItems) != 1 || !exactInlineText(record.InputItems[0], want) {
					t.Fatalf("stored %d input items, want one with exact inline text", len(record.InputItems))
				}
			}
			id := post(fmt.Sprintf(`{"model":"gpt-4o","input":%q,"store":true}`, tc.first), tc.injectFirst)
			wantFirstBlob := tc.injectFirst && len(tc.first) >= spill.Threshold
			if got := exec.calls[0].Items[0].Content[0].TextBlob != nil; got != wantFirstBlob {
				t.Fatalf("first executor call has blob=%t, want %t", got, wantFirstBlob)
			}
			assertRecord(id, tc.first)
			next := post(fmt.Sprintf(`{"previous_response_id":%q,"input":%q,"store":true}`, id, tc.next), tc.injectNext)
			items := exec.calls[1].Items
			if len(items) != 3 || !exactInlineText(items[0], tc.first) || !exactInlineText(items[1], "answer") || !exactInlineText(items[2], tc.next) {
				t.Fatalf("executor received %d items, want exact first input, prior output, and new input in order", len(items))
			}
			assertRecord(next, tc.next)
		})
	}
}

func exactInlineText(item aipapi.Item, text string) bool {
	return len(item.Content) == 1 && item.Content[0].Text == text && item.Content[0].TextBlob == nil
}

func TestWebSocketCreateSpillsLargeInput(t *testing.T) {
	const size = 5 << 20
	payload := strings.Repeat("x", size)
	exec := &wsTurnExecutor{streams: []aipapi.EventStream{successStream("ok")}}
	ledger := spill.NewLedger()
	runner := openresponses.NewSessionRunner(openresponses.SessionRunnerConfig{
		Executor:         exec,
		ResponseIDSource: deterministicResponseMetadata{id: "resp_ws_spill", now: time.Unix(1_700_008_000, 0)},
		ResponseClock:    deterministicResponseMetadata{id: "resp_ws_spill", now: time.Unix(1_700_008_000, 0)},
	})
	handler := openresponses.NewWebSocketHandler(openresponses.WebSocketHandlerConfig{
		AllowUnauthenticated: true,
		Config:               wsTestConfig(nil),
		Runner:               runner,
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(frontendpipe.WithCanonicalSpillLedger(r.Context(), ledger)))
	}))
	defer srv.Close()

	conn := wsDial(t, srv, nil)
	defer func() { _ = conn.Close() }()
	wsText(t, conn, fmt.Sprintf(`{"type":"response.create","model":"gpt-4o","input":%q}`, payload))
	wsReadUntilTerminal(t, conn, 5*time.Second)

	call := exec.callAt(0)
	if call == nil {
		t.Fatal("executor did not receive the WebSocket create")
	}
	if len(call.Items) != 1 || len(call.Items[0].Content) != 1 {
		t.Fatalf("canonical items=%d", len(call.Items))
	}
	part := call.Items[0].Content[0]
	if part.Text != "" || part.TextBlob == nil {
		t.Fatalf("large WebSocket input stayed inline: text=%d blob=%v", len(part.Text), part.TextBlob)
	}
	if part.TextBlob.Len() != size {
		t.Fatalf("spilled length=%d, want %d", part.TextBlob.Len(), size)
	}
	if part.TextBlob.SHA256() != sha256.Sum256([]byte(payload)) {
		t.Fatal("spilled input changed content")
	}
}

func TestInjectedSpillStartsAfterOpenResponsesAuth(t *testing.T) {
	exec := &orderingOpenResponsesExec{}
	h := openresponses.NewHandler(openresponses.HandlerConfig{Executor: exec, Authorizer: &mockAuthorizer{authenticated: false}})
	ctx := frontendpipe.WithCanonicalSpillLedger(t.Context(), spill.NewLedger())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/openresponses/v1/responses", nil)
	req.Header.Set("Content-Type", "application/json")
	body := &countingReadCloser{reader: strings.NewReader(strings.Repeat("q", 1<<20))}
	req.Body = body
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || body.reads != 0 || exec.calls != 0 {
		t.Fatalf("HTTP=%d reads=%d executor calls=%d", rec.Code, body.reads, exec.calls)
	}
}

func TestCreateSpillLateFileKindAndReferenceLimit(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		name := "late kind"
		if oversized {
			name = "oversized reference"
		}
		t.Run(name, func(t *testing.T) {
			exec := &orderingOpenResponsesExec{}
			h := openResponsesAuthedHandler(exec, nil)
			ref := "https://example.test/a"
			if oversized {
				ref = strings.Repeat("q", aipapi.MaxRefStringBytes+1)
			}
			wire := `{"model":"gpt-4o","input":[{"type":"message","role":"user","content":[{"text":"` + strings.Repeat("a", 1<<20) + `","file_data":"YQ==","file_url":"` + ref + `","type":"input_file"}]}]}`
			spec := h.Spec()
			decode := spec.Decode
			if !oversized {
				spec.Decode = func(ctx frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
					if len(ctx.Body) > 1024 {
						t.Fatalf("late discriminator caused a full decode (%d bytes)", len(ctx.Body))
					}
					return decode(ctx)
				}
			}
			ctx := frontendpipe.WithCanonicalSpillLedger(t.Context(), spill.NewLedger())
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/openresponses/v1/responses", strings.NewReader(wire))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if oversized {
				if rec.Code != http.StatusBadRequest || exec.calls != 0 {
					t.Fatalf("oversized reference reached executor: HTTP=%d calls=%d", rec.Code, exec.calls)
				}
				return
			}
			if exec.lastCall == nil {
				t.Fatalf("executor not reached: %d %s", rec.Code, rec.Body)
			}
			p := exec.lastCall.Items[0].Content[0]
			if p.FileRef != ref || p.FileData != "YQ==" || p.FileDataBlob != nil || p.Text != "" || p.TextBlob != nil {
				t.Fatal("wrong spill eligibility for late file discriminator")
			}
		})
	}
}
