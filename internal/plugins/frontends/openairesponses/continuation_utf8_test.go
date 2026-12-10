package openairesponses

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func TestContinuation_RejectsInvalidUTF8OutputArgumentText(t *testing.T) {
	store := aipcont.NewMemoryStore()
	owner := aipcont.Scope{TenantID: "tenant", PrincipalID: "review"}
	id, err := store.Reserve(t.Context(), owner, aipcont.StoragePolicy{})
	if err != nil {
		t.Fatal(err)
	}
	turn := continuationTurn{store: store, record: aipcont.ContinuationRecord{ID: id, Scope: owner}}
	out := []any{map[string]any{"type": "function_call", "call_id": "c", "name": "f", "arguments": string([]byte{0xff})}}
	if err := turn.finish(t.Context(), EncodeOptions{}, out, "completed"); err == nil {
		t.Fatal("invalid output argument text must be rejected before the first JSON marshal")
	}
}

func TestWriteNonStream_RejectsInvalidOutputStreamArgumentText(t *testing.T) {
	events := []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "c", ToolName: "f"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c", Delta: string([]byte{0xff})},
		{Kind: aipapi.EventResponseFinished},
	}
	w := httptest.NewRecorder()
	if err := WriteNonStreamJSON(t.Context(), w, &aipapi.Call{}, aipapi.NewFixedEventStream(events), EncodeOptions{}); err == nil {
		t.Fatal("invalid output argument text must not produce a successful response")
	}
}

func TestWriteStreamSSE_RejectsInvalidUTF8ArgumentDelta(t *testing.T) {
	for _, custom := range []bool{false, true} {
		events := []aipapi.Event{
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventToolCallStarted, ToolCallID: "c", ToolName: "f", CustomTool: custom},
			{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c", Delta: string([]byte{0xff})},
			{Kind: aipapi.EventToolCallFinished, ToolCallID: "c"},
			{Kind: aipapi.EventResponseFinished},
		}
		w := httptest.NewRecorder()
		err := WriteStreamSSE(t.Context(), w, &aipapi.Call{}, aipapi.NewFixedEventStream(events), EncodeOptions{})
		if err == nil {
			t.Fatalf("custom=%v invalid UTF-8 argument delta must not serialize", custom)
		}
		if strings.Contains(w.Body.String(), "response.completed") {
			t.Fatalf("custom=%v invalid delta must not emit a successful terminal", custom)
		}
	}
}
