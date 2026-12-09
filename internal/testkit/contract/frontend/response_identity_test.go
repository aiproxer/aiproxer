package frontend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/internal/testkit/contract/semantic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Chat completion and chunk IDs identify the same completion; Messages IDs identify a unique message.
// https://platform.openai.com/docs/api-reference/chat/object and /streaming
// https://docs.anthropic.com/en/api/messages (id), /en/docs/build-with-claude/streaming (message_start).
func TestResponseIdentity_UniqueForIdenticalRequests(t *testing.T) {
	for _, tc := range []struct {
		name, path, body, prefix string
		mount                    funcFrontendMount
	}{
		{"chat", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":%t}`, "chatcmpl_", openailegacy.Mount},
		{"anthropic", "/v1/messages", `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":%t}`, "msg_", anthropic.Mount},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec := &CapturingExecutor{Script: EventScript{Events: []aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventMessageStarted},
				{Kind: aipapi.EventTextDelta, Delta: "hello"},
				{Kind: aipapi.EventTextDelta, Delta: " world"},
				{Kind: aipapi.EventResponseFinished},
			}}}
			h := &MountedHarness{Descriptor: semantic.SubjectDescriptor{ID: tc.name}, Mount: tc.mount, ExecutorBoundary: exec}
			if err := h.Reset(); err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, stream := range []bool{false, true} {
				for range 2 {
					r := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(fmt.Sprintf(tc.body, stream)))
					rec := httptest.NewRecorder()
					h.Handler.ServeHTTP(rec, r)
					if rec.Code != http.StatusOK {
						t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
					}
					id := responseIdentity(t, rec, tc.name, tc.prefix, stream)
					if seen[id] {
						t.Fatalf("duplicate ID %q for separate responses", id)
					}
					seen[id] = true
				}
			}
			if len(exec.Calls) != 4 {
				t.Fatalf("executions = %d, want 4", len(exec.Calls))
			}
		})
	}
}

func responseIdentity(t *testing.T, rec *httptest.ResponseRecorder, protocol, prefix string, stream bool) string {
	t.Helper()
	var ids []string
	if !stream {
		var body struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, body.ID)
	} else {
		ids = streamResponseIDs(t, rec, protocol)
	}
	if len(ids) == 0 || !strings.HasPrefix(ids[0], prefix) || len(ids[0]) == len(prefix) {
		t.Fatalf("missing response ID: %v", ids)
	}
	for _, id := range ids {
		if id != ids[0] {
			t.Fatalf("response IDs differ: %v", ids)
		}
	}
	return ids[0]
}

func streamResponseIDs(t *testing.T, rec *httptest.ResponseRecorder, protocol string) []string {
	t.Helper()
	var ids []string
	for _, frame := range testkit.ParseRecorderSSE(rec) {
		if frame.Data == "" || frame.Data == "[DONE]" {
			continue
		}
		var event struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Message struct {
				ID string `json:"id"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(frame.Data), &event); err != nil {
			t.Fatal(err)
		}
		if protocol == "chat" {
			ids = append(ids, event.ID)
		} else if event.Type == "message_start" {
			ids = append(ids, event.Message.ID)
		}
	}
	if protocol == "chat" && len(ids) < 3 {
		t.Fatalf("missing stream chunks: %v", ids)
	}
	if protocol == "anthropic" && len(ids) != 1 {
		t.Fatalf("want one message_start, got IDs: %v", ids)
	}
	return ids
}
