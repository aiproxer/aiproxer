package gemini

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type spillExecutor struct{ call *aipapi.Call }

func (e *spillExecutor) Execute(_ context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	e.call = call
	return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventResponseFinished}}), nil
}

func (*spillExecutor) CancelALeg(context.Context, aipapi.ALegCancelRequest) error { return nil }
func (*spillExecutor) WallClock() func() time.Time                                { return nil }

func TestGeminiCreate_BelowSpillThresholdFitsIdleRetainedBudget(t *testing.T) {
	const head = `{"contents":[{"role":"user","parts":[{"text":"`
	const tail = `"}]}]}`
	text := strings.Repeat("q", (63<<10)-len(head)-len(tail))
	body := []byte(head + text + tail)
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	if _, err := zw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, coding := range []struct {
		name string
		wire []byte
	}{{"identity", body}, {"gzip", zipped.Bytes()}} {
		for _, unknown := range []bool{false, true} {
			for _, injected := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/unknown=%t/injected=%t", coding.name, unknown, injected), func(t *testing.T) {
					exec := &spillExecutor{}
					limiter := decodeqos.New(1, spill.Threshold)
					h := &Handler{Exec: exec, DefaultRouteSelector: "stub:default", DecodeAdmission: limiter}
					served := make(chan *aipapi.Call, 1)
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if injected {
							r = r.WithContext(frontendpipe.WithCanonicalSpillLedger(r.Context(), spill.NewLedger()))
						}
						w.Header().Set("X-Fixture-Length", fmt.Sprint(r.ContentLength))
						h.ServeHTTP(w, r)
						served <- exec.call
					}))
					defer srv.Close()
					req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1beta/models/m:generateContent", bytes.NewReader(coding.wire))
					if err != nil {
						t.Fatal(err)
					}
					if unknown {
						req.ContentLength = -1
					}
					req.Header.Set("Content-Type", "application/json")
					if coding.name == "gzip" {
						req.Header.Set("Content-Encoding", "gzip")
					}
					res, err := srv.Client().Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = res.Body.Close() }()
					response, err := io.ReadAll(res.Body)
					if err != nil {
						t.Fatal(err)
					}
					if got, want := res.Header.Get("X-Fixture-Length"), fmt.Sprint(req.ContentLength); got != want {
						t.Fatalf("server observed Content-Length=%q, want %q", got, want)
					}
					if res.StatusCode != http.StatusOK || res.Header.Get("Retry-After") != "" {
						t.Fatalf("status=%d Retry-After=%q response=%s", res.StatusCode, res.Header.Get("Retry-After"), response)
					}
					call := <-served
					if call == nil || len(call.Items) != 1 || len(call.Items[0].Content) != 1 {
						t.Fatal("executor did not receive the expected message and part")
					}
					p := call.Items[0].Content[0]
					if p.TextBlob != nil || p.Text != text {
						t.Fatal("executor did not receive exact inline text")
					}
					release, ok, err := limiter.TryRetain(t.Context(), spill.Threshold)
					if !ok || err != nil {
						t.Fatalf("retained bytes not released: ok=%v err=%v", ok, err)
					}
					release()
				})
			}
		}
	}
}

