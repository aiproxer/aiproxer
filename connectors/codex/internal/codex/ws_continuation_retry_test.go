package codex

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/gorilla/websocket"
)

func TestWebSocketAuto_RetriesStaleContinuationWithFullInput(t *testing.T) {
	t.Setenv("AIP_DEBUG_TURNS", "1")
	var logs bytes.Buffer
	logger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(logger) })

	type request struct {
		PreviousResponseID string `json:"previous_response_id"`
		Input              []json.RawMessage
	}
	var mu sync.Mutex
	var requests []request
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			t.Error("unexpected HTTP fallback")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			var req request
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			mu.Lock()
			requests = append(requests, req)
			mu.Unlock()

			if req.PreviousResponseID != "" {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","error":{"code":"previous_response_not_found","message":"synthetic-private-provider-message"}}`)); err != nil {
					t.Errorf("write rejection: %v", err)
				}
				return
			}
			for _, frame := range []string{
				`{"type":"response.created","response":{"id":"stored-response"}}`,
				`{"type":"response.output_text.delta","delta":"ok"}`,
				`{"type":"response.completed","response":{"id":"stored-response"}}`,
			} {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
					t.Errorf("write response: %v", err)
					return
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	engine, err := New(Config{
		BaseURL: server.URL, AccessToken: "test-token",
		Transport: TransportAuto, ExperimentalWebSocket: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })

	first := aipapi.Call{
		Session: aipapi.SessionRef{AuthoritativeSessionID: "test-session"},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "first turn"}}},
		},
	}
	const model = "gpt-5.3-codex-spark"
	collectNativeEvents(t, engine, first, model)

	second := first
	second.Items = append(slices.Clone(first.Items), aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "second turn"}}})
	events := collectNativeEvents(t, engine, second, model)
	if logText := logs.String(); !strings.Contains(logText, "codex.debug.upstream_error") || strings.Contains(logText, "synthetic-private-provider-message") {
		t.Fatal("upstream rejection was not logged safely with debug logging enabled")
	}
	for _, ev := range events {
		if ev.Kind == aipapi.EventError || strings.Contains(ev.ErrorMessage, "synthetic-private-provider-message") {
			t.Fatalf("unexpected error event after recovery: %+v", ev)
		}
	}
	if !slices.ContainsFunc(events, func(ev aipapi.Event) bool {
		return ev.Kind == aipapi.EventTextDelta && ev.Delta == "ok"
	}) {
		t.Fatal("retry did not return the response")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("got %d WebSocket requests, want first turn, continuation, and exactly one retry", len(requests))
	}
	initial, continued, retried := requests[0], requests[1], requests[2]
	if initial.PreviousResponseID != "" || continued.PreviousResponseID != "stored-response" || retried.PreviousResponseID != "" {
		t.Fatalf("unexpected previous response IDs: %q, %q, %q", initial.PreviousResponseID, continued.PreviousResponseID, retried.PreviousResponseID)
	}
	if len(initial.Input) != 1 || len(continued.Input) != 1 || len(retried.Input) != 2 ||
		string(retried.Input[0]) != string(initial.Input[0]) || string(retried.Input[1]) != string(continued.Input[0]) {
		t.Fatalf("retry did not restore the full input: %+v", requests)
	}
}

func TestCodexEventMapper_StreamErrorKeepsOnlyKnownCode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code string
		want string
	}{
		{"previous_response_not_found", "previous_response_not_found"},
		{"previous_response_not_found ", "upstream_error"},
		{"synthetic-private-provider-code", "upstream_error"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			mapper := newCodexEventMapper(0)
			frame := `{"type":"error","error":{"code":"` + tc.code + `","message":"synthetic-private-provider-message"}}`
			if err := mapper.handleData(frame); err != nil {
				t.Fatal(err)
			}
			for ev, ok := mapper.pending.PopFront(); ok; ev, ok = mapper.pending.PopFront() {
				if ev.Kind == aipapi.EventError {
					if ev.ErrorCode != tc.want || ev.ErrorMessage != "upstream error" {
						t.Fatalf("mapped error = (%q, %q), want (%q, %q)", ev.ErrorCode, ev.ErrorMessage, tc.want, "upstream error")
					}
					return
				}
			}
			t.Fatal("no error event")
		})
	}
}
