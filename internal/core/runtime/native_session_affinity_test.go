package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
	"github.com/aiproxer/aiproxer/internal/core/affinity/memorystore"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	sessiondiag "github.com/aiproxer/aiproxer/internal/core/securesession/adapters/diag"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"gopkg.in/yaml.v3"
)

const nativeStickyRoute = "{session_sticky}[weight=1]a:m^[weight=1]b:m"

type nativeAffinityStore struct {
	*memorystore.Store
	lookups []affinity.Key
}

func (s *nativeAffinityStore) Get(ctx context.Context, key affinity.Key) (affinity.Binding, bool, error) {
	s.lookups = append(s.lookups, key)
	return s.Store.Get(ctx, key)
}

type nativeAffinityFixture struct {
	executor *runtime.Executor
	affinity *nativeAffinityStore
	sessions *memory.Store
	backend  string
	cacheKey string
}

func newNativeAffinityFixture(t *testing.T) *nativeAffinityFixture {
	t.Helper()
	f := &nativeAffinityFixture{
		affinity: &nativeAffinityStore{Store: memorystore.New()},
		sessions: memory.New(memory.Options{SimulateDurable: true}),
	}
	recorder, err := app.NewRecorder(f.sessions)
	if err != nil {
		t.Fatal(err)
	}
	backends := make(map[string]execbackend.Backend)
	for _, backend := range []string{"a", "b"} {
		backends[backend] = execbackend.Backend{
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(ctx context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				_, raw := affinity.TakeNativeHint(ctx)
				if raw.Valid() || call.Session.ClientSessionID != "" {
					return nil, errors.New("native affinity hint crossed the backend boundary")
				}
				f.backend, f.cacheKey = backend, call.PromptCacheKey
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventTextDelta, Delta: backend},
					{Kind: aipapi.EventResponseFinished, FinishReason: "stop"},
				}), nil
			},
		}
	}
	f.executor = testkit.NewStubExecutorWithSecureSession(t, testkit.SecureSessionStubExecutorOptions{
		SecureStore: f.sessions, SecureSessionRecorder: recorder, SecureSessionRecordingMandatory: true,
		Rand: &sequenceRng{vals: []int{1, 0}}, Backends: backends,
	}, aipapi.NewBackendCaps(aipapi.CapabilityStreaming), nil)
	f.executor.AffinityStore = f.affinity
	f.executor.NativeHintKey = affinity.NewNativeHintKey()
	return f
}

func nativeAffinityScope(tenant, issuer, principal string) scope.PrincipalScopeView {
	return scope.PrincipalScopeView{
		Origin: scope.OriginClient, TenantID: scope.Known(tenant), PrincipalID: scope.Known(principal),
		AuthMethod: scope.Known("api_key"), SafeClaims: map[string]string{"issuer": issuer},
	}
}

func (f *nativeAffinityFixture) mounted(t *testing.T, mount func(*http.ServeMux, aipsdk.FrontendMountOptions) error, enabled bool) *http.ServeMux {
	t.Helper()
	config := "native_session_hints: " + strconv.FormatBool(enabled)
	var plugin yaml.Node
	if err := yaml.Unmarshal([]byte(config), &plugin); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := mount(mux, aipsdk.FrontendMountOptions{Exec: f.executor, DefaultRoute: nativeStickyRoute, PluginCfg: plugin}); err != nil {
		t.Fatal(err)
	}
	return mux
}

func serveNativeAffinity(t *testing.T, mux http.Handler, auth scope.PrincipalScopeView, path, body, codexSession string, resume http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if codexSession != "" {
		req.Header.Set("session_id", codexSession)
	}
	if resume != nil {
		req.Header.Set(sessionwire.HeaderAuthoritativeSessionID, resume.Get(sessionwire.HeaderAuthoritativeSessionID))
		req.Header.Set(sessionwire.HeaderResumeToken, resume.Get(sessionwire.HeaderResumeToken))
	}
	result := httptest.NewRecorder()
	mux.ServeHTTP(result, req.WithContext(scope.WithScope(t.Context(), auth)))
	return result
}

