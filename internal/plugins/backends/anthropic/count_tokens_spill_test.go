package anthropic

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestTokenCounterOrderedSpillMatchesLegacyPayload(t *testing.T) {
	t.Parallel()
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	text := strings.Repeat("tool output <é>\n", 1<<14)
	source, err := session.Store(strings.NewReader(text), int64(len(text)))
	if err != nil || source == nil {
		t.Fatalf("spill source present=%v: %v", source != nil, err)
	}
	blob, err := aipapi.NewContentBlob(source)
	if err != nil {
		t.Fatal(err)
	}
	ordered := textCall("question")
	ordered.Items = []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "question"}}},
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "toolu_1", Name: "read", Arguments: string(`{}`)}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "toolu_1", OutputBlob: blob}},
	}
	inline, err := aipapi.MaterializeBlobs(ordered)
	if err != nil {
		t.Fatal(err)
	}
	target := aipapi.LegacyProjectionTargetFromCaps(anthropicmessages.ModelCapabilities("claude-sonnet-5-5"), anthropicmessages.ReplaySupport())
	legacy, err := aipapi.AdaptCallForCandidate(inline, target)
	if err != nil {
		t.Fatal(err)
	}
	bodies := make(chan []byte, 3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read count request: %v", err)
			http.Error(w, "invalid", http.StatusBadRequest)
			return
		}
		bodies <- body
		_, _ = io.WriteString(w, `{"input_tokens":42}`)
	}))
	t.Cleanup(srv.Close)
	counter := NewTokenCounter(Config{BaseURL: srv.URL, APIKey: "test-key", HTTPClient: srv.Client()})
	for _, c := range []aipapi.Call{legacy, inline, ordered} {
		result, err := counter.CountCall(t.Context(), app.CountCallInput{Backend: ID, Model: "claude-sonnet-5-5", Call: c})
		if err != nil || result.InputTokens != 42 {
			t.Fatalf("count result=%d: %v", result.InputTokens, err)
		}
	}
	want := <-bodies
	if len(want) <= spill.Threshold {
		t.Fatalf("legacy count payload unexpectedly short: %d", len(want))
	}
	for _, got := range [][]byte{<-bodies, <-bodies} {
		var a, b any
		if err := json.Unmarshal(want, &a); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(got, &b); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("ordered count payload differs: legacy bytes=%d ordered bytes=%d", len(want), len(got))
		}
	}
}

func TestTokenCounterSpillMatchesInlinePayload(t *testing.T) {
	t.Parallel()
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	spilled := func(text string) aipapi.Part {
		t.Helper()
		src, err := session.Store(strings.NewReader(text), int64(len(text)))
		if err != nil || src == nil {
			t.Fatalf("spill source present=%v: %v", src != nil, err)
		}
		b, err := aipapi.NewContentBlob(src)
		if err != nil {
			t.Fatal(err)
		}
		return aipapi.Part{Kind: aipapi.PartText, TextBlob: b}
	}
	call := textCall("short")
	call.Instructions = []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{spilled(" \n" + strings.Repeat("system<é>\n", 1<<14) + " "), aipapi.TextPart("other instruction")}}}
	spillPart := spilled(strings.Repeat("user<é>\n", 1<<14))
	call.Items[0].Content = []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: spillPart.TextBlob}}
	inline, err := aipapi.MaterializeBlobs(call)
	if err != nil {
		t.Fatal(err)
	}
	bodies := make(chan map[string]any, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode count request: %v", err)
			http.Error(w, "invalid", http.StatusBadRequest)
			return
		}
		bodies <- body
		_, _ = io.WriteString(w, `{"input_tokens":42}`)
	}))
	t.Cleanup(srv.Close)
	counter := NewTokenCounter(Config{BaseURL: srv.URL, APIKey: "test-key", HTTPClient: srv.Client()})
	for _, c := range []aipapi.Call{inline, call} {
		result, err := counter.CountCall(t.Context(), app.CountCallInput{Backend: ID, Model: "claude-sonnet-5-5", Call: c})
		if err != nil || result.InputTokens != 42 {
			t.Fatalf("count result=%d: %v", result.InputTokens, err)
		}
	}
	want, got := <-bodies, <-bodies
	if !reflect.DeepEqual(got, want) {
		t.Fatal("spilled count payload differs from inline")
	}
	session.Close()
	if _, err := counter.CountCall(t.Context(), app.CountCallInput{Backend: ID, Model: "claude-sonnet-5-5", Call: call}); err == nil {
		t.Fatal("count accepted unreadable spilled content")
	}
	select {
	case <-bodies:
		t.Fatal("unreadable content reached the count endpoint")
	default:
	}
}
