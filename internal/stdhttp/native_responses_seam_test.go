package stdhttp

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/reqbody"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	httpauth "github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
)

// recordingSeam is a fake Enterprise Responses delegate that records every seam
// request and answers with a native 202 marker so the test can prove the
// delegate, not the synchronous pipeline, served the request. It also records
// the transport identity the owner passed through, so the test proves the seam
// sees the authenticated principal and tenant scope.
type recordingSeam struct {
	mu         sync.Mutex
	calls      []aipsdk.NativeResponsesSeamRequest
	principals []string
	tenants    []string
}

func (s *recordingSeam) ServeNativeResponses(ctx context.Context, w http.ResponseWriter, _ *http.Request, in aipsdk.NativeResponsesSeamRequest) bool {
	p, _ := httpauth.PrincipalFromContext(ctx)
	sc, _ := httpauth.ScopeFromContext(ctx)
	s.mu.Lock()
	s.calls = append(s.calls, in)
	s.principals = append(s.principals, p.ID)
	s.tenants = append(s.tenants, sc.TenantID.String())
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"delegate":true}`))
	return true
}

func (s *recordingSeam) snapshot() []aipsdk.NativeResponsesSeamRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]aipsdk.NativeResponsesSeamRequest(nil), s.calls...)
}

func (s *recordingSeam) identity() (principal, tenant string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.principals) == 0 {
		return "", ""
	}
	return s.principals[len(s.principals)-1], s.tenants[len(s.tenants)-1]
}

// seamMux mounts the bundled frontends with an optional Enterprise delegate and
// returns the mux plus the executor capture, so a test can prove zero upstream
// calls on the declined paths.
func seamMux(t *testing.T, plugins []config.PluginConfig, seam aipsdk.NativeResponsesSeamCarrier, options ...func(*HTTPFrontendInput)) (*http.ServeMux, *sync.Map) {
	t.Helper()
	reg := testRegistryWithStdBundle(t)
	var captured sync.Map
	ex := testkit.NewStubExecutor(t, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), "ok", &captured)
	mux := http.NewServeMux()
	input := HTTPFrontendInput{
		Executor:             ex,
		Registry:             reg,
		DefaultRouteSelector: "stub:gpt-4o",
		Plugins:              plugins,
		FrontendRouteClaims:  standardplugins.StandardFrontendRouteClaims(),
		NativeResponsesSeam:  seam,
	}
	for _, configure := range options {
		configure(&input)
	}
	if err := MountBundledFrontends(MountBundledFrontendsInput{Mux: mux, Frontends: input}); err != nil {
		t.Fatal(err)
	}
	return mux, &captured
}

// seamRequest sends one authenticated request with the isolation principal and
// tenant scope in the transport context and returns the recorded response.
func seamRequest(t *testing.T, mux *http.ServeMux, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return serveSeamRequest(mux, r)
}

func serveSeamRequest(mux *http.ServeMux, r *http.Request) *httptest.ResponseRecorder {
	r = r.WithContext(httpauth.WithScope(httpauth.WithPrincipal(r.Context(), execview.PrincipalView{ID: "seam-user"}),
		scope.PrincipalScopeView{TenantID: scope.Known("seam-tenant"), PrincipalID: scope.Known("seam-user")}))
	if r.Header.Get("Content-Type") == "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if r.Header.Get("X-AIP-Session-Id") == "" {
		r.Header.Set("X-AIP-Session-Id", "sess-seam")
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, r)
	return rec
}

func mustNoUpstream(t *testing.T, captured *sync.Map) {
	t.Helper()
	if _, ok := captured.Load("last"); ok {
		t.Fatal("a declined request reached the executor")
	}
}

// TestMountBundledFrontends_NativeSeamCarriedToBothOwners proves the carriage
// reaches both Responses owners and that a fake delegate intercepts a
// background create before decode on each of them.
func TestMountBundledFrontends_NativeSeamCarriedToBothOwners(t *testing.T) {
	t.Parallel()
	seam := &recordingSeam{}
	mux, captured := seamMux(t, []config.PluginConfig{
		{ID: "openai-responses", Enabled: true},
		{ID: "openresponses", Enabled: true},
	}, seam)

	for _, path := range []string{"/v1/responses", "/openresponses/v1/responses"} {
		t.Run(path, func(t *testing.T) {
			rec := seamRequest(t, mux, path, `{"model":"stub:gpt-4o","input":"hi","background":true}`, nil)
			if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"delegate":true`) {
				t.Fatalf("status=%d body=%s; want the delegate's native 202", rec.Code, rec.Body.String())
			}
			mustNoUpstream(t, captured)
			calls := seam.snapshot()
			last := calls[len(calls)-1]
			if last.Operation != aipsdk.NativeResponsesSeamOperationCreate || last.ResponseID != "" {
				t.Fatalf("seam request = %+v, want a create with no response id", last)
			}
			if last.DefaultRouteSelector != "stub:gpt-4o" || last.MaxBodyBytes <= 0 {
				t.Fatalf("seam request = %+v, want the owner's route and body bound", last)
			}
			principal, tenant := seam.identity()
			if principal != "seam-user" || tenant != "seam-tenant" {
				t.Fatalf("seam identity = (%q, %q), want the authenticated principal and tenant scope", principal, tenant)
			}
		})
	}
}

