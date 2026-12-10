package openairesponses_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	front "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

// prefixResponsesHost emulates the runtimebundle host contract:
// Bind creates per-request wire state, the probe requires a presented
// resume token matching an issued session, and confirm requires the
// execution to have opened/resumed that session (prefixReuseObserve).
type prefixResponsesSession struct {
	id, token, aleg string
}

type prefixResponsesWire struct {
	frontend, operation, selector string
	client                        aipapi.SessionRef
	issued                        *prefixResponsesSession
}

type prefixResponsesWireKey struct{}

type prefixResponsesHost struct {
	mu       sync.Mutex
	seq      int
	byToken  map[string]*prefixResponsesSession
	bindOps  []string
	bindCall int
}

func newPrefixResponsesHost() *prefixResponsesHost {
	return &prefixResponsesHost{byToken: make(map[string]*prefixResponsesSession)}
}

func (h *prefixResponsesHost) scopeKey(w *prefixResponsesWire, rec *prefixResponsesSession) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s", w.frontend, w.operation, w.selector, rec.id, rec.aleg)
}

func (h *prefixResponsesHost) bind(ctx context.Context, frontend, operation string, session aipapi.SessionRef, selector string) (context.Context, prefixreuse.ProbeInput, bool) {
	h.mu.Lock()
	h.bindCall++
	h.bindOps = append(h.bindOps, operation)
	h.mu.Unlock()
	wire := &prefixResponsesWire{frontend: frontend, operation: operation, selector: selector, client: session}
	var id prefixreuse.RequestID
	if _, err := rand.Read(id[:]); err != nil {
		return ctx, prefixreuse.ProbeInput{}, false
	}
	return context.WithValue(ctx, prefixResponsesWireKey{}, wire), prefixreuse.ProbeInput{Request: id}, true
}

func (h *prefixResponsesHost) wire(ctx context.Context) *prefixResponsesWire {
	w, _ := ctx.Value(prefixResponsesWireKey{}).(*prefixResponsesWire)
	return w
}

func (h *prefixResponsesHost) probe(ctx context.Context, in prefixreuse.ProbeInput) (prefixreuse.ScopeProof, bool) {
	w := h.wire(ctx)
	if w == nil || strings.TrimSpace(w.client.ResumeToken) == "" {
		return prefixreuse.ScopeProof{}, false
	}
	h.mu.Lock()
	rec, ok := h.byToken[w.client.ResumeToken]
	h.mu.Unlock()
	if !ok || (w.client.AuthoritativeSessionID != "" && w.client.AuthoritativeSessionID != rec.id) {
		return prefixreuse.ScopeProof{}, false
	}
	return prefixreuse.ScopeProof{
		Request:    in.Request,
		Generation: 1,
		Scope:      prefixreuse.Scope{Key: h.scopeKey(w, rec), ALegID: rec.aleg},
	}, true
}

func (h *prefixResponsesHost) confirm(ctx context.Context, b prefixreuse.CandidateBinding) (prefixreuse.TurnReceipt, bool) {
	w := h.wire(ctx)
	if w == nil || w.issued == nil {
		return prefixreuse.TurnReceipt{}, false
	}
	return prefixreuse.TurnReceipt{
		Binding: b,
		Scope:   prefixreuse.Scope{Key: h.scopeKey(w, w.issued), ALegID: w.issued.aleg},
	}, true
}

func (h *prefixResponsesHost) alive(_ context.Context, s prefixreuse.Scope) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, rec := range h.byToken {
		if s.ALegID == rec.aleg {
			return true
		}
	}
	return false
}

// open mimics secure-session begin: resume when the presented token is
// known, otherwise issue a fresh session onto the call.
func (h *prefixResponsesHost) open(ctx context.Context, call *aipapi.Call) {
	w := h.wire(ctx)
	if w == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if rec, ok := h.byToken[call.Session.ResumeToken]; ok && call.Session.ResumeToken != "" {
		w.issued = rec
	} else {
		h.seq++
		rec = &prefixResponsesSession{
			id:    fmt.Sprintf("sess-%d", h.seq),
			token: fmt.Sprintf("tok-%d", h.seq),
			aleg:  fmt.Sprintf("leg-%d", h.seq),
		}
		h.byToken[rec.token] = rec
		w.issued = rec
	}
	call.Session.AuthoritativeSessionID = w.issued.id
	call.Session.ResumeToken = w.issued.token
	call.Session.ALegID = w.issued.aleg
}