func TestMountedNativeSessionAffinityKeepsFreshSessionsDistinct(t *testing.T) {
	const opaqueHint = "client-cache-hint"
	cases := []struct {
		name, path, body, codexSession, expectedCacheKey string
		mount                                            func(*http.ServeMux, aipsdk.FrontendMountOptions) error
	}{
		{"responses", "/v1/responses", `{"model":"m","input":"hello","prompt_cache_key":"client-cache-hint"}`, "unused-header-hint", opaqueHint, openairesponses.Mount},
		{"codex", "/v1/responses", `{"model":"m","input":"hello"}`, opaqueHint, "", openairesponses.Mount},
		{"chat", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hello"}],"prompt_cache_key":"client-cache-hint"}`, "", opaqueHint, openailegacy.Mount},
		{"claude", "/v1/messages", `{"model":"m","max_tokens":80,"messages":[{"role":"user","content":"hello"}],"metadata":{"user_id":"user_device_account_account_session_1bacd9f8-a5ab-4e80-8a57-c5e403175996"}}`, "", "", anthropic.Mount},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeAffinityFixture(t)
			mux := f.mounted(t, tc.mount, true)
			auth := nativeAffinityScope("tenant-a", "issuer-a", "owner")
			var firstID, firstGroup string
			for turn := range 2 {
				body := tc.body
				if tc.name == "claude" && turn == 1 {
					body = strings.Replace(body,
						`user_device_account_account_session_1bacd9f8-a5ab-4e80-8a57-c5e403175996`,
						`{\"device_id\":\"different-device\",\"account_uuid\":\"different-account\",\"session_id\":\"1bacd9f8-a5ab-4e80-8a57-c5e403175996\"}`, 1)
				}
				result := serveNativeAffinity(t, mux, auth, tc.path, body, tc.codexSession, nil)
				if result.Code != http.StatusOK {
					t.Fatalf("request status=%d body=%s", result.Code, result.Body.String())
				}
				if f.backend != "b" || f.cacheKey != tc.expectedCacheKey {
					t.Fatalf("backend=%q provider cache key=%q", f.backend, f.cacheKey)
				}
				id := result.Header().Get(sessionwire.HeaderAuthoritativeSessionID)
				if id == "" || id == firstID {
					t.Fatalf("turn %d did not allocate a new secure session", turn)
				}
				group := f.transcriptGroup(t, id)
				if group == "" || !strings.HasPrefix(group, "nsg_") {
					t.Fatalf("missing or invalid transcript grouping datum: %q", group)
				}
				if turn == 0 {
					firstID, firstGroup = id, group
				} else if group != firstGroup {
					t.Fatalf("fresh turn changed advisory group")
				}
			}
			want := affinity.Key{Scope: affinity.ScopeNativeSession, ID: firstGroup}
			if len(f.affinity.lookups) != 2 || f.affinity.lookups[0] != want || f.affinity.lookups[1] != want {
				t.Fatalf("unexpected affinity lookups: %+v", f.affinity.lookups)
			}
		})
	}
}

