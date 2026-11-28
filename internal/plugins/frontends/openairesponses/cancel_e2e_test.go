package openairesponses_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestHandler_cancelResponseEndToEndCancelsRuntimeBLeg(t *testing.T) {
	t.Parallel()
	testResponseCancel(t, false)
}

func TestHandler_CancelPanicLeavesUnrelatedResponseRunning(t *testing.T) {
	const child = "AIP_TEST_RESPONSE_CANCEL_PANIC_CHILD"
	if os.Getenv(child) == "1" {
		testResponseCancel(t, true)
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHandler_CancelPanicLeavesUnrelatedResponseRunning$")
	cmd.Env = append(os.Environ(), child+"=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("HTTP cancellation subprocess: %v\n%s", err, output)
	}
}

func testResponseCancel(t *testing.T, injectPanic bool) {
	t.Helper()
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	inner := newHTTPBlockingBLeg()
	inner.cancelPanic = injectPanic
	innerEvents := make(chan aipapi.Event, 2)
	inner.events = innerEvents
	peer := newHTTPBlockingBLeg()
	peerEvents := make(chan aipapi.Event, 2)
	peer.events = peerEvents
	var opens atomic.Int32
	ex := runtime.TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)
	ex.ALegLifecycle = leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{CancelTimeout: time.Second})
	ex.Backends = map[string]execbackend.Backend{
		"managed": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				switch opens.Add(1) {
				case 1:
					if injectPanic {
						return inner, nil
					}
					return aipapi.NewFixedEventStream([]aipapi.Event{
						{Kind: aipapi.EventTextDelta, Delta: "previous response"},
						{Kind: aipapi.EventResponseFinished, FinishReason: "stop"},
					}), nil
				case 2:
					if !injectPanic {
						return inner, nil
					}
				}
				return peer, nil
			},
		},
	}
	testkit.WireConformanceExecutorSecureSession(t, ex)
	exec := &capturingRuntimeExec{Executor: ex}
	mux := http.NewServeMux()
	if err := openairesponses.Mount(mux, aipsdk.FrontendMountOptions{
		Exec: exec, DefaultRoute: "managed:gpt-4o-mini",
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, tenant := r.Header.Get("X-Test-Principal"), "tenant-a"
		origin := scope.OriginClient
		if principal == "owner-internal-origin" {
			principal, origin = "owner", scope.OriginInternal
		}
		if principal == "owner-other-tenant" {
			principal, tenant = "owner", "tenant-b"
		}
		ctx := scope.WithScope(r.Context(), scope.PrincipalScopeView{
			PrincipalID: scope.Known(principal),
			TenantID:    scope.Known(tenant),
			Origin:      origin,
		})
		mux.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(srv.Close)

	client := &http.Client{Timeout: 10 * time.Second}
	var previousID string
	var resume http.Header
	if !injectPanic {
		previousResource, previous, headers := openCancelTestResponse(t, client, srv.URL, "previous request", nil)
		previousID, resume = previousResource.ID, headers
		if body, err := io.ReadAll(previous); err != nil || !strings.Contains(string(body), "response.completed") {
			t.Fatalf("previous response did not complete: %s, %v", body, err)
		}
	}
	created, activeReader, lineage := openCancelTestResponse(t, client, srv.URL, "active request", resume)
	responseID := created.ID
	aLegID := lineage.Get(sessionwire.HeaderALegID)
	sessionID := lineage.Get(sessionwire.HeaderAuthoritativeSessionID)
	assertOpaqueInteractiveID(t, responseID, aLegID, sessionID)

	var peerReader *bufio.Reader
	if injectPanic {
		_, peerReader, _ = openCancelTestResponse(t, client, srv.URL, "independent request", nil)
	} else {
		var peerLineage http.Header
		_, peerReader, peerLineage = openCancelTestResponse(t, client, srv.URL, "overlapping resume", resume)
		if aLegID != peerLineage.Get(sessionwire.HeaderALegID) {
			t.Fatal("overlapping resumed turns must share lineage")
		}
		if aLegID != resume.Get(sessionwire.HeaderALegID) {
			t.Fatal("resumed turn must reuse the previous A-leg")
		}
		for _, tc := range []struct {
			id        string
			principal string
			status    int
		}{
			{previousID, "owner", http.StatusNotFound},
			{frontendpipe.FormatOpenAICancellationCarrier(aLegID, sessionID), "owner", http.StatusNotFound},
			{"resp_nativeproviderid", "owner", http.StatusNotFound},
			{responseID, "another-owner", http.StatusNotFound},
			{responseID, "owner-other-tenant", http.StatusNotFound},
			{responseID, "owner-internal-origin", http.StatusNotFound},
		} {
			b, status := cancelTestResponse(t, client, srv.URL, tc.id, tc.principal, lineage)
			if status != tc.status {
				t.Fatalf("cancel as %s: status=%d want=%d body=%s", tc.principal, status, tc.status, b)
			}
		}
		select {
		case <-inner.closed:
			t.Fatal("rejected cancellation reached the active backend")
		default:
		}
		innerEvents <- aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "output before cancellation"}
		innerEvents <- aipapi.Event{
			Kind: aipapi.EventToolCallStarted, ToolCallID: "call_cancel_custom", ToolName: "patch",
			CustomTool: true, ProviderToolItemID: "ctc_cancel_custom",
		}
		innerEvents <- aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call_cancel_custom", Delta: "module:update", CustomTool: true}
		innerEvents <- aipapi.Event{Kind: aipapi.EventToolCallFinished, ToolCallID: "call_cancel_custom", CustomTool: true}
		for {
			line, err := activeReader.ReadString('\n')
			if err != nil {
				t.Fatalf("waiting for active output: %v", err)
			}
			if strings.Contains(line, `"type":"response.output_item.done"`) && strings.Contains(line, "ctc_cancel_custom") {
				break
			}
		}
	}
	unrelatedHeaders := make(http.Header)
	unrelatedHeaders.Set(sessionwire.HeaderALegID, "unrelated-leg")
	unrelatedHeaders.Set(sessionwire.HeaderAuthoritativeSessionID, "unrelated-session")
	b, gotStatus := cancelTestResponse(t, client, srv.URL, responseID, "owner", unrelatedHeaders)
	status := http.StatusOK
	if injectPanic {
		status = http.StatusInternalServerError
	}
	if gotStatus != status {
		t.Fatalf("cancel status=%d want=%d body=%s", gotStatus, status, b)
	}
	if got, want := inner.calls(), []string{"cancel:explicit", "close"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("backend B-leg calls=%v want %v", got, want)
	}
	if !injectPanic {
		streamTail, streamErr := io.ReadAll(activeReader)
		if streamErr != nil {
			t.Fatalf("read cancelled stream: %v", streamErr)
		}
		if strings.Contains(string(streamTail), `"type":"response.failed"`) {
			t.Fatalf("cancelled resource was also reported failed: %s", streamTail)
		}
		var resource cancellationResource
		if err := json.Unmarshal(b, &resource); err != nil {
			t.Fatal(err)
		}
		if resource.ID != responseID || resource.Object != "response" || resource.Model != created.Model ||
			resource.Status != "cancelled" || resource.CreatedAt != created.CreatedAt || resource.Output == nil {
			t.Fatalf("incomplete cancelled Response: %s", b)
		}
		if len(resource.Output) != 2 || !strings.Contains(string(resource.Output[0]), "output before cancellation") ||
			!strings.Contains(string(resource.Output[1]), `"type":"custom_tool_call"`) ||
			!strings.Contains(string(resource.Output[1]), `"call_id":"call_cancel_custom"`) ||
			!strings.Contains(string(resource.Output[1]), `"input":"module:update"`) {
			t.Fatalf("cancelled Response lost completed output: %s", b)
		}
	}
	if injectPanic && (strings.Contains(string(b), "private-response-cancel-panic") || strings.Contains(string(b), `"status":"cancelled"`)) {
		t.Fatalf("unsafe or false cancellation response: %s", b)
	}
	select {
	case <-peer.closed:
		t.Fatal("cancellation closed the other live response")
	default:
	}
	peerEvents <- aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "unrelated response survived"}
	peerEvents <- aipapi.Event{Kind: aipapi.EventResponseFinished, FinishReason: "stop"}
	close(peerEvents)
	body, err := io.ReadAll(peerReader)
	if err != nil || !strings.Contains(string(body), "unrelated response survived") || !strings.Contains(string(body), "response.completed") {
		t.Fatalf("unrelated response did not complete: %s, %v", body, err)
	}
}