type prefixResponsesExec struct {
	host   *prefixResponsesHost
	mu     sync.Mutex
	calls  []aipapi.Call
	texts  [][]string
	err    error
	events []aipapi.Event
	onOpen func(ctx context.Context, call *aipapi.Call)
}

func (e *prefixResponsesExec) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	e.mu.Lock()
	e.calls = append(e.calls, *call)
	e.texts = append(e.texts, resolveItemTexts(call.Items))
	e.mu.Unlock()
	if e.host != nil {
		e.host.open(ctx, call)
	}
	if e.onOpen != nil {
		e.onOpen(ctx, call)
	}
	if e.err != nil {
		return nil, e.err
	}
	events := e.events
	if events == nil {
		events = []aipapi.Event{
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventMessageStarted},
			{Kind: aipapi.EventTextDelta, Delta: "answer"},
			{Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"},
		}
	}
	return aipapi.NewFixedEventStream(events), nil
}

func (e *prefixResponsesExec) CancelALeg(context.Context, aipapi.ALegCancelRequest) error { return nil }

func (e *prefixResponsesExec) WallClock() func() time.Time { return nil }

func (e *prefixResponsesExec) lastCallItems(t *testing.T) []aipapi.Item {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.calls) == 0 {
		t.Fatal("executor never called")
	}
	return e.calls[len(e.calls)-1].Items
}

type prefixResponsesFixture struct {
	handler *front.Handler
	host    *prefixResponsesHost
	exec    *prefixResponsesExec
	store   *prefixreuse.Store
}

func newPrefixResponsesFixture(t *testing.T) *prefixResponsesFixture {
	t.Helper()
	budget, err := prefixreuse.NewBudget(1<<20, 16)
	if err != nil {
		t.Fatal(err)
	}
	host := newPrefixResponsesHost()
	store, err := prefixreuse.NewStore(budget, prefixreuse.Config{Generation: 1, Bytes: 1 << 20, Entries: 16, IdleTTL: time.Minute}, host.probe, host.confirm, host.alive)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if !store.Start(t.Context()) {
		t.Fatal("store start refused")
	}
	exec := &prefixResponsesExec{host: host}
	handler := &front.Handler{
		Exec:                 exec,
		PrefixReuse:          httpcontract.PrefixReuseMount{PrefixReuse: httpcontract.PrefixReuse{Store: store, Bind: host.bind}, Instance: "responses-instance"},
		DefaultRouteSelector: "stub:gpt-4o-mini",
	}
	return &prefixResponsesFixture{handler: handler, host: host, exec: exec, store: store}
}

func (f *prefixResponsesFixture) post(t *testing.T, body string, carriers http.Header) *httptest.ResponseRecorder {
	t.Helper()
	return f.postCtx(t.Context(), t, body, carriers)
}

