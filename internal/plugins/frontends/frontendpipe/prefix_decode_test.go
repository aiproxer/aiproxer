package frontendpipe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

var historyTestKeys = []string{"model", "messages", "tools", "stream", "temperature"}

func captureHistoryTest(ctx context.Context, t *testing.T, body string, maxBytes int64) (*canonicalCapture, *historyCapture, *spill.Session, *decodeqos.Limiter) {
	t.Helper()
	ledger := spill.NewLedger()
	session := spill.NewSession(ledger, nil)
	t.Cleanup(session.Close)
	limiter := decodeqos.New(1, int64(len(body))*4+1024)
	retained := &retainedBody{limiter: limiter}
	t.Cleanup(retained.close)
	history := newHistoryCapture(ctx, retained, historyTestKeys)
	t.Cleanup(history.close)
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(body))
	captured, err := captureCanonical(ctx, httptest.NewRecorder(), request, maxBytes, session, nil, retained, history)
	if err != nil {
		t.Fatal(err)
	}
	return captured, history, session, limiter
}

func TestDecodeContext_HistoryLayoutRequiresLiveCompleteCapture(t *testing.T) {
	body := `{"messages":[{"role":"user","content":"original"}],"model":"backend:model"}`
	_, history, _, _ := captureHistoryTest(t.Context(), t, body, int64(len(body)))
	plain := DecodeContext{Body: []byte(body)}
	if span, items := plain.HistoryLayout(); span != (jsonshape.Span{}) || items != nil {
		t.Fatal("ordinary context invented scan authority")
	}
	ctx := plain
	ctx.history = history
	span, items := ctx.HistoryLayout()
	if len(items) != 1 || string(ctx.Body[span.Offset:span.Offset+span.Length]) != `[{"role":"user","content":"original"}]` || string(ctx.Body[items[0].Offset:items[0].Offset+items[0].Length]) != `{"role":"user","content":"original"}` {
		t.Fatal("captured layout lost original byte coordinates")
	}
	history.close()
	if span, items := ctx.HistoryLayout(); span != (jsonshape.Span{}) || items != nil {
		t.Fatal("closed capture remained an envelope receipt")
	}
}

func TestCaptureHistory_ReplayRefusalReleasesOptionalReservations(t *testing.T) {
	for _, tc := range []struct {
		name, messages string
		candidates     int
	}{
		{"inline history", `{"role":"user","content":"` + strings.Repeat("x", 40000) + `"},{"role":"user","content":"` + strings.Repeat("y", 40000) + `"}`, 0},
		{"spill candidate", `{"role":"user","content":"` + strings.Repeat("x", 106450) + `"}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"messages":[` + tc.messages + `],"model":"backend:model"}`
			budget := int64(len(body) + len(body)%spill.Threshold)
			limiter := decodeqos.New(1, budget)
			retained := &retainedBody{limiter: limiter}
			defer retained.close()
			session := spill.NewSession(spill.NewLedger(), nil)
			defer session.Close()
			history := newHistoryCapture(t.Context(), retained, historyTestKeys)
			defer history.close()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))
			fields := FragmentPaths([][]string{{"messages", "content"}}, nil)
			c, err := captureCanonical(t.Context(), httptest.NewRecorder(), req, int64(len(body)), session, fields, retained, history)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := c.historyView(t.Context()); !ok || len(c.blocks) == 0 || len(c.candidates) != tc.candidates {
				t.Fatal("fixture must reach optional replay with original spilled capture")
			}
			calls := 0
			_, _, handled, err := decodePrefixCaptured(t.Context(), session, c, retained, true, func(src *prefixDecodeSource) (*Decoded, error) {
				calls++
				_, loadErr := src.full(t.Context())
				if loadErr == nil {
					t.Fatal("full replay unexpectedly fit the exhausted budget")
				}
				return nil, loadErr
			})
			if err != nil || handled || calls != 1 || history.fallback != prefixreuse.DecodeBudget {
				t.Fatalf("replay refusal must be advisory: handled=%t calls=%d reason=%v err=%v", handled, calls, history.fallback, err)
			}
			_, _, err = decodeCaptured(t.Context(), session, c, retained, true, false, func(payload []byte) (*Decoded, error) {
				calls++
				if string(payload) != body {
					t.Fatal("fallback lost original capture")
				}
				return &Decoded{}, nil
			})
			if err != nil || calls != 2 {
				t.Fatalf("cold decode: calls=%d err=%v", calls, err)
			}
			retained.close()
			release, ok, err := limiter.TryRetain(t.Context(), budget)
			if err != nil || !ok {
				t.Fatalf("optional or cold capture leaked capacity: %v", err)
			}
			release()
		})
	}
}