func TestGeminiCreate_SpillIndependentOfReadFraming(t *testing.T) {
	const head = `{"contents":[{"role":"user","parts":[{"text":"`
	const tail = `"}]}]}`
	for _, tc := range []struct {
		name          string
		size          int
		steps         []int
		chunked, gzip bool
	}{
		{name: "aligned", size: 72 << 10, steps: []int{4096}},
		{name: "unaligned", size: 72 << 10, steps: []int{3072}},
		{name: "bytewise", size: 72 << 10, steps: []int{1}},
		{name: "multiple blocks", size: 2*spill.Threshold + (37 << 10), steps: []int{3679, 511, 4096}},
		{name: "known near-full remainder", size: 2*spill.Threshold + (63 << 10), steps: []int{3072}},
		{name: "chunked near-full remainder", size: 2*spill.Threshold + (63 << 10), steps: []int{3072}, chunked: true},
		{name: "gzip near-full remainder", size: 2*spill.Threshold + (63 << 10), steps: []int{3072}, gzip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := strings.Repeat("q", tc.size-len(head)-len(tail))
			body := head + payload + tail
			if tc.gzip {
				var zipped bytes.Buffer
				zw := gzip.NewWriter(&zipped)
				if _, err := zw.Write([]byte(body)); err != nil {
					t.Fatal(err)
				}
				if err := zw.Close(); err != nil {
					t.Fatal(err)
				}
				body = zipped.String()
			}
			limiter := decodeqos.New(1, spill.Threshold)
			exec := &spillExecutor{}
			h := &Handler{Exec: exec, DefaultRouteSelector: "stub:default", DecodeAdmission: limiter}
			served := make(chan *aipapi.Call, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ctx := frontendpipe.WithCanonicalSpillLedger(r.Context(), spill.NewLedger())
				r.Body = &spillReadFrames{ReadCloser: r.Body, steps: tc.steps}
				h.ServeHTTP(w, r.WithContext(ctx))
				served <- exec.call
			}))
			defer srv.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/v1beta/models/m:generateContent", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			if tc.chunked {
				req.ContentLength = -1
			}
			if tc.gzip {
				req.Header.Set("Content-Encoding", "gzip")
			}
			req.Header.Set("Content-Type", "application/json")
			res, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			response, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err != nil || res.StatusCode != http.StatusOK || res.Header.Get("Retry-After") != "" {
				t.Fatalf("HTTP=%d retry=%q body=%s err=%v", res.StatusCode, res.Header.Get("Retry-After"), response, err)
			}
			call := <-served
			if call == nil || len(call.Items) != 1 || len(call.Items[0].Content) != 1 {
				t.Fatal("executor did not receive the expected message and part")
			}
			p := call.Items[0].Content[0]
			if p.Text != "" || p.TextBlob == nil || p.TextBlob.SHA256() != sha256.Sum256([]byte(payload)) {
				t.Fatal("executor did not receive the exact spill-backed text")
			}
			release, ok, err := limiter.TryRetain(t.Context(), spill.Threshold)
			if !ok || err != nil {
				t.Fatalf("retained bytes not released: ok=%v err=%v", ok, err)
			}
			release()
		})
	}
}

type spillReadFrames struct {
	io.ReadCloser
	steps []int
	next  int
}

func (r *spillReadFrames) Read(p []byte) (int, error) {
	step := r.steps[r.next]
	r.next = (r.next + 1) % len(r.steps)
	return r.ReadCloser.Read(p[:min(step, len(p))])
}

func TestGeminiFunctionResponseAliasesUseCompactDecode(t *testing.T) {
	for _, key := range []string{"functionResponse", "function_response"} {
		t.Run(key, func(t *testing.T) {
			exec := &spillExecutor{}
			h := &Handler{Exec: exec, DefaultRouteSelector: "stub:default"}
			spec := h.spec()
			decode := spec.Decode
			var largest int
			spec.Decode = func(d frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
				largest = max(largest, len(d.Body))
				return decode(d)
			}
			raw := `{"data": "` + strings.Repeat("q", 1<<20) + `"}`
			body := `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","args":{}}}]},{"role":"user","parts":[{"` + key + `":{"name":"read","response":` + raw + `}}]}]}`
			ctx := frontendpipe.WithCanonicalSpillLedger(t.Context(), spill.NewLedger())
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1beta/models/m:generateContent", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			out := httptest.NewRecorder()
			h.ServeHTTP(out, req)
			if out.Code != http.StatusOK || exec.call == nil {
				t.Fatalf("status=%d body=%s", out.Code, out.Body)
			}
			if len(exec.call.Items) != 2 || exec.call.Items[1].ToolResult == nil {
				t.Fatalf("expected a tool-call and tool-result item pair, got %+v", exec.call.Items)
			}
			p := exec.call.Items[1].ToolResult
			if p.Output != "" || p.OutputBlob == nil || p.OutputBlob.Len() != int64(len(raw)) || p.OutputBlob.SHA256() != sha256.Sum256([]byte(raw)) {
				t.Fatal("expected exact spill-backed tool result")
			}
			if largest > 512 {
				t.Fatalf("directly bindable tool result reached codec as a %d-byte body", largest)
			}
		})
	}
}