func (f *prefixResponsesFixture) postCtx(ctx context.Context, t *testing.T, body string, carriers http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(frontendpipe.WithCanonicalSpillLedger(ctx, spill.NewLedger()), http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if carriers != nil {
		req.Header.Set(sessionwire.HeaderAuthoritativeSessionID, carriers.Get(sessionwire.HeaderAuthoritativeSessionID))
		req.Header.Set(sessionwire.HeaderResumeToken, carriers.Get(sessionwire.HeaderResumeToken))
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

const (
	prefixResponsesSeed   = `{"model":"gpt-4o-mini","input":[{"role":"user","content":"original"}],"stream":false}`
	prefixResponsesResume = `{"model":"gpt-4o-mini","input":[{"role":"user","content":"original"},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}],"stream":false}`
)

func carriersOf(t *testing.T, rec *httptest.ResponseRecorder) http.Header {
	t.Helper()
	if rec.Header().Get(sessionwire.HeaderAuthoritativeSessionID) == "" || rec.Header().Get(sessionwire.HeaderResumeToken) == "" {
		t.Fatalf("missing issued carriers: sid=%q headers=%v body=%s", rec.Header().Get(sessionwire.HeaderAuthoritativeSessionID), rec.Header(), rec.Body.String())
	}
	return rec.Header()
}

func (e *prefixResponsesExec) lastTexts(t *testing.T) []string {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.texts) == 0 {
		t.Fatal("executor never called")
	}
	return e.texts[len(e.texts)-1]
}

func resolveItemTexts(items []aipapi.Item) []string {
	var out []string
	for _, item := range items {
		if item.Kind == aipapi.ItemKindMessage {
			for _, part := range item.Content {
				text := part.Text
				if part.TextBlob != nil {
					if r, err := part.OpenText(); err == nil {
						b, _ := io.ReadAll(r)
						_ = r.Close()
						text = string(b)
					}
				}
				out = append(out, text)
			}
		}
	}
	return out
}

func TestPrefixResponsesHTTP_TurnSeedsAndSecondTurnHits(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint("stream=", stream), func(t *testing.T) {
			f := newPrefixResponsesFixture(t)
			seed := prefixResponsesSeed
			resume := prefixResponsesResume
			if stream {
				seed = strings.Replace(seed, `"stream":false`, `"stream":true`, 1)
				resume = strings.Replace(resume, `"stream":false`, `"stream":true`, 1)
			}
			one := f.post(t, seed, nil)
			if one.Code != http.StatusOK || !strings.Contains(one.Body.String(), "answer") {
				t.Fatalf("turn1 status=%d body=%s", one.Code, one.Body.String())
			}
			carriers := carriersOf(t, one)
			if got := f.store.Stats(); got.Entries != 1 || got.Hits != 0 || got.VerifiedResumes != 0 {
				t.Fatalf("turn1 did not seed exactly once: %+v", got)
			}
			two := f.post(t, resume, carriers)
			if two.Code != http.StatusOK || !strings.Contains(two.Body.String(), "answer") {
				t.Fatalf("turn2 status=%d body=%s", two.Code, two.Body.String())
			}
			if got := f.store.Stats(); got.Hits != 1 || got.VerifiedResumes != 1 || got.VerifiedItems != 1 || got.Entries != 1 {
				t.Fatalf("turn2 did not consume verified prefix: %+v drives bindOps=%v", got, f.host.bindOps)
			}
			if ops := f.host.bindOps; len(ops) != 2 || ops[0] != "responses" || ops[1] != "responses" {
				t.Fatalf("bind operations=%v want two responses binds", ops)
			}
			if texts := f.exec.lastTexts(t); len(texts) != 3 || texts[0] != "original" || texts[1] != "answer" || texts[2] != "next" {
				t.Fatalf("turn2 execution lost full history: %v", texts)
			}
		})
	}
}

func TestPrefixResponsesHTTP_FunctionCallPrefixHits(t *testing.T) {
	f := newPrefixResponsesFixture(t)
	const seed = `{"model":"gpt-4o-mini","input":[{"role":"user","content":"original"},{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":"result"}],"stream":false}`
	const resume = `{"model":"gpt-4o-mini","input":[{"role":"user","content":"original"},{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":"result"},{"role":"user","content":"next"}],"stream":false}`
	one := f.post(t, seed, nil)
	if one.Code != http.StatusOK {
		t.Fatalf("seed status=%d body=%s", one.Code, one.Body.String())
	}
	two := f.post(t, resume, carriersOf(t, one))
	if two.Code != http.StatusOK {
		t.Fatalf("resume status=%d body=%s", two.Code, two.Body.String())
	}
	if got := f.store.Stats(); got.VerifiedResumes != 1 || got.VerifiedItems != 3 {
		t.Fatalf("function-call prefix did not hit: %+v", got)
	}
	items := f.exec.lastCallItems(t)
	if len(items) != 4 || items[1].Kind != aipapi.ItemKindToolCall || items[2].Kind != aipapi.ItemKindToolResult {
		t.Fatalf("resumed execution lost tool items: %+v", items)
	}
}

