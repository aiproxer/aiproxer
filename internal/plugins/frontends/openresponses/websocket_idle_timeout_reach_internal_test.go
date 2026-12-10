package openresponses

import (
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// TestWebSocketIdleTimeoutAcceptsTheWrappingWindow proves the overflowing
// pinger window is operator-reachable: the documented config surface accepts
// it, and wsBoundsFromConfig forwards it unchanged instead of falling back to
// the five-minute default. Without that, the arithmetic guard would only cover
// a programmatic override no operator could produce.
func TestWebSocketIdleTimeoutAcceptsTheWrappingWindow(t *testing.T) {
	t.Parallel()
	// 300000h is a parsable positive duration whose nanosecond value exceeds
	// math.MaxInt64/9, so the multiply-before-divide form wraps.
	const configured = "300000h"
	var node yaml.Node
	if err := yaml.Unmarshal([]byte("websocket:\n  idle_timeout: "+configured+"\n"), &node); err != nil {
		t.Fatal(err)
	}
	cfg, err := DecodeConfig(node)
	if err != nil {
		t.Fatalf("websocket.idle_timeout %q must stay a supported configuration: %v", configured, err)
	}
	if cfg.WebSocket.IdleTimeout != configured {
		t.Fatalf("decoded idle_timeout = %q, want %q", cfg.WebSocket.IdleTimeout, configured)
	}
	idle, err := time.ParseDuration(configured)
	if err != nil {
		t.Fatalf("parse %q: %v", configured, err)
	}
	if bounds := wsBoundsFromConfig(cfg.WebSocket); bounds.idleTimeout != idle {
		t.Fatalf("wsBoundsFromConfig idleTimeout = %v, want %v", bounds.idleTimeout, idle)
	}
	if period := webSocketPingPeriod(idle); period != idle/10*9 {
		t.Fatalf("idle %v produced ping period %v, want %v", idle, period, idle/10*9)
	}
}
