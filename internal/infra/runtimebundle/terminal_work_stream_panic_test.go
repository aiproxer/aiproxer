package runtimebundle_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	terminalapp "github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/infra/terminalwork/workstore"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

const terminalStreamPanicSecret = "PRIVATE_TERMINAL_WORK_STREAM_PANIC"

func TestTerminalWorkPanic_ActiveProxyStreamSurvives(t *testing.T) {
	t.Parallel()
	const child = "AIP_TEST_CS12_ACTIVE_STREAM"
	if mode := os.Getenv(child); mode == "guarded" || mode == "unguarded" {
		runTerminalWorkPanicScenario(t, mode == "unguarded")
		return
	}
	for _, mode := range []string{"guarded", "unguarded"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTerminalWorkPanic_ActiveProxyStreamSurvives$", "-test.v", "-test.count=1")
			tempRoot := t.TempDir()
			cmd.Env = append(cmd.Environ(), child+"="+mode,
				"TMPDIR="+tempRoot, "TMP="+tempRoot, "TEMP="+tempRoot)
			out, err := cmd.CombinedOutput()
			if cmd.Process == nil {
				t.Fatalf("start serving subprocess: %v", err)
			}
			checkTerminalWorkSubprocess(t, cmd.Process.Pid, mode, string(out), err)
		})
	}
}

func checkTerminalWorkSubprocess(t *testing.T, pid int, mode, output string, err error) {
	t.Helper()
	reached := strings.Contains(output, fmt.Sprintf("fault reached pid=%d\n", pid))
	completed := strings.Contains(output, fmt.Sprintf("serving scenario completed pid=%d\n", pid))
	sanitized := strings.ReplaceAll(output, terminalStreamPanicSecret, "[REDACTED]")
	if mode == "unguarded" {
		exit, crashed := err.(*exec.ExitError)
		if !crashed || exit.ExitCode() != 2 || !reached || completed || !strings.Contains(output, "panic: "+terminalStreamPanicSecret) {
			t.Fatalf("expected an unguarded panic after both streams became active (pid=%d): %v\n%s", pid, err, sanitized)
		}
		t.Logf("pid=%d exited after the unguarded worker panic while both streams were active", pid)
		return
	}
	if err != nil || !reached || !completed || strings.Contains(output, terminalStreamPanicSecret) {
		t.Fatalf("serving subprocess pid=%d: %v\n%s", pid, err, sanitized)
	}
	t.Logf("pid=%d served both active streams and a later request after the worker panic", pid)
}