type cancellationResource struct {
	ID        string            `json:"id"`
	Object    string            `json:"object"`
	Status    string            `json:"status"`
	Model     string            `json:"model"`
	CreatedAt int64             `json:"created_at"`
	Output    []json.RawMessage `json:"output"`
}

func openCancelTestResponse(t *testing.T, client *http.Client, url, input string, resume http.Header) (cancellationResource, *bufio.Reader, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+"/v1/responses", strings.NewReader(`{"model":"gpt-4o-mini","input":"`+input+`","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-Principal", "owner")
	if resume != nil {
		req.Header.Set(sessionwire.HeaderAuthoritativeSessionID, resume.Get(sessionwire.HeaderAuthoritativeSessionID))
		req.Header.Set(sessionwire.HeaderResumeToken, resume.Get(sessionwire.HeaderResumeToken))
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("stream status=%d body=%s", resp.StatusCode, b)
	}
	aLegID := strings.TrimSpace(resp.Header.Get(sessionwire.HeaderALegID))
	if aLegID == "" {
		t.Fatal("stream response did not expose A-leg carrier")
	}
	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(line, "response.created") {
		t.Fatalf("first SSE line = %q", line)
	}
	created, err := readResponseCreated(reader)
	if err != nil {
		t.Fatal(err)
	}
	if created.ID == "" || created.CreatedAt == 0 || created.Model == "" {
		t.Fatalf("response.created event omitted identity: %+v", created)
	}

	return created, reader, resp.Header
}

func cancelTestResponse(t *testing.T, client *http.Client, url, id, principal string, headers http.Header) ([]byte, int) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+"/v1/responses/"+id+"/cancel", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test-Principal", principal)
	if headers != nil {
		req.Header.Set(sessionwire.HeaderALegID, headers.Get(sessionwire.HeaderALegID))
		req.Header.Set(sessionwire.HeaderAuthoritativeSessionID, headers.Get(sessionwire.HeaderAuthoritativeSessionID))
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body, resp.StatusCode
}

func readResponseCreated(reader *bufio.Reader) (cancellationResource, error) {
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return cancellationResource{}, err
		}
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var payload struct {
			Response cancellationResource `json:"response"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &payload); err != nil {
			return cancellationResource{}, err
		}
		return payload.Response, nil
	}
}