func TestPrefixResponsesHTTP_EditedHistoryMissesCleanly(t *testing.T) {
	f := newPrefixResponsesFixture(t)
	one := f.post(t, prefixResponsesSeed, nil)
	carriers := carriersOf(t, one)
	const edited = `{"model":"gpt-4o-mini","input":[{"role":"user","content":"edited"},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}],"stream":false}`
	two := f.post(t, edited, carriers)
	if two.Code != http.StatusOK {
		t.Fatalf("edited status=%d body=%s", two.Code, two.Body.String())
	}
	if got := f.store.Stats(); got.VerifiedResumes != 0 || got.VerifiedItems != 0 || got.Hits != 1 {
		t.Fatalf("edited history must miss after lookup: %+v", got)
	}
	if texts := f.exec.lastTexts(t); len(texts) != 3 || texts[0] != "edited" {
		t.Fatalf("edited execution lost current history: %v", texts)
	}
}

func TestPrefixResponsesHTTP_CrossScopeNeverHits(t *testing.T) {
	f := newPrefixResponsesFixture(t)
	one := f.post(t, prefixResponsesSeed, nil)
	carriersA := carriersOf(t, one)
	const otherSeed = `{"model":"gpt-4o-mini","input":[{"role":"user","content":"someone-else"}],"stream":false}`
	other := f.post(t, otherSeed, nil)
	carriersOf(t, other)
	// Session A history presented under session B carriers.
	two := f.post(t, prefixResponsesResume, carriersB(t, f, other))
	if two.Code != http.StatusOK {
		t.Fatalf("cross-scope status=%d body=%s", two.Code, two.Body.String())
	}
	if got := f.store.Stats(); got.VerifiedResumes != 0 {
		t.Fatalf("cross-scope presentation hit another session's prefix: %+v", got)
	}
	// Bogus token: cold decode, fresh session, still no hit.
	bad := make(http.Header)
	bad.Set(sessionwire.HeaderAuthoritativeSessionID, carriersA.Get(sessionwire.HeaderAuthoritativeSessionID))
	bad.Set(sessionwire.HeaderResumeToken, "tok-bogus")
	three := f.post(t, prefixResponsesResume, bad)
	if three.Code != http.StatusOK {
		t.Fatalf("bogus-token status=%d body=%s", three.Code, three.Body.String())
	}
	if got := f.store.Stats(); got.VerifiedResumes != 0 {
		t.Fatalf("bogus token hit: %+v", got)
	}
}

func carriersB(t *testing.T, f *prefixResponsesFixture, rec *httptest.ResponseRecorder) http.Header {
	t.Helper()
	return carriersOf(t, rec)
}

func TestPrefixResponsesHTTP_SpilledHistoryHitsViaProjection(t *testing.T) {
	f := newPrefixResponsesFixture(t)
	big := strings.Repeat("x", 100<<10)
	seed := `{"model":"gpt-4o-mini","input":[{"role":"user","content":"` + big + `"}],"stream":false}`
	resume := `{"model":"gpt-4o-mini","input":[{"role":"user","content":"` + big + `"},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}],"stream":false}`
	one := f.post(t, seed, nil)
	if one.Code != http.StatusOK {
		t.Fatalf("seed status=%d body=%.200s", one.Code, one.Body.String())
	}
	if got := f.store.Stats(); got.Entries != 1 {
		t.Fatalf("spilled turn1 did not seed: %+v", got)
	}
	two := f.post(t, resume, carriersOf(t, one))
	if two.Code != http.StatusOK {
		t.Fatalf("resume status=%d body=%.200s", two.Code, two.Body.String())
	}
	if got := f.store.Stats(); got.Hits != 1 || got.VerifiedResumes != 1 || got.VerifiedItems != 1 {
		t.Fatalf("spilled turn2 did not hit via projection: %+v", got)
	}
	texts := f.exec.lastTexts(t)
	if len(texts) != 3 || texts[0] != big || texts[2] != "next" {
		t.Fatalf("projected execution lost history: lens=%v", func() []int {
			ls := make([]int, len(texts))
			for i, s := range texts {
				ls[i] = len(s)
			}
			return ls
		}())
	}
}

