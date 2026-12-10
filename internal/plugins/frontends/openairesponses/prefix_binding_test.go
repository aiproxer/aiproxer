package openairesponses_test

import (
	"context"
	"crypto/sha256"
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
)

// bindingExec resolves every message text and digest from the executed call,
// optionally after a pre-read hook drops the cache, proving execution reads
// only independent current-request sources.
type bindingExec struct {
	host    *prefixResponsesHost
	preRead func()
	mu      sync.Mutex
	texts   [][]string
	digests [][16][32]byte
	blobs   [][]bool
}

func (e *bindingExec) Execute(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	if e.preRead != nil {
		e.preRead()
	}
	texts := resolveItemTexts(call.Items)
	var digests [16][32]byte
	var blobs []bool
	i := 0
	for _, item := range call.Items {
		if item.Kind != aipapi.ItemKindMessage {
			continue
		}
		for _, part := range item.Content {
			if i < len(digests) {
				digests[i] = part.TextSHA256()
			}
			blobs = append(blobs, part.TextBlob != nil)
			i++
		}
	}
	e.mu.Lock()
	e.texts = append(e.texts, texts)
	e.digests = append(e.digests, digests)
	e.blobs = append(e.blobs, blobs)
	e.mu.Unlock()
	if e.host != nil {
		e.host.open(ctx, call)
	}
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "answer"},
		{Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"},
	}), nil
}

func (e *bindingExec) CancelALeg(context.Context, aipapi.ALegCancelRequest) error { return nil }
func (e *bindingExec) WallClock() func() time.Time                                { return nil }

type prefixBindingFixture struct {
	handler *front.Handler
	host    *prefixResponsesHost
	exec    *bindingExec
	store   *prefixreuse.Store
}

func newPrefixBindingFixture(t *testing.T) *prefixBindingFixture {
	t.Helper()
	budget, err := prefixreuse.NewBudgetWithRetained(32<<20, 32<<20, 16)
	if err != nil {
		t.Fatal(err)
	}
	host := newPrefixResponsesHost()
	store, err := prefixreuse.NewStore(budget, prefixreuse.Config{
		Generation: 1, Bytes: 32 << 20, Entries: 16, IdleTTL: time.Minute,
		RetainedLedger: spill.NewLedger(),
	}, host.probe, host.confirm, host.alive)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if !store.Start(t.Context()) {
		t.Fatal("store start refused")
	}
	exec := &bindingExec{host: host}
	handler := &front.Handler{
		Exec:                 exec,
		PrefixReuse:          httpcontract.PrefixReuseMount{PrefixReuse: httpcontract.PrefixReuse{Store: store, Bind: host.bind}, Instance: "responses-instance"},
		DefaultRouteSelector: "stub:gpt-4o-mini",
	}
	return &prefixBindingFixture{handler: handler, host: host, exec: exec, store: store}
}

func (f *prefixBindingFixture) post(t *testing.T, body string, carriers http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(frontendpipe.WithCanonicalSpillLedger(t.Context(), spill.NewLedger()), http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if carriers != nil {
		req.Header.Set(sessionwire.HeaderAuthoritativeSessionID, carriers.Get(sessionwire.HeaderAuthoritativeSessionID))
		req.Header.Set(sessionwire.HeaderResumeToken, carriers.Get(sessionwire.HeaderResumeToken))
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func (f *prefixBindingFixture) turn(i int) (texts []string, digests [16][32]byte, blobs []bool) {
	f.exec.mu.Lock()
	defer f.exec.mu.Unlock()
	return f.exec.texts[i], f.exec.digests[i], f.exec.blobs[i]
}

// A spilled resumed turn must execute its large prefix payload from the
// current request's own backing: closing the whole cache (retained groups
// included) before execution reads changes neither bytes nor digests.
func TestPrefixResponsesBinding_CacheCloseBeforeExecutionReadsKeepsParity(t *testing.T) {
	f := newPrefixBindingFixture(t)
	big := strings.Repeat("x", 100<<10)
	seed := `{"model":"gpt-4o-mini","input":[{"role":"user","content":"` + big + `"}],"stream":false}`
	resume := `{"model":"gpt-4o-mini","input":[{"role":"user","content":"` + big + `"},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}],"stream":false}`

	one := f.post(t, seed, nil)
	if one.Code != http.StatusOK {
		t.Fatalf("seed status=%d body=%.200s", one.Code, one.Body.String())
	}
	f.exec.preRead = f.store.Close
	two := f.post(t, resume, carriersOf(t, one))
	if two.Code != http.StatusOK {
		t.Fatalf("resume status=%d body=%.200s", two.Code, two.Body.String())
	}
	if got := f.store.Stats(); got.VerifiedResumes != 1 || got.VerifiedItems != 1 {
		t.Fatalf("spilled turn2 did not resume: %+v", got)
	}
	texts, digests, blobs := f.turn(1)
	if len(texts) != 3 || texts[0] != big || texts[2] != "next" {
		t.Fatalf("execution lost history after cache close: parts=%d firstlen=%d", len(texts), len(texts[0]))
	}
	if digests[0] != sha256.Sum256([]byte(big)) {
		t.Fatal("resumed digest differs from current-request bytes digest")
	}
	if len(blobs) == 0 || !blobs[0] {
		t.Fatal("large resumed payload was not bound to a current-request blob source")
	}
}

// An escaped (non-verbatim) large payload cannot use a borrowed range; the
// resumed decode reconstructs it through current-request storage and must
// match cold decode byte-for-byte and digest-for-digest.
func TestPrefixResponsesBinding_EscapedLargePayloadResumedEqualsCold(t *testing.T) {
	f := newPrefixBindingFixture(t)
	wire := strings.Repeat(`\u00e9x`, 40_000)
	decoded := strings.Repeat("éx", 40_000)
	seed := `{"model":"gpt-4o-mini","input":[{"role":"user","content":"` + wire + `"}],"stream":false}`
	resume := `{"model":"gpt-4o-mini","input":[{"role":"user","content":"` + wire + `"},{"role":"user","content":"next"}],"stream":false}`

	one := f.post(t, seed, nil)
	if one.Code != http.StatusOK {
		t.Fatalf("seed status=%d body=%.200s", one.Code, one.Body.String())
	}
	two := f.post(t, resume, carriersOf(t, one))
	if two.Code != http.StatusOK {
		t.Fatalf("resumed status=%d body=%.200s", two.Code, two.Body.String())
	}
	three := f.post(t, resume, nil)
	if three.Code != http.StatusOK {
		t.Fatalf("cold status=%d body=%.200s", three.Code, three.Body.String())
	}

	resTexts, resDigests, _ := f.turn(1)
	coldTexts, coldDigests, _ := f.turn(2)
	if len(resTexts) != 2 || resTexts[0] != decoded || resTexts[1] != "next" {
		t.Fatalf("resumed escaped payload mismatch: parts=%d firstlen=%d", len(resTexts), len(resTexts[0]))
	}
	if len(coldTexts) != 2 || coldTexts[0] != decoded || coldTexts[1] != "next" {
		t.Fatalf("cold escaped payload mismatch: parts=%d firstlen=%d", len(coldTexts), len(coldTexts[0]))
	}
	if resDigests != coldDigests || resDigests[0] != sha256.Sum256([]byte(decoded)) {
		t.Fatal("resumed and cold escaped-payload digests diverge")
	}
	if got := f.store.Stats(); got.VerifiedResumes != 1 {
		t.Fatalf("expected exactly one verified resume: %+v", got)
	}
}