type capturingRuntimeExec struct {
	*runtime.Executor
	mu      sync.Mutex
	lastErr error
}

func (e *capturingRuntimeExec) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	es, err := e.Executor.Execute(ctx, call)
	e.mu.Lock()
	e.lastErr = err
	e.mu.Unlock()
	return es, err
}

func (e *capturingRuntimeExec) err() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastErr
}

type httpBlockingBLeg struct {
	closed      chan struct{}
	events      <-chan aipapi.Event
	cancelPanic bool
	once        sync.Once
	mu          sync.Mutex
	log         []string
}

func newHTTPBlockingBLeg() *httpBlockingBLeg {
	return &httpBlockingBLeg{closed: make(chan struct{})}
}

func (s *httpBlockingBLeg) Recv(ctx context.Context) (aipapi.Event, error) {
	if ctx == nil {
		return aipapi.Event{}, aipapi.ErrNilContext
	}
	select {
	case <-ctx.Done():
		return aipapi.Event{}, ctx.Err()
	case <-s.closed:
		return aipapi.Event{}, leglifecycle.ErrALegCanceled
	case ev, ok := <-s.events:
		if !ok {
			return aipapi.Event{}, io.EOF
		}
		return ev, nil
	}
}

func (s *httpBlockingBLeg) Cancel(_ context.Context, cause leglifecycle.CancelCause) leglifecycle.CancelResult {
	s.mu.Lock()
	s.log = append(s.log, "cancel:"+string(cause.Kind))
	s.mu.Unlock()
	if s.cancelPanic {
		panic("private-response-cancel-panic")
	}
	return leglifecycle.CancelResult{Mode: leglifecycle.CancelModeProvider}
}

func (s *httpBlockingBLeg) Close() error {
	s.once.Do(func() { close(s.closed) })
	s.mu.Lock()
	s.log = append(s.log, "close")
	s.mu.Unlock()
	return nil
}

func (s *httpBlockingBLeg) calls() []string {
	deadline := time.After(time.Second)
	for {
		s.mu.Lock()
		out := append([]string(nil), s.log...)
		s.mu.Unlock()
		if len(out) >= 2 {
			return out
		}
		select {
		case <-deadline:
			return out
		case <-time.After(time.Millisecond):
		}
	}
}

var (
	_ aipapi.EventStream       = (*httpBlockingBLeg)(nil)
	_ leglifecycle.BLegAttempt = (*httpBlockingBLeg)(nil)
)

func streamResponseIDs(t *testing.T, body string) map[string]string {
	t.Helper()
	ids := make(map[string]string)
	for _, event := range sseDataPayloads(t, body) {
		if resource, ok := event["response"].(map[string]any); ok {
			kind, _ := event["type"].(string)
			ids[kind], _ = resource["id"].(string)
		}
	}
	created := ids["response.created"]
	if created == "" || ids["response.in_progress"] != created || ids["response.completed"] != created {
		t.Fatalf("response ID changed across frames: %+v", ids)
	}
	return ids
}

func readInteractiveResponseID(t *testing.T, body io.Reader) string {
	t.Helper()
	var resource struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(body).Decode(&resource); err != nil || resource.ID == "" {
		t.Fatalf("missing response ID: %v", err)
	}
	return resource.ID
}

func assertOpaqueInteractiveID(t *testing.T, id, aLegID, sessionID string) {
	t.Helper()
	payload, ok := strings.CutPrefix(id, "resp_aip_")
	if !ok {
		t.Fatalf("response ID is outside interactive namespace: %q", id)
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if strings.Contains(id, aLegID) || strings.Contains(id, sessionID) ||
		(err == nil && (strings.Contains(string(raw), aLegID) || strings.Contains(string(raw), sessionID))) {
		t.Fatalf("response ID exposes private lineage: %q", id)
	}
}