func TestPrefixResponsesHTTP_FailedAndCancelledStreamsNeverPublish(t *testing.T) {
	t.Run("exec error", func(t *testing.T) {
		f := newPrefixResponsesFixture(t)
		f.exec.err = errors.New("upstream unavailable")
		rec := f.post(t, prefixResponsesSeed, nil)
		if rec.Code == http.StatusOK {
			t.Fatalf("exec error returned 200: %s", rec.Body.String())
		}
		if got := f.store.Stats(); got.Entries != 0 {
			t.Fatalf("exec error published: %+v", got)
		}
	})
	t.Run("stream error", func(t *testing.T) {
		f := newPrefixResponsesFixture(t)
		f.exec.events = []aipapi.Event{
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventMessageStarted},
			{Kind: aipapi.EventTextDelta, Delta: "answer"},
			{Kind: aipapi.EventError, ErrorCode: "upstream_error", ErrorMessage: "mid-stream failure"},
		}
		rec := f.post(t, strings.Replace(prefixResponsesSeed, `"stream":false`, `"stream":true`, 1), nil)
		if got := f.store.Stats(); got.Entries != 0 {
			t.Fatalf("failed stream published: %+v status=%d body=%s", got, rec.Code, rec.Body.String())
		}
	})
	t.Run("cancelled context", func(t *testing.T) {
		f := newPrefixResponsesFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.exec.onOpen = func(context.Context, *aipapi.Call) { cancel() }
		rec := f.postCtx(ctx, t, prefixResponsesSeed, nil)
		if got := f.store.Stats(); got.Entries != 0 {
			t.Fatalf("cancelled turn published: %+v status=%d body=%s", got, rec.Code, rec.Body.String())
		}
	})
}

func TestPrefixResponsesHTTP_ContinuationDeclinesBeforeBind(t *testing.T) {
	f := newPrefixResponsesFixture(t)
	f.handler.ContinuationStore = aipcont.NewMemoryStore()
	// The handler spec is built lazily on first serve; ContinuationStore is
	// read per-request in Decode, so setting it before any serve is safe.
	one := f.post(t, prefixResponsesSeed, nil)
	if one.Code != http.StatusOK {
		t.Fatalf("seed status=%d body=%s", one.Code, one.Body.String())
	}
	binds := f.host.bindCall
	const continuation = `{"model":"gpt-4o-mini","previous_response_id":"resp_unknown","input":[{"role":"user","content":"original"},{"role":"user","content":"next"}],"stream":false}`
	rec := f.post(t, continuation, carriersOf(t, one))
	if f.host.bindCall != binds {
		t.Fatalf("continuation-only request entered prefix binding: binds=%d want=%d status=%d", f.host.bindCall, binds, rec.Code)
	}
	if got := f.store.Stats(); got.VerifiedResumes != 0 {
		t.Fatalf("continuation consumed prefix: %+v", got)
	}
}

type prefixResponsesNativeSeam struct{ calls int }

func (s *prefixResponsesNativeSeam) ServeNativeResponses(_ context.Context, w http.ResponseWriter, _ *http.Request, _ aipsdk.NativeResponsesSeamRequest) bool {
	s.calls++
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"id":"resp_native"}`))
	return true
}

func TestPrefixResponsesHTTP_NativeDelegateUntouched(t *testing.T) {
	f := newPrefixResponsesFixture(t)
	seam := &prefixResponsesNativeSeam{}
	f.handler.NativeResponsesSeam = seam
	const background = `{"model":"gpt-4o-mini","background":true,"input":[{"role":"user","content":"original"}],"stream":false}`
	rec := f.post(t, background, nil)
	if seam.calls != 1 || rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "resp_native") {
		t.Fatalf("native seam not served: calls=%d status=%d body=%s", seam.calls, rec.Code, rec.Body.String())
	}
	if f.host.bindCall != 0 {
		t.Fatalf("native delegate entered prefix binding: binds=%d", f.host.bindCall)
	}
	if got := f.store.Stats(); got.Entries != 0 || got.Hits != 0 {
		t.Fatalf("native delegate touched prefix store: %+v", got)
	}
}