// TestMountBundledFrontends_NativeSeamCancelsBeforeALeg proves a cancel on the
// OpenAI-compatible owner reaches the delegate before the interactive A-leg
// cancel path, and that an ordinary create still runs the synchronous pipeline.
func TestMountBundledFrontends_NativeSeamCancelsBeforeALeg(t *testing.T) {
	t.Parallel()
	seam := &recordingSeam{}
	mux, captured := seamMux(t, []config.PluginConfig{{ID: "openai-responses", Enabled: true}}, seam)

	rec := seamRequest(t, mux, "/v1/responses/resp_native_1/cancel", `{}`, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("cancel status=%d body=%s; want the delegate's native 202", rec.Code, rec.Body.String())
	}
	calls := seam.snapshot()
	if len(calls) != 1 || calls[0].Operation != aipsdk.NativeResponsesSeamOperationCancel || calls[0].ResponseID != "resp_native_1" {
		t.Fatalf("seam calls = %+v, want one cancel of resp_native_1", calls)
	}

	ord := seamRequest(t, mux, "/v1/responses", `{"model":"stub:gpt-4o","input":"hi","stream":false}`, nil)
	if ord.Code != http.StatusOK {
		t.Fatalf("ordinary create status=%d body=%s", ord.Code, ord.Body.String())
	}
	if _, ok := captured.Load("last"); !ok {
		t.Fatal("ordinary create did not reach the synchronous executor")
	}
	if len(seam.snapshot()) != 1 {
		t.Fatalf("ordinary create reached the delegate: %+v", seam.snapshot())
	}
	var envelope map[string]any
	if err := json.Unmarshal(ord.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if _, ok := envelope["output"]; !ok {
		t.Fatalf("ordinary create is not the synchronous Responses object: %s", ord.Body.String())
	}
}

// gzipPayload encodes one JSON body as a gzip frame so the negative path proves
// the native refusal on compressed ingress too.
func gzipPayload(t *testing.T, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestMountBundledFrontends_NativeSeamNilLeavesBackgroundRefusal proves a create
// with `background=true` still answers the native 400 with zero upstream calls
// on the ordinary, gzip, and over-bound ingress paths when no delegate is
// installed.
func TestMountBundledFrontends_NativeSeamNilLeavesBackgroundRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		body    string
		headers map[string]string
	}{
		{name: "plain", body: `{"model":"stub:gpt-4o","input":"hi","background":true}`},
		{name: "gzip", body: `{"model":"stub:gpt-4o","input":"hi","background":true}`, headers: map[string]string{"Content-Encoding": "gzip"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mux, captured := seamMux(t, []config.PluginConfig{{ID: "openai-responses", Enabled: true}}, nil)
			body := []byte(tc.body)
			if tc.headers["Content-Encoding"] == "gzip" {
				body = gzipPayload(t, body)
			}
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body)))
			r = r.WithContext(httpauth.WithPrincipal(r.Context(), execview.PrincipalView{ID: "seam-user"}))
			r.Header.Set("Content-Type", "application/json")
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, r)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "background") {
				t.Fatalf("status=%d body=%s; want the native background refusal", rec.Code, rec.Body.String())
			}
			mustNoUpstream(t, captured)
		})
	}
}

