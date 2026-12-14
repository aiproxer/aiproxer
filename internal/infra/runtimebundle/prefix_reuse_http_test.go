package runtimebundle_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"gopkg.in/yaml.v3"
)

type prefixHTTPFixture struct {
	ps      *runtimebundle.ProcessServices
	gen     runtimebundle.GenerationRuntime
	manager *runtimehost.Manager
	handler http.Handler
	calls   []aipapi.Call
	scopes  []scope.PrincipalScopeView
	open    func(context.Context, aipapi.Call) (aipapi.ManagedEventStream, error)
	cfg     *config.Config
	opts    runtimebundle.BuildOptions
	prefix  httpcontract.PrefixReuse
	onBind  func(context.Context, prefixreuse.ProbeInput, aipapi.SessionRef)
}

func newPrefixHTTPFixture(t *testing.T, policy string, configure ...func(*prefixHTTPFixture)) *prefixHTTPFixture {
	t.Helper()
	f := &prefixHTTPFixture{}
	reg := pluginreg.NewRegistry()
	if err := standardplugins.InstallStandardBundleOn(reg, standardplugins.UpstreamAPIKeys{}); err != nil {
		t.Fatal(err)
	}
	err := reg.RegisterBackendWithProfiles("prefix-fixture", func(yaml.Node, *http.Client, pluginreg.BackendFactoryDeps) (execbackend.Backend, error) {
		return execbackend.Backend{BackendPrefixes: []string{"prefix-fixture"}, ModelInventory: modelinventory.StaticProvider{Source: modelinventory.SourceStaticBuiltin, Models: []modelinventory.Model{{CanonicalID: "fixture-model", NativeID: "fixture-model"}}}, Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools), Open: func(ctx context.Context, c aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			f.calls = append(f.calls, c)
			view, _ := scope.ScopeFromContext(ctx)
			f.scopes = append(f.scopes, view)
			if f.open != nil {
				return f.open(ctx, c)
			}
			return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "answer"}, {Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"}}), nil
		}}, nil
	}, pluginreg.BackendSecurityProfile{CredentialMode: pluginreg.CredentialNone, AccessScope: pluginreg.BackendAccessAny}, pluginreg.BackendExecutionProfile{Class: aipsdk.BackendExecutionInference})
	if err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
  prefix_reuse: %s
routing:
  max_attempts: 1
  default_route: "prefix-fixture:fixture-model"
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
  backends:
    - id: prefix-fixture
      enabled: true
