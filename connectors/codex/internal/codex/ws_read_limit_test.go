package codex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestDialCodexWebSocket_RejectsFrameAboveReadLimit(t *testing.T) {
	previous := wsMaxMessageBytes
	wsMaxMessageBytes = 1024
	t.Cleanup(func() { wsMaxMessageBytes = previous })

	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		payload := []byte(strings.Repeat("x", int(wsMaxMessageBytes)+1))
		if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
			t.Errorf("write frame: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")

	cfg := &Config{AccessToken: "test-token"}
	conn, resp, err := dialCodexWebSocket(context.Background(), server.Client(), wsURL, cfg, "conv-limit")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	t.Cleanup(func() { _ = conn.Close() })

	if _, err := readFirstNonEmptyWSMessage(context.Background(), conn, time.Second); err == nil {
		t.Fatal("oversized upstream WebSocket frame was accepted")
	}
}