type seamFunc func(context.Context, http.ResponseWriter, *http.Request, aipsdk.NativeResponsesSeamRequest) bool

func (f seamFunc) ServeNativeResponses(ctx context.Context, w http.ResponseWriter, r *http.Request, in aipsdk.NativeResponsesSeamRequest) bool {
	return f(ctx, w, r, in)
}

func TestMountBundledFrontends_NativeSeamBodyLimit(t *testing.T) {
	t.Parallel()
	const limit = 16 << 10
	for _, path := range []string{"/v1/responses", "/openresponses/v1/responses"} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct {
				name       string
				size       int
				chunked    bool
				wantCalls  int
				wantStatus int
			}{
				{"known oversize", limit + 1, false, 0, http.StatusRequestEntityTooLarge},
				{"chunked oversize", limit + 1, true, 1, http.StatusRequestEntityTooLarge},
				{"chunked exact", limit, true, 1, http.StatusAccepted},
			} {
				t.Run(tc.name, func(t *testing.T) {
					const prefix = `{"background":true,"input":"`
					const suffix = `"}`
					body := prefix + strings.Repeat("x", tc.size-len(prefix)-len(suffix)) + suffix
					calls := 0
					seam := seamFunc(func(_ context.Context, w http.ResponseWriter, r *http.Request, _ aipsdk.NativeResponsesSeamRequest) bool {
						calls++
						raw, err := io.ReadAll(r.Body)
						if !bytes.Equal(raw, []byte(body[:min(tc.size, limit)])) {
							t.Errorf("delegate received %d bytes, want %d", len(raw), min(tc.size, limit))
						}
						switch {
						case reqbody.TooLarge(err):
							w.WriteHeader(http.StatusRequestEntityTooLarge)
						case err != nil:
							t.Errorf("read delegate body: %v", err)
						default:
							w.WriteHeader(http.StatusAccepted)
						}
						return true
					})
					mux, captured := seamMux(t, []config.PluginConfig{
						{ID: "openai-responses", Enabled: true}, {ID: "openresponses", Enabled: true},
					}, seam, func(in *HTTPFrontendInput) { in.MaxRequestBodyBytes = limit })
					req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
					if tc.chunked {
						req.ContentLength = -1
					}
					rec := serveSeamRequest(mux, req)
					if calls != tc.wantCalls || rec.Code != tc.wantStatus {
						t.Fatalf("delegate calls %d, status %d, want %d and %d (%s)", calls, rec.Code, tc.wantCalls, tc.wantStatus, rec.Body.String())
					}
					mustNoUpstream(t, captured)
				})
			}
		})
	}
}

type countedRequestBody struct {
	io.ReadCloser
	read int
}

func (b *countedRequestBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read += n
	return n, err
}

