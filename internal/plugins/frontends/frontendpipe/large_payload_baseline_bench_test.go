package frontendpipe_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	coreruntime "github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/b2bualineage"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	backend "github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const unifiedDelta = `event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_bench","output_index":0,"content_index":0,"delta":"bench-ok"}

`

const unifiedOutput = `{"id":"resp_bench","object":"response","created_at":1715620000,"status":"completed","model":"bench","output":[{"type":"message","id":"msg_bench","role":"assistant","status":"completed","content":[{"type":"output_text","text":"bench-ok"}]}]}`

const unifiedDone = "event: response.completed\n" +
	`data: {"type":"response.completed","response":` + unifiedOutput + "}\n\ndata: [DONE]\n\n"

// BenchmarkUnifiedCanonical measures a Responses create through the canonical
// frontend, runtime, and Responses backend, including a loopback provider send.
// Request shapes match the archived wire end-to-end suite; its executor and
// upstream drain are stubs, so its latency is not a like-for-like comparison.
func BenchmarkUnifiedCanonical(b *testing.B) {
	for _, kib := range []int{32, 1024, 5120, 20480} {
		name := strconv.Itoa(kib/1024) + "MiB"
		if kib < 1024 {
			name = strconv.Itoa(kib) + "KiB"
		}
		b.Run(name, func(b *testing.B) {
			size := kib << 10
			path := unifiedFixture(b, size, false)
			h := unifiedHandler(b, size >= spill.Threshold, nil)
			ledger := spill.NewLedger()
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				rec := httptest.NewRecorder()
				req, closeRequest := unifiedRequest(b, ledger, path, size)
				h.ServeHTTP(rec, req)
				closeRequest()
				checkUnifiedResponse(b, rec)
			}
		})
	}
}

// BenchmarkUnifiedCanonicalHeldStream samples post-GC live heap after the
// first visible downstream text, before provider completion. Fixture bytes
// live on disk; forced collections and stream holding are outside latency runs.
func BenchmarkUnifiedCanonicalHeldStream(b *testing.B) {
	for _, mib := range []int{1, 5, 20} {
		b.Run(strconv.Itoa(mib)+"MiB", func(b *testing.B) {
			size := mib << 20
			path := unifiedFixture(b, size, true)
			release := make(chan struct{}, 1)
			h := unifiedHandler(b, true, release)
			ledger := spill.NewLedger()
			var total int64
			for b.Loop() {
				req, closeRequest := unifiedRequest(b, ledger, path, size)
				w := &heldUnifiedResponse{ResponseRecorder: httptest.NewRecorder(), visible: make(chan struct{})}
				base := unifiedLiveHeap()
				done := make(chan struct{})
				go func() {
					defer close(done)
					h.ServeHTTP(w, req)
				}()
				select {
				case <-w.visible:
					total += unifiedLiveHeap() - base
				case <-done:
					closeRequest()
					b.Fatalf("stream ended before visible text: status %d", w.Code)
				case <-req.Context().Done():
					<-done
					closeRequest()
					b.Fatal("timed out waiting for visible stream text")
				}
				release <- struct{}{}
				<-done
				closeRequest()
				checkUnifiedResponse(b, w.ResponseRecorder)
			}
			b.ReportMetric(float64(total)/float64(b.N), "held-live-B")
		})
	}
}

func unifiedLiveHeap() int64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

type heldUnifiedResponse struct {
	*httptest.ResponseRecorder
	visible chan struct{}
	sent    bool
}

func (w *heldUnifiedResponse) Flush() {
	w.ResponseRecorder.Flush()
	if !w.sent && bytes.Contains(w.Body.Bytes(), []byte("bench-ok")) {
		w.sent = true
		close(w.visible)
	}
}

func unifiedFixture(b *testing.B, size int, stream bool) string {
	b.Helper()
	if size == 20<<20 && testing.Short() {
		b.Skip("20 MiB fixture requires test-only raised request body limit")
	}
	path := filepath.Join(b.TempDir(), "request.json")
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			b.Error(err)
		}
	}()
	prefix, suffix := `{"model":"stub:bench","input":`, `}`
	if stream {
		prefix = `{"model":"stub:bench","stream":true,"input":`
	}
	parts, open, closePart := 1, `"`, `"`
	if size == 20<<20 {
		parts, open, closePart = 4, `{"role":"user","content":"`, `"}`
		prefix += `[`
		suffix = `]}`
	}
	pad := size - len(prefix) - len(suffix) - parts*(len(open)+len(closePart)) - (parts - 1)
	write := func(s string) {
		if _, err := f.WriteString(s); err != nil {
			b.Fatal(err)
		}
	}
	write(prefix)
	buf := bytes.Repeat([]byte("a"), 32<<10)
	for i := range parts {
		if i > 0 {
			write(",")
		}
		write(open)
		n := pad / parts
		if i == 0 {
			n += pad % parts
		}
		for n > 0 {
			chunk := min(n, len(buf))
			if _, err := f.Write(buf[:chunk]); err != nil {
				b.Fatal(err)
			}
			n -= chunk
		}
		write(closePart)
	}
	write(suffix)
	return path
}

func unifiedHandler(b *testing.B, wantSpill bool, hold <-chan struct{}) http.Handler {
	b.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil || n == 0 || r.ContentLength != n || r.URL.Path != "/v1/responses" {
			http.Error(w, "invalid loopback send", http.StatusBadRequest)
			return
		}
		if hold == nil {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, unifiedOutput)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, unifiedDelta)
		flusher, ok := w.(http.Flusher)
		if !ok {
			b.Error("loopback writer does not support flushing")
			return
		}
		flusher.Flush()
		select {
		case <-hold:
			_, _ = io.WriteString(w, unifiedDone)
		case <-r.Context().Done():
		}
	}))
	b.Cleanup(srv.Close)
	be := backend.New(backend.Config{BaseURL: srv.URL + "/v1", APIKey: "fixture", HTTPClient: srv.Client(), SDKMaxRetries: new(int)})
	open := be.Open
	be.Open = func(ctx context.Context, call aipapi.Call, c routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		if unifiedHasTextBlob(call) != wantSpill {
			return nil, fmt.Errorf("loopback call representation: want blobs=%v", wantSpill)
		}
		return open(ctx, call, c)
	}
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		b.Fatal(err)
	}
	key := bytes.Repeat([]byte{1}, 32)
	manager, err := app.NewManager(memory.New(memory.Options{SimulateDurable: true}), app.NewRandGenerator(key), b2bualineage.New(store), app.ManagerConfig{FingerprintKey: key, StoreDurable: true})
	if err != nil {
		b.Fatal(err)
	}
	return &openairesponses.Handler{
		Exec: coreruntime.NewExecutor(coreruntime.ExecutorConfig{
			Core:      coreruntime.CoreRuntime{Store: store, Backends: map[string]execbackend.Backend{"stub": be}},
			Routing:   coreruntime.RoutingRuntime{DefaultBackend: "stub", MaxAttempts: 1},
			Extension: coreruntime.ExtensionRuntime{Bus: hooks.New(hooks.Config{})},
			Security:  coreruntime.SecurityRuntime{SecureSession: manager, SyntheticLocalPrincipal: true},
		}),
		RoutePrefixes:        routeselect.NewPrefixSet([]string{"stub"}),
		DefaultRouteSelector: "stub:bench",
		MaxRequestBodyBytes:  32 << 20,
	}
}

func unifiedHasTextBlob(call aipapi.Call) bool {
	for _, m := range call.Messages {
		for _, p := range m.Parts {
			if p.TextBlob != nil {
				return true
			}
		}
	}
	for _, item := range call.Items {
		for _, p := range item.Content {
			if p.TextBlob != nil {
				return true
			}
		}
	}
	return false
}

func unifiedRequest(b *testing.B, ledger *spill.Ledger, path string, size int) (*http.Request, func()) {
	b.Helper()
	f, err := os.Open(path)
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(b.Context(), 15*time.Second)
	r := httptest.NewRequestWithContext(frontendpipe.WithCanonicalSpillLedger(ctx, ledger), http.MethodPost, "/v1/responses", f)
	r.Header.Set("Content-Type", "application/json")
	r.ContentLength = int64(size)
	return r, func() {
		cancel()
		_ = f.Close()
	}
}

func checkUnifiedResponse(b *testing.B, rec *httptest.ResponseRecorder) {
	b.Helper()
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("bench-ok")) {
		b.Fatalf("canonical end-to-end status %d: %s", rec.Code, rec.Body.String())
	}
}