func TestCaptureHistory_SpillCandidateReplayReleasesOnFailure(t *testing.T) {
	for _, failure := range []string{"decode", "cancel", "cold"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			body := `{"messages":[{"role":"user","content":"` + strings.Repeat("x", 106450) + `"}],"model":"backend:model"}`
			budget := int64(len(body)) * 4
			limiter := decodeqos.New(1, budget)
			retained := &retainedBody{limiter: limiter}
			defer retained.close()
			session := spill.NewSession(spill.NewLedger(), nil)
			defer session.Close()
			history := newHistoryCapture(ctx, retained, historyTestKeys)
			defer history.close()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", strings.NewReader(body))
			fields := FragmentPaths([][]string{{"messages", "content"}}, nil)
			c, err := captureCanonical(ctx, httptest.NewRecorder(), req, int64(len(body)), session, fields, retained, history)
			if err != nil {
				t.Fatal(err)
			}
			called := false
			wantErr := io.ErrUnexpectedEOF
			if failure == "cancel" {
				wantErr = context.Canceled
			}
			_, _, handled, err := decodePrefixCaptured(ctx, session, c, retained, true, func(src *prefixDecodeSource) (*Decoded, error) {
				called = true
				payload, loadErr := src.full(ctx)
				if loadErr != nil {
					t.Fatalf("spill candidate full replay: %v", loadErr)
				}
				view := src.stageView()
				if string(payload) != body || len(view.Spans) != 1 || len(c.candidates) != 1 {
					t.Fatal("spill candidate was not replayed from the exact original body")
				}
				if failure == "cold" {
					return nil, errPrefixCold
				}
				if failure == "cancel" {
					cancel()
				}
				return nil, wantErr
			})
			if failure == "cold" {
				if err != nil || handled {
					t.Fatalf("cold refusal committed optional replay: handled=%t err=%v", handled, err)
				}
				if raw, err := io.ReadAll(c.section(ctx, 0, c.size)); err != nil || string(raw) != body {
					t.Fatalf("cold refusal lost original backing: %v", err)
				}
			} else if !handled || !errors.Is(err, wantErr) {
				t.Fatalf("decode error changed: handled=%t err=%v", handled, err)
			}
			if !called {
				t.Fatal("spill candidate never reached exact replay decoder")
			}
			retained.close()
			release, ok, err := limiter.TryRetain(t.Context(), budget)
			if err != nil || !ok {
				t.Fatalf("failed optional replay leaked admission: %v", err)
			}
			release()
		})
	}
}

func TestCaptureHistory_ActiveRawTapKeepsExactFullReplay(t *testing.T) {
	body := `{"messages":[{"role":"user","content":"` + strings.Repeat("x", 106450) + `"}],"model":"backend:model"}`
	c, _, session, _ := captureHistoryTest(t.Context(), t, body, int64(len(body)))
	retained := &retainedBody{}
	defer retained.close()
	called := false
	_, payload, handled, err := decodePrefixCaptured(t.Context(), session, c, retained, false, func(src *prefixDecodeSource) (*Decoded, error) {
		called = true
		if src.project != nil || src.replay == nil || !src.replay.loaded {
			t.Fatal("active raw tap did not retain the eager exact replay")
		}
		return &Decoded{}, nil
	})
	if err != nil || !handled || !called || string(payload) != body {
		t.Fatalf("active raw tap lost the exact body: handled=%t called=%t err=%v", handled, called, err)
	}
}

func TestCaptureHistory_ClosedSpillSourceFallsBackWithoutLeaking(t *testing.T) {
	body := `{"messages":[{"role":"user","content":"` + strings.Repeat("x", 106450) + `"}],"model":"backend:model"}`
	limiter := decodeqos.New(1, int64(len(body))*4+1024)
	retained := &retainedBody{limiter: limiter}
	defer retained.close()
	session := spill.NewSession(spill.NewLedger(), nil)
	defer session.Close()
	history := newHistoryCapture(t.Context(), retained, historyTestKeys)
	defer history.close()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))
	c, err := captureCanonical(t.Context(), httptest.NewRecorder(), request, int64(len(body)), session, nil, retained, history)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.blocks) == 0 || !c.history.complete {
		t.Fatal("fixture did not exercise a complete spilled capture")
	}
	session.Close()
	called := false
	_, _, handled, err := decodePrefixCaptured(t.Context(), session, c, retained, true, func(src *prefixDecodeSource) (*Decoded, error) {
		called = true
		var probe [1]byte
		if _, readErr := src.view.Source.ReadAt(probe[:], 0); readErr == nil {
			t.Fatal("closed spill source returned history bytes")
		}
		_, loadErr := src.full(t.Context())
		if loadErr == nil {
			t.Fatal("closed spill source materialized a replay")
		}
		return nil, loadErr
	})
	if err != nil || handled || !called || c.history.fallback != prefixreuse.DecodeUnverifiable {
		t.Fatalf("closed spill source was not advisory: handled=%t called=%t reason=%v err=%v", handled, called, c.history.fallback, err)
	}
	retained.close()
	release, ok, err := limiter.TryRetain(t.Context(), limiter.ByteLimit())
	if err != nil || !ok {
		t.Fatalf("closed spill source leaked admission: %v", err)
	}
	release()
}

