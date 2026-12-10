package openresponses

import (
	"math"
	"testing"
	"time"
)

// TestWebSocketPingPeriodKeepsTheConfiguredIdleFraction pins the pinger cadence
// derivation for every representable idle window.
//
// The derivation takes nine tenths of the idle window and floors it at one
// millisecond so time.NewTicker stays legal. Multiplying the duration by nine
// before dividing wraps once the nanosecond value passes math.MaxInt64/9, and a
// wrapped product is negative, so the floor then produced a one-millisecond
// cadence: a bound that exists to prove peer liveness became a control-frame
// flood against the same peer the idle deadline protects. websocket.idle_timeout
// accepts any positive parsable duration, so that window is operator-reachable.
func TestWebSocketPingPeriodKeepsTheConfiguredIdleFraction(t *testing.T) {
	t.Parallel()
	// math.MaxInt64 nanoseconds is the largest representable duration, so every
	// smaller value is an idle window the pinger can legally be handed.
	largest := time.Duration(math.MaxInt64)
	idles := []time.Duration{
		time.Minute,
		time.Hour,
		200000 * time.Hour,
		largest / 9,
		largest/9 + 1,
		largest / 2,
		largest - 1,
		largest,
	}
	for _, idle := range idles {
		period := webSocketPingPeriod(idle)
		// Nine tenths is the intended cadence; the one-millisecond floor only
		// applies to windows shorter than that. A cadence far below the intended
		// fraction means the derivation wrapped.
		if want := idle / 10 * 9; period != max(want, time.Millisecond) {
			t.Fatalf("idle %v produced ping period %v, want %v", idle, period, max(want, time.Millisecond))
		}
		// The probe must still fire inside the idle window it observes; a
		// cadence outside it could never keep an idle peer alive.
		if period >= idle {
			t.Fatalf("idle %v produced ping period %v, which does not precede the idle window", idle, period)
		}
	}
}
