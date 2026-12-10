package frontendpipe

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
)

func TestCaptureHistory_InputFieldSpans(t *testing.T) {
	body := `{"model":"backend:model","input":[{"role":"user","content":"first"},{"type":"function_call","call_id":"c1"}],` +
		`"tools":[{"type":"function","name":"lookup"}],` +
		`"metadata":{"k":"v"},"previous_response_id":null,"stream":false}`
	limiter := decodeqos.New(1, int64(len(body))*4+1024)
	retained := &retainedBody{limiter: limiter}
	defer retained.close()
	session := spill.NewSession(spill.NewLedger(), nil)
	defer session.Close()
	history := newHistoryCaptureField(t.Context(), retained, []string{"model", "input", "tools", "metadata", "previous_response_id", "stream"}, "input")
	defer history.close()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))
	c, err := captureCanonical(t.Context(), httptest.NewRecorder(), req, int64(len(body)), session, nil, retained, history)
	if err != nil {
		t.Fatal(err)
	}
	view, ok := c.historyView(t.Context())
	if !ok || len(view.Spans) != 2 {
		t.Fatalf("input history view missing: ok=%t spans=%d scan=%v", ok, len(view.Spans), c.scanErr)
	}
	wantItems := []string{`{"role":"user","content":"first"}`, `{"type":"function_call","call_id":"c1"}`}
	for i, span := range view.Spans {
		raw := make([]byte, span.Length)
		if _, err := view.Source.ReadAt(raw, span.Offset); err != nil || string(raw) != wantItems[i] {
			t.Fatalf("item %d=%q want %q err=%v", i, raw, wantItems[i], err)
		}
	}
	dctx := DecodeContext{Body: []byte(body), history: history}
	span, items := dctx.HistoryLayout()
	if len(items) != 2 || string(body[span.Offset : span.Offset+span.Length])[:1] != "[" {
		t.Fatalf("HistoryLayout did not return input array: items=%d span=%+v", len(items), span)
	}
	// A string input is not history: the capture must decline.
	const stringBody = `{"model":"backend:model","input":"hello"}`
	history2 := newHistoryCaptureField(t.Context(), retained, []string{"model", "input"}, "input")
	defer history2.close()
	req2 := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(stringBody))
	c2, err := captureCanonical(t.Context(), httptest.NewRecorder(), req2, int64(len(stringBody)), session, nil, retained, history2)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c2.historyView(t.Context()); ok {
		t.Fatal("string input exposed a history view")
	}
}