func TestCaptureHistory_CompleteOriginalItemsAndTrailingOuterFields(t *testing.T) {
	// Span observation is syntax-only; even omitted/unsupported source items must
	// retain complete coverage for the codec's later full-decode decision.
	items := []string{`{"role":"user","content":"first","nested":{"messages":[1]}}`, `{"role":"assistant"}`, `[1,{"nested":2}]`, `null`, `"scalar"`}
	body := `{"messages":[` + strings.Join(items, ", \n") + `],"tools":[{"messages":[3]}],"model":"backend:model","stream":false}`
	c, h, _, _ := captureHistoryTest(t.Context(), t, body, int64(len(body)))
	view, ok := c.historyView(t.Context())
	if !ok || len(view.Spans) != len(items) || !view.Present {
		t.Fatalf("missing full source coverage: %+v ok=%t scan=%v", view, ok, c.scanErr)
	}
	for i, span := range view.Spans {
		raw := make([]byte, span.Length)
		if _, err := view.Source.ReadAt(raw, span.Offset); err != nil || string(raw) != items[i] {
			t.Fatalf("item %d=%q want %q err=%v", i, raw, items[i], err)
		}
	}
	model := h.outer[0].span
	if got := body[model.Offset : model.Offset+model.Length]; got != `"backend:model"` {
		t.Fatalf("trailing model span=%q", got)
	}
	messages := h.outer[1].span
	if got := body[messages.Offset : messages.Offset+messages.Length]; !strings.HasPrefix(got, "[") || !strings.HasSuffix(got, "]") {
		t.Fatalf("incomplete outer history=%q", got)
	}
}