func TestMountBundledFrontends_NativeSeamUsesSharedMemoryBudget(t *testing.T) {
	plugins := []config.PluginConfig{{ID: "openai-responses", Enabled: true}}
	body := `{"model":"stub:gpt-4o","input":"` + strings.Repeat("x", 64<<10) + `"}`
	limiter := decodeqos.New(1, int64(len(body)))
	seam := seamFunc(func(context.Context, http.ResponseWriter, *http.Request, aipsdk.NativeResponsesSeamRequest) bool {
		t.Error("ordinary request reached delegate")
		return false
	})
	run := func(seam aipsdk.NativeResponsesSeamCarrier) (int, int) {
		mux, _ := seamMux(t, plugins, seam, func(in *HTTPFrontendInput) {
			in.DecodeAdmission = limiter
		})
		r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		counted := &countedRequestBody{ReadCloser: r.Body}
		r.Body = counted
		return serveSeamRequest(mux, r).Code, counted.read
	}

	release, ok, err := limiter.TryRetain(t.Context(), int64(len(body)))
	if err != nil || !ok {
		t.Fatalf("reserve body budget: ok=%v err=%v", ok, err)
	}
	baseStatus, baseRead := run(nil)
	status, read := run(seam)
	release()
	if baseStatus != http.StatusTooManyRequests || status != baseStatus || read > baseRead {
		t.Errorf("saturated budget: without delegate %d after %d bytes; with delegate %d after %d bytes", baseStatus, baseRead, status, read)
	}
	if status, _ := run(seam); status != http.StatusOK {
		t.Errorf("request fitting the entire available budget returned %d, want 200", status)
	}
	if release, ok, err := limiter.TryRetain(t.Context(), int64(len(body))); err != nil || !ok {
		t.Fatalf("body budget not returned: ok=%v err=%v", ok, err)
	} else {
		release()
	}
}

func TestMountBundledFrontends_NativeSeamReplaysGzipBeyondProbeCap(t *testing.T) {
	const limit = 64
	body := `{"model":"stub:gpt-4o","input":"hello","background":false}`
	var compressed bytes.Buffer
	zw, err := gzip.NewWriterLevel(&compressed, gzip.NoCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if len(body) > limit || compressed.Len() <= limit {
		t.Fatal("fixture must fit the decoded limit but exceed it on the wire")
	}
	plugins := []config.PluginConfig{{ID: "openai-responses", Enabled: true}}
	mux, captured := seamMux(t, plugins, seamFunc(func(context.Context, http.ResponseWriter, *http.Request, aipsdk.NativeResponsesSeamRequest) bool {
		t.Error("ordinary gzip request reached delegate")
		return false
	}), func(in *HTTPFrontendInput) {
		in.MaxRequestBodyBytes = limit
		in.DecodeAdmission = decodeqos.New(1, limit)
		in.LargePayload.NativeGzipReplayLedger = newProbeSpoolLedger(t)
	})
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", &compressed)
	r.ContentLength = -1
	r.Header.Set("Content-Encoding", "gzip")
	if rec := serveSeamRequest(mux, r); rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s, want 200 for body within decoded cap", rec.Code, rec.Body.String())
	}
	if _, ok := captured.Load("last"); !ok {
		t.Fatal("ordinary gzip request did not reach the executor")
	}
}

func newProbeSpoolLedger(t *testing.T) *largebody.SpoolLedger {
	t.Helper()
	ledger, err := largebody.NewSpoolLedger(largebody.SpoolBudgetConfig{MaxInflightSpoolBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return ledger
}

func TestMountBundledFrontends_NativeSeamGzipKeepsDecodedBudget(t *testing.T) {
	random := rand.New(rand.NewPCG(1234, 5678))
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890"
	input := make([]byte, 64<<10)
	for i := range input {
		input[i] = alphabet[random.IntN(len(alphabet))]
	}
	body := `{"model":"stub:gpt-4o","input":"` + string(input) + `"}`
	wire := gzipPayload(t, []byte(body))
	plugins := []config.PluginConfig{{ID: "openai-responses", Enabled: true}}
	for _, tc := range []struct {
		name   string
		budget int64
	}{
		{name: "fits exactly", budget: int64(len(wire))},
		{name: "exhausted mid-probe", budget: 8 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger, err := largebody.NewSpoolLedger(largebody.SpoolBudgetConfig{MaxInflightSpoolBytes: tc.budget})
			if err != nil {
				t.Fatal(err)
			}
			mux, captured := seamMux(t, plugins, seamFunc(func(context.Context, http.ResponseWriter, *http.Request, aipsdk.NativeResponsesSeamRequest) bool {
				t.Error("ordinary gzip request reached delegate")
				return false
			}), func(in *HTTPFrontendInput) {
				in.MaxRequestBodyBytes = int64(len(body))
				in.DecodeAdmission = decodeqos.New(1, int64(len(body)))
				in.LargePayload.NativeGzipReplayLedger = ledger
			})
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(wire))
			r.Header.Set("Content-Encoding", "gzip")
			if rec := serveSeamRequest(mux, r); rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s, want 200 with a budget that fits exactly the decoded body", rec.Code, rec.Body.String())
			}
			if _, ok := captured.Load("last"); !ok || ledger.ActiveReservations() != 0 {
				t.Fatalf("executor reached=%v, replay reservations=%d; want true and no remaining reservation", ok, ledger.ActiveReservations())
			}
		})
	}
}