func TestMountedNativeAffinityOwnerAndResumeFencing(t *testing.T) {
	f := newNativeAffinityFixture(t)
	mux := f.mounted(t, openairesponses.Mount, true)
	const path = "/v1/responses"
	const body = `{"model":"m","input":"hello"}`
	auth := nativeAffinityScope("tenant-a", "issuer-a", "owner")
	first := serveNativeAffinity(t, mux, auth, path, body, "reused", nil)
	if first.Code != http.StatusOK || f.backend != "b" {
		t.Fatalf("first create status %d backend=%q body=%s", first.Code, f.backend, first.Body.String())
	}
	id := first.Header().Get(sessionwire.HeaderAuthoritativeSessionID)
	group := f.transcriptGroup(t, id)
	for _, tc := range []struct {
		owner, redaction string
		status           int
		visible          bool
	}{
		{"owner", "standard", http.StatusOK, true},
		{"owner", "strict", http.StatusOK, false},
		{"other-owner", "standard", http.StatusNotFound, false},
	} {
		diagnostics, err := sessiondiag.NewHandler("/debug/sessions", f.sessions, tc.redaction, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/debug/sessions/"+id+"/transcript", nil)
		req.Header.Set(sessiondiag.HeaderOwnerScope, tc.owner)
		result := httptest.NewRecorder()
		diagnostics.ServeHTTP(result, req)
		if result.Code != tc.status || strings.Contains(result.Body.String(), group) != tc.visible {
			t.Fatalf("group visibility for %s (%s) did not match transcript authorization: status=%d", tc.owner, tc.redaction, result.Code)
		}
	}
	for _, other := range []scope.PrincipalScopeView{
		nativeAffinityScope("tenant-a", "issuer-a", "other-owner"),
		nativeAffinityScope("tenant-b", "issuer-a", "owner"),
		nativeAffinityScope("tenant-a", "issuer-b", "owner"),
	} {
		fresh := serveNativeAffinity(t, mux, other, path, body, "reused", nil)
		if fresh.Code != http.StatusOK {
			t.Fatalf("cross-scope fresh create status=%d body=%s", fresh.Code, fresh.Body.String())
		}
		otherGroup := f.transcriptGroup(t, fresh.Header().Get(sessionwire.HeaderAuthoritativeSessionID))
		if otherGroup == "" || otherGroup == group {
			t.Fatal("native grouping digest was shared across security scopes")
		}
		before := len(f.affinity.lookups)
		foreign := serveNativeAffinity(t, mux, other, path, body, "reused", first.Header())
		if foreign.Code == http.StatusOK || len(f.affinity.lookups) != before {
			t.Fatalf("foreign resume reached route planning, status=%d", foreign.Code)
		}
	}
	resumed := serveNativeAffinity(t, mux, auth, path, body, "different-native-hint", first.Header())
	if resumed.Code != http.StatusOK || resumed.Header().Get(sessionwire.HeaderAuthoritativeSessionID) != id || f.backend != "b" {
		t.Fatalf("authorized resume changed session or backend: status=%d backend=%q body=%s", resumed.Code, f.backend, resumed.Body.String())
	}
	last := f.affinity.lookups[len(f.affinity.lookups)-1]
	if last.Scope != affinity.ScopeSession || last.ID != id {
		t.Fatalf("resume used an advisory key: %+v", last)
	}
}

type nativeAffinityObserver struct {
	reasons []string
}

func (o *nativeAffinityObserver) ObserveRouteDecision(_ context.Context, _, decision, detail string) {
	if decision == "affinity_degraded" {
		o.reasons = append(o.reasons, detail)
	}
}

func TestMountedNativeAffinityDisabledOrMalformedStartsFresh(t *testing.T) {
	const path = "/v1/responses"
	auth := nativeAffinityScope("tenant-a", "issuer-a", "owner")
	for _, tc := range []struct {
		name, body string
		enabled    bool
	}{
		{"disabled", `{"model":"m","input":"hello","prompt_cache_key":"a-key"}`, false},
		{"absent", `{"model":"m","input":"hello"}`, true},
		{"ambiguous", `{"model":"m","input":"hello","prompt_cache_key":"a","PROMPT_CACHE_KEY":"b"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeAffinityFixture(t)
			f.executor.AffinityMissingIdentity = affinity.MissingIdentityFailClosed
			observer := &nativeAffinityObserver{}
			f.executor.RouteObserver = observer
			mux := f.mounted(t, openairesponses.Mount, tc.enabled)
			for _, want := range []string{"b", "a"} {
				result := serveNativeAffinity(t, mux, auth, path, tc.body, "", nil)
				if result.Code != http.StatusOK || f.backend != want {
					t.Fatalf("fresh create status=%d backend=%q want %q", result.Code, f.backend, want)
				}
				if group := f.transcriptGroup(t, result.Header().Get(sessionwire.HeaderAuthoritativeSessionID)); group != "" {
					t.Fatal("unusable hint entered the transcript")
				}
			}
			if len(f.affinity.lookups) != 0 {
				t.Fatalf("fresh turn without a usable hint read affinity: %+v", f.affinity.lookups)
			}
			if len(observer.reasons) != 2 || observer.reasons[0] != "no_usable_session_hint" || observer.reasons[1] != "no_usable_session_hint" {
				t.Fatalf("unexpected degradation signals: %v", observer.reasons)
			}
		})
	}
}

func TestNativeAffinityFailClosedWithoutSessionAuthority(t *testing.T) {
	e := runtime.TestExecutor()
	e.AffinityMissingIdentity = affinity.MissingIdentityFailClosed
	views := execctx.Views{NativeSessionGroup: "advisory-only"}
	views.Session.AuthoritativeFirstTurn = true
	views.Session.ClientSessionHint = "client-only"
	_, ok, err := e.ResolveAffinityKeyForTest(routing.AffinitySession, views, true)
	if ok || !errors.Is(err, affinity.ErrIdentityRequired) {
		t.Fatalf("missing authoritative session admitted: ok=%v err=%v", ok, err)
	}
}

func (f *nativeAffinityFixture) transcriptGroup(t *testing.T, id string) string {
	t.Helper()
	items, err := f.sessions.Transcript(t.Context(), domain.SessionID(id), domain.ReadOptions{})
	if err != nil || len(items) == 0 {
		t.Fatalf("reading admitted transcript: items=%d err=%v", len(items), err)
	}
	var input struct {
		Group string `json:"native_session_group"`
	}
	if err := json.Unmarshal([]byte(items[0].PayloadRef), &input); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(items[0].PayloadRef, "client-cache-hint") || strings.Contains(items[0].PayloadRef, "1bacd9f8-a5ab-4e80-8a57-c5e403175996") {
		t.Fatal("raw native hint was written to the transcript")
	}
	return input.Group
}