func TestCaptureHistory_UnsupportedEnvelopeNeverBypassesOriginalScan(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		scanError  bool
	}{
		{"unknown", `{"model":"m","messages":[{}],"unknown":1}`, false},
		{"duplicate", `{"model":"m","messages":[{}],"model":"other"}`, false},
		{"escaped duplicate", `{"model":"m","messages":[{}],"\u006dodel":"m"}`, false},
		{"ambiguous case", `{"Model":"m","messages":[{}]}`, false},
		{"duplicate messages", `{"model":"m","messages":[{}],"messages":[]}`, false},
		{"nonarray", `{"model":"m","messages":{}}`, false},
		{"missing model", `{"messages":[{}]}`, false},
		{"missing messages", `{"model":"m"}`, false},
		{"null model", `{"model":null,"messages":[{}]}`, false},
		{"malformed suffix", `{"model":"m","messages":[{}],}`, true},
		{"trailing document", `{"model":"m","messages":[{}]} {}`, true},
		{"depth limit", `{"model":"m","messages":[` + strings.Repeat("[", 200) + `0` + strings.Repeat("]", 200) + `]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _, _ := captureHistoryTest(t.Context(), t, tc.body, int64(len(tc.body)))
			if _, ok := c.historyView(t.Context()); ok {
				t.Fatal("unsupported/malformed outer envelope exposed reusable spans")
			}
			if (c.scanErr != nil) != tc.scanError {
				t.Fatalf("original scanner error changed: %v", c.scanErr)
			}
			if got, err := io.ReadAll(c.section(t.Context(), 0, c.size)); err != nil || string(got) != tc.body {
				t.Fatalf("cold capture lost original body: %q err=%v", got, err)
			}
		})
	}
}

func TestCaptureHistory_SpilledByteVerificationHasNoAcceptanceAndBorrowedOwnership(t *testing.T) {
	var accepted int
	ctx := httpcontract.WithIngressAcceptance(t.Context(), func(usagelimit.IngressAcceptance) { accepted++ })
	text := strings.Repeat("x", 2*spill.Threshold)
	first := `{"role":"user","content":"` + text + `"}`
	body := `{"messages":[` + first + `],"model":"backend:first","temperature":0.1}`
	c, _, _, _ := captureHistoryTest(ctx, t, body, int64(len(body)))
	if len(c.blocks) == 0 {
		t.Fatal("fixture did not exercise original request spill")
	}
	view, ok := c.historyView(ctx)
	if !ok {
		t.Fatal("valid spilled capture unavailable")
	}
	budget, err := prefixreuse.NewBudget(8<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	scope := prefixreuse.Scope{Key: "trusted/current/scope", ALegID: "leg"}
	request := prefixreuse.RequestID{1}
	input := prefixreuse.ProbeInput{Request: request}
	store, err := prefixreuse.NewStore(budget, prefixreuse.Config{Generation: 1, Bytes: 8 << 20, Entries: 8, IdleTTL: time.Minute},
		func(_ context.Context, in prefixreuse.ProbeInput) (prefixreuse.ScopeProof, bool) {
			return prefixreuse.ScopeProof{Request: in.Request, Generation: 1, Scope: scope}, true
		},
		func(_ context.Context, b prefixreuse.CandidateBinding) (prefixreuse.TurnReceipt, bool) {
			return prefixreuse.TurnReceipt{Binding: b, Scope: scope}, true
		},
		func(context.Context, prefixreuse.Scope) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if !store.Start(ctx) {
		t.Fatal("start refused")
	}
	item := prefixreuse.DecodedItem{SourceIndex: 0, Outcome: prefixreuse.DecodedMessage, Message: aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(text)}}}
	candidate, ok := store.StageDecoded(ctx, input, view, []prefixreuse.DecodedItem{item})
	if !ok {
		t.Fatal("owned heap value from request-spilled capture refused")
	}
	defer candidate.Discard()
	if !store.Publish(ctx, candidate) {
		t.Fatal("publish refused")
	}
	currentBody := `{"messages":[` + first + `,{"role":"user","content":"new"}],"model":"backend:current","temperature":0.9}`
	current, _, currentSession, _ := captureHistoryTest(ctx, t, currentBody, int64(len(currentBody)))
	currentView, ok := current.historyView(ctx)
	if !ok {
		t.Fatal("current capture unavailable")
	}
	lease, ok := store.Acquire(ctx, input)
	if !ok {
		t.Fatal("acquire refused")
	}
	defer lease.Release()
	got, err := lease.Verify(ctx, input, currentView)
	if err != nil || len(got.Items) != 1 || got.SourceCount != 2 || !reflect.DeepEqual(got.Items[0], item) {
		t.Fatalf("spilled prefix=%+v err=%v", got, err)
	}
	if m := current.requestModel(ctx); !m.ok || m.value != "backend:current" {
		t.Fatalf("cached outer control leaked: %+v", m)
	}
	// Store operations cannot close the borrowed request-spill owner.
	if raw, err := io.ReadAll(current.section(ctx, 0, current.size)); err != nil || string(raw) != currentBody {
		t.Fatalf("borrowed spill changed: size=%d err=%v", len(raw), err)
	}
	currentSession.Close()
	if result, err := lease.Verify(ctx, input, currentView); err == nil || len(result.Items) != 0 {
		t.Fatal("closed current capture returned partial retained prefix")
	}
	if accepted != 0 {
		t.Fatalf("capture/seed/hit signalled ingress acceptance %d times", accepted)
	}
	// Current copies survive cache retirement and request-spill cleanup.
	store.Close()
	lease.Release()
	if got.Items[0].Message.Parts[0].Text != text || budget.Stats() != (prefixreuse.BudgetStats{}) {
		t.Fatal("current copy escaped retained ownership or pinned accounting leaked")
	}
}

func TestCaptureHistory_SpanAdmissionRefusalKeepsColdCaptureAndReleasesCapacity(t *testing.T) {
	body := `{"messages":[{},{},{},{},{},{},{},{},{}],"model":"m"}`
	limiter := decodeqos.New(1, int64(len(body)))
	retained := &retainedBody{limiter: limiter}
	h := newHistoryCapture(t.Context(), retained, historyTestKeys)
	defer h.close()
	defer retained.close()
	// The optional span metadata does not fit, but the original body does.
	session := spill.NewSession(spill.NewLedger(), nil)
	defer session.Close()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewBufferString(body))
	c, err := captureCanonical(t.Context(), httptest.NewRecorder(), req, int64(len(body)), session, nil, retained, h)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.historyView(t.Context()); ok {
		t.Fatal("uncharged span metadata exposed")
	}
	retained.close()
	h.close()
	release, ok, err := limiter.TryRetain(t.Context(), int64(len(body)))
	if err != nil || !ok {
		t.Fatalf("optional capture metadata leaked charge: %v", err)
	}
	release()
}

func TestCaptureHistory_MetadataNeverRejectsOtherwiseAdmissibleColdBody(t *testing.T) {
	body := `{"messages":[{"content":"` + strings.Repeat("x", 300) + `"}],"model":"m"}`
	limiter := decodeqos.New(1, int64(len(body)))
	retained := &retainedBody{limiter: limiter}
	defer retained.close()
	h := newHistoryCapture(t.Context(), retained, historyTestKeys)
	defer h.close()
	session := spill.NewSession(spill.NewLedger(), nil)
	defer session.Close()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))
	c, err := captureCanonical(t.Context(), httptest.NewRecorder(), req, int64(len(body)), session, nil, retained, h)
	if err != nil {
		t.Fatalf("optional span metadata rejected an otherwise admissible body: %v", err)
	}
	if _, ok := c.historyView(t.Context()); ok {
		t.Fatal("span metadata exceeded ordinary body admission")
	}
	if raw, err := io.ReadAll(c.section(t.Context(), 0, c.size)); err != nil || string(raw) != body {
		t.Fatalf("cold capture lost bytes after span refusal: %q err=%v", raw, err)
	}
}

func TestCaptureHistory_EmptyArrayPresenceAndChunkBoundarySpans(t *testing.T) {
	body := `{"messages":[],"model":"m"}`
	c, _, _, _ := captureHistoryTest(t.Context(), t, body, int64(len(body)))
	view, ok := c.historyView(t.Context())
	if !ok || !view.Present || len(view.Spans) != 0 {
		t.Fatal("empty-array presence conflated with missing history")
	}
	// Feed the existing scanner byte by byte, including escaped outer keys and
	// nested containers, to pin complete event spans independently of read chunks.
	raw := `{"messages":[{"x":[1,2]},null],"\u006dodel":"m"}`
	h := newHistoryCapture(t.Context(), &retainedBody{}, historyTestKeys)
	defer h.close()
	scanner := jsonshape.NewPreflightScanner(t.Context(), jsonshape.Limits{}, jsonshape.WithEventHandler(jsonshape.EventHandlerFunc(func(ev jsonshape.Event) error { h.onEvent(t.Context(), ev); return nil })))
	for i := range raw {
		if err := scanner.Feed([]byte(raw[i : i+1])); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := scanner.Finish(); err != nil {
		t.Fatal(err)
	}
	if !h.supported || len(h.items) != 2 || raw[h.items[0].Offset:h.items[0].Offset+h.items[0].Length] != `{"x":[1,2]}` || raw[h.items[1].Offset:h.items[1].Offset+h.items[1].Length] != `null` {
		t.Fatalf("chunk-boundary span mismatch: %+v", h.items)
	}
}

func TestCaptureHistory_ReplayViewAvoidsSpillReadAmplification(t *testing.T) {
	body := `{"messages":[{"role":"user","content":"` + strings.Repeat("x", 106450) + `"}],"model":"backend:model"}`
	c, _, session, limiter := captureHistoryTest(t.Context(), t, body, int64(len(body)))
	if len(c.blocks) == 0 {
		t.Fatal("fixture did not spill original capture")
	}
	retained := &retainedBody{limiter: limiter}
	defer retained.close()
	called := false
	_, _, handled, err := decodePrefixCaptured(t.Context(), session, c, retained, true, func(src *prefixDecodeSource) (*Decoded, error) {
		called = true
		payload, loadErr := src.full(t.Context())
		if loadErr != nil {
			t.Fatalf("exact replay unavailable: %v", loadErr)
		}
		view := src.stageView()
		var buf [4096]byte
		offset := int64(32 << 10)
		read := func() {
			n, err := view.Source.ReadAt(buf[:], offset)
			if err != nil || n != len(buf) || !bytes.Equal(buf[:], payload[int(offset):int(offset)+len(buf)]) {
				t.Fatalf("replay view lost exact original range: n=%d err=%v", n, err)
			}
		}
		read()
		if allocs := testing.AllocsPerRun(10, read); allocs != 0 {
			t.Fatalf("proof reads allocate/redecrypt despite an admitted exact replay: %g allocations/read", allocs)
		}
		return nil, errPrefixCold
	})
	if err != nil || handled || !called {
		t.Fatalf("advisory replay failed: called=%t handled=%t err=%v", called, handled, err)
	}
}