func TestMountBundledFrontends_NativeSeamGzipOwnsSeparateReplayBudget(t *testing.T) {
	body := []byte(`{"model":"stub:gpt-4o","input":"hello","background":true}`)
	wire := gzipPayload(t, body)
	ledger, err := largebody.NewSpoolLedger(largebody.SpoolBudgetConfig{MaxInflightSpoolBytes: int64(len(wire))})
	if err != nil {
		t.Fatal(err)
	}
	legacyLedger, err := largebody.NewSpoolLedger(largebody.SpoolBudgetConfig{MaxInflightSpoolBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	limiter := decodeqos.New(1, 128<<10)
	release, ok, err := limiter.TryRetain(t.Context(), limiter.ByteLimit())
	if err != nil || !ok {
		t.Fatalf("reserve decode budget: ok=%v err=%v", ok, err)
	}
	defer release()
	seam := seamFunc(func(_ context.Context, w http.ResponseWriter, r *http.Request, _ aipsdk.NativeResponsesSeamRequest) bool {
		if got := ledger.InflightBytes(); got != int64(len(wire)) {
			t.Errorf("delegate replay holds %d bytes, want %d", got, len(wire))
		}
		got, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(got, wire) {
			t.Errorf("delegate received %d bytes, err=%v, want the original %d gzip bytes", len(got), err, len(wire))
		}
		w.WriteHeader(http.StatusAccepted)
		return true
	})
	plugins := []config.PluginConfig{{ID: "openai-responses", Enabled: true}}
	mux, captured := seamMux(t, plugins, seam, func(in *HTTPFrontendInput) {
		in.DecodeAdmission = limiter
		in.LargePayload.SpoolLedger = legacyLedger
		in.LargePayload.NativeGzipReplayLedger = ledger
	})
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(wire))
	r.Header.Set("Content-Encoding", "gzip")
	if rec := serveSeamRequest(mux, r); rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s, want native 202", rec.Code, rec.Body.String())
	}
	if ledger.ActiveReservations() != 0 || legacyLedger.ActiveReservations() != 0 {
		t.Fatal("gzip replay or optional spool reservation remained after the request")
	}
	mustNoUpstream(t, captured)
}

func TestMountBundledFrontends_NativeSeamIsolatesRoutePrefixes(t *testing.T) {
	t.Parallel()
	prefixes := []string{"stub"}
	seam := seamFunc(func(_ context.Context, w http.ResponseWriter, _ *http.Request, in aipsdk.NativeResponsesSeamRequest) bool {
		if len(in.RoutePrefixes) != 1 || in.RoutePrefixes[0] != "stub" {
			t.Errorf("route prefixes = %v, want [stub]", in.RoutePrefixes)
			return false
		}
		in.RoutePrefixes[0] = "changed"
		w.WriteHeader(http.StatusAccepted)
		return true
	})
	mux, _ := seamMux(t, []config.PluginConfig{{ID: "openresponses", Enabled: true}}, seam,
		func(in *HTTPFrontendInput) { in.RoutePrefixes = prefixes })
	for range 2 {
		rec := seamRequest(t, mux, "/openresponses/v1/responses", `{"model":"stub:gpt-4o","input":"hi","background":true}`, nil)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status %d, want 202 (%s)", rec.Code, rec.Body.String())
		}
	}
	if prefixes[0] != "stub" {
		t.Fatalf("configured route prefixes changed to %v", prefixes)
	}
}