func runTerminalWorkPanicScenario(t *testing.T, unguarded bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	unblock := make(chan struct{})
	gates := map[string]<-chan struct{}{"cs18-b": unblock, "cs18-c": unblock, "cs18-d": nil}
	upstream := httptest.NewServer(testkit.PausedChatProvider("stream-model", gates, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/models" {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"stream-model"}]}`)
	})))
	t.Cleanup(upstream.Close)
	path := filepath.Join(t.TempDir(), "terminal-work-stream.yaml")
	cfg := fmt.Sprintf(`server:
  address: "127.0.0.1:0"
  auth_mode: external
  pre_request_keepalive: {enabled: true, interval: 10ms}
access:
  mode: multi_user
auth:
  handler: local_api_key
  required_level: api_key
  local_api_keys:
    - key_id: a
      principal_id: stream-a
      key: "cs18-stream-a-key-0123456789"
      attribution: {tenant_id: tenant-a}
    - key_id: b
      principal_id: stream-b
      key: "cs18-stream-b-key-0123456789"
      attribution: {tenant_id: tenant-b}
    - key_id: c
      principal_id: stream-c
      key: "cs18-stream-c-key-0123456789"
      attribution: {tenant_id: tenant-c}
    - key_id: d
      principal_id: stream-d
      key: "cs18-stream-d-key-0123456789"
      attribution: {tenant_id: tenant-d}
continuity:
  in_memory: true
  store: memory
plugins:
  frontends:
    - id: openai-legacy
      enabled: true
      config: {}
  backends:
    - kind: custom-openai-legacy-compatible
      id: wire-backend
      enabled: true
      config:
        backend_prefix: wire-backend
        base_url: %q
`, upstream.URL+"/v1")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	base, err := workstore.NewMemoryStore(workstore.MemoryConfig{StoreID: "cs12-stream"})
	if err != nil {
		t.Fatal(err)
	}
	store := &terminalStreamFaultStore{
		MemoryStore: base, unguarded: unguarded, fault: make(chan struct{}), healthy: make(chan struct{}),
	}
	logs := new(terminalWorkTestLog)
	fault := &holdaliveFault{processing: make(chan struct{}), invoked: make(chan struct{})}
	host, err := runtimebundle.BuildHost(ctx, runtimebundle.BuildHostInput{
		ConfigPath: path, HandlerComposer: fault.compose, LogWriter: logs,
		Mandatory: aipsdk.StandardDistributionRequirements(),
		Production: runtimebundle.ProductionOptions{
			TerminalWorkStore: store, TerminalWorkTickInterval: 10 * time.Millisecond, TerminalWorkClaimLimit: 1,
			TerminalWorkProviders: []terminalapp.EffectProvider{stubEffectProvider{id: "cs12-provider"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := host.Close(closeCtx); err != nil {
			t.Errorf("close serving host: %v", err)
		}
	})
	proxy := httptest.NewServer(host.HTTPHandler())
	t.Cleanup(proxy.Close)
	streamB := testkit.OpenPausedChat(ctx, t, proxy.Client(), proxy.URL, "stream-model",
		"cs18-b", "cs18-stream-b-key-0123456789")
	streamC := testkit.OpenPausedChat(ctx, t, proxy.Client(), proxy.URL, "stream-model",
		"cs18-c", "cs18-stream-c-key-0123456789")

	assertHoldaliveFault(ctx, t, proxy, fault)
	seedTerminalStreamWork(ctx, t, base, "fault")
	select {
	case <-store.fault:
	case <-ctx.Done():
		t.Fatal("worker did not reach the fault")
	}
	seedTerminalStreamWork(ctx, t, base, "healthy")
	select {
	case <-store.healthy:
	case <-ctx.Done():
		t.Fatal("worker did not process later independent terminal work")
	}
	assertTerminalStreamWork(ctx, t, base)
	close(unblock)
	streamB.Finish()
	streamC.Finish()
	testkit.OpenPausedChat(ctx, t, proxy.Client(), proxy.URL, "stream-model",
		"cs18-d", "cs18-stream-d-key-0123456789").Finish()
	if logs.leaked.Load() {
		t.Fatal("host logs contained the raw fault value")
	}
	fmt.Printf("serving scenario completed pid=%d\n", os.Getpid())
}

type holdaliveFault struct {
	processing chan struct{}
	invoked    chan struct{}
}

func (f *holdaliveFault) compose(ctx context.Context, cfg *config.Config, log *slog.Logger, input stdhttp.StandardHTTPInput) (http.Handler, error) {
	input.Frontends.Executor = holdaliveFaultExecutor{ExecutorView: input.Frontends.Executor, fault: f}
	return stdhttp.ComposeStandardHTTP(ctx, cfg, log, input)
}

type holdaliveFaultExecutor struct {
	aipsdk.ExecutorView
	fault *holdaliveFault
}

func (e holdaliveFaultExecutor) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	items := aipapi.NormalizedItems(*call)
	if len(items) != 1 || items[0].Kind != aipapi.ItemKindMessage || len(items[0].Content) != 1 {
		return nil, fmt.Errorf("CS18 expected one request prompt")
	}
	prompt := items[0].Content[0].Text
	owner, ok := strings.CutPrefix(prompt, "cs18-")
	if !ok || len(owner) != 1 || !strings.Contains("abcd", owner) {
		return nil, fmt.Errorf("unexpected CS18 request prompt %q", prompt)
	}
	principal, ok := scope.ScopeFromContext(ctx)
	if !ok || principal.TenantID.String() != "tenant-"+owner || principal.PrincipalID.String() != "stream-"+owner {
		return nil, fmt.Errorf("wrong authenticated scope for %s: tenant=%q principal=%q",
			prompt, principal.TenantID, principal.PrincipalID)
	}
	if owner != "a" {
		return e.ExecutorView.Execute(ctx, call)
	}
	select {
	case <-e.fault.processing:
		close(e.fault.invoked)
		panic(terminalStreamPanicSecret)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func assertHoldaliveFault(ctx context.Context, t *testing.T, proxy *httptest.Server, fault *holdaliveFault) {
	t.Helper()
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
			if code == http.StatusProcessing {
				select {
				case <-fault.processing:
				default:
					close(fault.processing)
				}
			}
			return nil
		},
	})
	const body = `{"model":"stream-model","stream":true,"messages":[{"role":"user","content":"cs18-a"}]}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer cs18-stream-a-key-0123456789")
	resp, err := proxy.Client().Do(req)
	if err != nil {
		t.Fatalf("tenant A must receive a final HTTP error after the 102: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	select {
	case <-fault.invoked:
	default:
		t.Fatal("tenant A never reached the holdalive fault after an observed 102")
	}
	if err != nil || resp.StatusCode != http.StatusInternalServerError ||
		!bytes.Contains(raw, []byte(`"error"`)) || bytes.Contains(raw, []byte(terminalStreamPanicSecret)) ||
		bytes.Contains(raw, []byte("[DONE]")) {
		t.Fatalf("tenant A: expected a sanitized final 500 after the 102, got status %d, read error %v", resp.StatusCode, err)
	}
}

func assertTerminalStreamWork(ctx context.Context, t *testing.T, store *workstore.MemoryStore) {
	t.Helper()
	fault, err := store.GetByWorkID(ctx, "fault")
	if err != nil || fault.State != sdk.WorkStateClaimed || fault.Attempts != 0 || fault.Lease.OwnerID == "" {
		t.Fatalf("fault must remain claimed for recovery: state=%s attempts=%d has_owner=%t error=%v",
			fault.State, fault.Attempts, fault.Lease.OwnerID != "", err)
	}
	healthy, err := store.GetByWorkID(ctx, "healthy")
	if err != nil || healthy.State != sdk.WorkStateCompleted || healthy.Attempts != 0 || healthy.Lease.OwnerID != "" {
		t.Fatalf("healthy work must complete once and release its claim: state=%s attempts=%d has_owner=%t error=%v",
			healthy.State, healthy.Attempts, healthy.Lease.OwnerID != "", err)
	}
}

type terminalWorkTestLog struct{ leaked atomic.Bool }

func (l *terminalWorkTestLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(terminalStreamPanicSecret)) {
		l.leaked.Store(true)
	}
	return len(p), nil
}

type terminalStreamFaultStore struct {
	*workstore.MemoryStore
	unguarded      bool
	fault, healthy chan struct{}
}

func (s *terminalStreamFaultStore) Complete(ctx context.Context, cmd terminalwork.CompleteCommand) error {
	if cmd.WorkID == "fault" {
		fmt.Printf("fault reached pid=%d\n", os.Getpid())
		if s.unguarded {
			go func() { panic(terminalStreamPanicSecret) }()
			return nil
		}
		close(s.fault)
		panic(terminalStreamPanicSecret)
	}
	if err := s.MemoryStore.Complete(ctx, cmd); err != nil {
		return err
	}
	if cmd.WorkID == "healthy" {
		close(s.healthy)
	}
	return nil
}

func seedTerminalStreamWork(ctx context.Context, t *testing.T, store *workstore.MemoryStore, id string) {
	t.Helper()
	rec := terminalwork.WorkRecord{
		WorkID: id, SourceKey: terminalwork.SourceKey{IdentityVersion: 1, Key: id}, PayloadVersion: 1,
		Kind: sdk.WorkKindSettleRequestProvider, State: sdk.WorkStateIntent, ProviderID: "cs12-provider", Payload: []byte(`{}`),
	}
	if err := store.AppendIntent(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := store.PromotePending(ctx, terminalwork.PromotePendingCommand{WorkID: id}); err != nil {
		t.Fatal(err)
	}
}