`, policy)
	if policy == "" {
		raw = strings.Replace(raw, "  prefix_reuse: \n", "", 1)
	}
	f.cfg, _, err = config.StrictDecode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	f.opts.PluginRegistry = reg
	for _, configure := range configure {
		configure(f)
	}
	if err = config.Validate(f.cfg); err != nil {
		t.Fatal(err)
	}
	f.ps, err = runtimebundle.NewProcessServices(t.Context(), runtimebundle.ProcessServicesInput{Cfg: f.cfg, Log: testkit.DiscardLogger(), Opts: &f.opts})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.ps.Close() })
	f.gen, err = runtimebundle.CompileGeneration(t.Context(), runtimebundle.GenerationCompileInput{Process: f.ps, Compose: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
		f.prefix = in.Frontends.PrefixReuse
		if bind := f.prefix.Bind; bind != nil {
			in.Frontends.PrefixReuse.Bind = func(ctx context.Context, frontend, operation string, session aipapi.SessionRef, selector string) (context.Context, prefixreuse.ProbeInput, bool) {
				bound, probe, ok := bind(ctx, frontend, operation, session, selector)
				if ok && f.onBind != nil {
					f.onBind(bound, probe, session)
				}
				return bound, probe, ok
			}
		}
		return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.gen.Close() })
	f.manager = runtimehost.NewManager(4, nil)
	if err = f.manager.Publish(f.manager.PrepareRequestPlane("prefix", f.gen)); err != nil {
		t.Fatal(err)
	}
	f.handler = runtimehost.NewGenerationDispatcher(f.manager)
	return f
}

func (f *prefixHTTPFixture) post(t *testing.T, body string, parent http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if parent != nil {
		req.Header.Set(aipsdk.HeaderSessionID, parent.Get(aipsdk.HeaderSessionID))
		req.Header.Set(aipsdk.HeaderResumeToken, parent.Get(aipsdk.HeaderResumeToken))
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func prefixHTTPStats(t *testing.T, g runtimebundle.GenerationRuntime) prefixreuse.Stats {
	t.Helper()
	v, ok := g.(interface{ PrefixReuseStats() prefixreuse.Stats })
	if !ok {
		t.Fatal("real generation has no prefix-reuse consumer")
	}
	return v.PrefixReuseStats()
}

func TestPrefixReuseHTTP_RealSessionConsumesVerifiedHistory(t *testing.T) {
	t.Parallel()
	f := newPrefixHTTPFixture(t, "")
	const first = `{"messages":[{"role":"user","content":"original"}],"model":"prefix-fixture:fixture-model","stream":true}`
	one := f.post(t, first, nil)
	if one.Code != 200 || !strings.Contains(one.Body.String(), "answer") {
		t.Fatalf("first status=%d body=%s", one.Code, one.Body.String())
	}
	if one.Header().Get(aipsdk.HeaderSessionID) == "" || one.Header().Get(aipsdk.HeaderResumeToken) == "" {
		t.Fatal("missing genuine resume carriers")
	}
	if len(f.scopes) != 1 {
		t.Fatalf("actual backend invocations=%d", len(f.scopes))
	}
	view := f.scopes[0]
	if ex, ok := f.gen.ExecutorView().(*runtime.Executor); !ok || !ex.SyntheticLocalPrincipal {
		t.Fatal("fixture is not the existing authorized local single-user mode")
	}
	if view.SafeClaims["issuer"] != "" {
		t.Fatal("fixture unexpectedly acquired synthetic issuer attribution")
	}
	if view.SubjectKind != scope.SubjectLocal || view.AuthMethod != scope.Known("local_noop") || !view.PrincipalID.IsKnown() || !view.TenantID.IsUnknown() {
		t.Fatal("fixture did not exercise the unmodified stock HTTP local-noop authority")
	}
	t.Log("actual ComposeStandardHTTP request: trusted local-noop principal is known, tenant absent; normal turn reached backend exactly once")
	if got := prefixHTTPStats(t, f.gen); got.Entries != 1 || got.Hits != 0 {
		t.Fatalf("first successful turn did not seed independently: %+v", got)
	}
	const second = `{"messages":[{"role":"user","content":"original"},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}],"model":"prefix-fixture:fixture-model","temperature":0.25,"stream":false}`
	two := f.post(t, second, one.Header())
	if two.Code != 200 || !strings.Contains(two.Body.String(), "answer") {
		t.Fatalf("second status=%d body=%s", two.Code, two.Body.String())
	}
	stats := prefixHTTPStats(t, f.gen)
	// A lookup hit alone cannot prove that the codec consumed a verified prefix.
	if stats.Hits != 1 || stats.Entries != 1 || stats.VerifiedResumes != 1 || stats.VerifiedItems != 1 {
		t.Fatalf("no endpoint hit: %+v", stats)
	}
	if len(f.calls) != 2 || len(aipapi.NormalizedItems(f.calls[1])) != 3 || aipapi.NormalizedItems(f.calls[1])[0].Content[0].Text != "original" || aipapi.NormalizedItems(f.calls[1])[2].Content[0].Text != "next" {
		t.Fatalf("execution lost current full history: %+v", f.calls)
	}
}

func TestPrefixReuseHTTP_TokenOnlyResumeConsumesSameSessionHistory(t *testing.T) {
	t.Parallel()
	f := newPrefixHTTPFixture(t, "")
	one := f.post(t, prefixHTTPSeed, nil)
	if one.Code != http.StatusOK || one.Header().Get(aipsdk.HeaderResumeToken) == "" {
		t.Fatalf("real issued resume token missing: HTTP=%d", one.Code)
	}
	headers := make(http.Header)
	headers.Set(aipsdk.HeaderResumeToken, one.Header().Get(aipsdk.HeaderResumeToken))
	two := f.post(t, prefixHTTPResume, headers)
	if two.Code != http.StatusOK || two.Header().Get(aipsdk.HeaderSessionID) != one.Header().Get(aipsdk.HeaderSessionID) {
		t.Fatalf("token-only resume changed authorized session: HTTP=%d", two.Code)
	}
	if len(f.calls) != 2 || f.calls[1].Session.ALegID != f.calls[0].Session.ALegID || f.calls[1].Session.AuthoritativeSessionID != f.calls[0].Session.AuthoritativeSessionID || len(aipapi.NormalizedItems(f.calls[1])) != 3 || aipapi.NormalizedItems(f.calls[1])[0].Content[0].Text != "original" || aipapi.NormalizedItems(f.calls[1])[2].Content[0].Text != "next" || f.scopes[0].PrincipalID != f.scopes[1].PrincipalID {
		t.Fatalf("token-only resume lost authorized content: %+v", f.calls)
	}
	if got := prefixHTTPStats(t, f.gen); got.Hits != 1 || got.VerifiedResumes != 1 || got.VerifiedItems != 1 {
		t.Fatalf("token-only resume skipped verified history: %+v", got)
	}
}

func TestPrefixReuseHTTP_OptionalCaptureKeepsColdAdmission(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		contents []string
	}{
		{"inline history", []string{strings.Repeat("x", 40000), strings.Repeat("y", 40000)}},
		{"spill candidate", []string{strings.Repeat("x", 106450)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var messages []string
			for _, content := range tc.contents {
				messages = append(messages, fmt.Sprintf(`{"role":"user","content":%q}`, content))
			}
			body := `{"messages":[` + strings.Join(messages, ",") + `],"model":"prefix-fixture:fixture-model","stream":false}`
			budget := int64(len(body) + len(body)%spill.Threshold)
			var coldErrors []string
			for _, enabled := range []bool{false, true} {
				t.Run(fmt.Sprint(enabled), func(t *testing.T) {
					policy := "{memory_budget_bytes: 0}"
					if enabled {
						policy = prefixHTTPPolicy
					}
					f := newPrefixHTTPFixture(t, policy, func(f *prefixHTTPFixture) {
						f.cfg.Observability.Metrics.Enabled = true
						f.cfg.Observability.Metrics.Path = "/metrics"
						f.cfg.Server.MaxRequestBodyBytes = budget
						f.cfg.Server.MaxInflightDecodeBytes = budget
					})
					observed := false
					f.open = func(_ context.Context, call aipapi.Call) (aipapi.ManagedEventStream, error) {
						normalized := aipapi.NormalizedItems(call)
						if len(normalized) != len(tc.contents) {
							return nil, fmt.Errorf("cold fallback changed message count")
						}
						for i, message := range normalized {
							if message.Role != aipapi.RoleUser || len(message.Content) != 1 {
								return nil, fmt.Errorf("cold fallback changed message %d role/parts", i)
							}
							part := message.Content[0]
							content := part.Text
							if part.TextBlob != nil {
								r, err := part.TextBlob.Open()
								if err != nil {
									return nil, err
								}
								payload, err := io.ReadAll(r)
								closeErr := r.Close()
								if err != nil || closeErr != nil {
									return nil, fmt.Errorf("cold request spill read/close: read=%v close=%v", err, closeErr)
								}
								content = string(payload)
							}
							if content != tc.contents[i] {
								return nil, fmt.Errorf("cold fallback changed message %d", i)
							}
						}
						observed = true
						return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "answer"}, {Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"}}), nil
					}
					rec := f.post(t, body, nil)
					t.Logf("enabled=%t HTTP=%d calls=%d body=%d budget=%d", enabled, rec.Code, len(f.calls), len(body), budget)
					if rec.Code != 200 || len(f.calls) != 1 || !observed {
						t.Fatalf("optional retention refused cold request: status=%d calls=%d body=%s", rec.Code, len(f.calls), rec.Body.String())
					}
					if enabled {
						if got := prefixDecisions(t, f.ps.Metrics.Registry); got["decode_budget"] != 1 {
							t.Fatalf("optional capture admission fallback invisible: %v", got)
						}
					}
					for i, invalid := range []string{body[:len(body)-1], strings.Replace(body, `"role":"user"`, `"role":123`, 1)} {
						rec := f.post(t, invalid, nil)
						if rec.Code != 400 || len(f.calls) != 1 {
							t.Fatalf("original validation error lost: HTTP=%d calls=%d body=%s", rec.Code, len(f.calls), rec.Body.String())
						}
						if !enabled {
							coldErrors = append(coldErrors, rec.Body.String())
						} else if len(coldErrors) <= i || rec.Body.String() != coldErrors[i] {
							t.Fatalf("optional replay changed original validation error: %s", rec.Body.String())
						}
					}
					limiter, ok := f.ps.DecodeAdmission.(*decodeqos.Limiter)
					if !ok {
						t.Fatal("real HTTP decode limiter unavailable")
					}
					release, ok, err := limiter.TryRetain(t.Context(), budget)
					if err != nil || !ok {
						t.Fatalf("request/capture error leaked admission capacity: %v", err)
					}
					release()
				})
			}
		})
	}
}

func TestPrefixReuseHTTP_DisabledNoCoverage(t *testing.T) {
	t.Parallel()
	f := newPrefixHTTPFixture(t, `{memory_budget_bytes: 0}`)
	const body = `{"messages":[{"role":"user","content":"test"}],"model":"prefix-fixture:fixture-model","stream":true}`
	rec := f.post(t, body, nil)
	if rec.Code != 200 {
		t.Fatalf("disabled: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := prefixHTTPStats(t, f.gen); got.Entries != 0 || got.Hits != 0 {
		t.Fatalf("disabled should not retain any entry: %+v", got)
	}
	if len(f.calls) != 1 {
		t.Fatalf("disabled: backend calls=%d", len(f.calls))
	}
}

func TestPrefixReuseHTTP_UpstreamErrorNoPublish(t *testing.T) {
	t.Parallel()
	f := newPrefixHTTPFixture(t, `{memory_budget_bytes: 1048576, max_entries: 16, idle_ttl: 1m}`)
	f.open = func(_ context.Context, _ aipapi.Call) (aipapi.ManagedEventStream, error) {
		return nil, fmt.Errorf("upstream unavailable")
	}
	const body = `{"messages":[{"role":"user","content":"test"}],"model":"prefix-fixture:fixture-model","stream":true}`
	rec := f.post(t, body, nil)
	if rec.Code == 200 {
		t.Fatal("upstream error: expected non-200 response")
	}
	if got := prefixHTTPStats(t, f.gen); got.Entries != 0 {
		t.Fatalf("upstream error must not seed: %+v", got)
	}
}
