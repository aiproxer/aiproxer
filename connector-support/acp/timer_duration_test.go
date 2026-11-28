package acp

import (
	"errors"
	"math"
	"testing"
	"time"
)

// TestTimerDurationKeepsRepresentableValues pins that representable operator
// timers keep their exact sub-second and whole-second values.
func TestTimerDurationKeepsRepresentableValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		seconds float64
		want    time.Duration
	}{
		{name: "fractional", seconds: 1.5, want: 1500 * time.Millisecond},
		{name: "sub-second", seconds: 0.2, want: 200 * time.Millisecond},
		{name: "whole", seconds: 30, want: 30 * time.Second},
		{name: "smallest-positive-nanosecond", seconds: 1e-9, want: time.Nanosecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := TimerDuration("idle_timeout_seconds", tc.seconds)
			if err != nil {
				t.Fatalf("representable %v rejected: %v", tc.seconds, err)
			}
			if got != tc.want {
				t.Fatalf("TimerDuration(%v) = %v, want %v", tc.seconds, got, tc.want)
			}
		})
	}
}

// TestTimerDurationKeepsUnsetState pins that non-positive values stay the
// declared "unset" state instead of becoming a timer.
func TestTimerDurationKeepsUnsetState(t *testing.T) {
	t.Parallel()
	for _, seconds := range []float64{0, -1, -0.5} {
		got, err := TimerDuration("idle_timeout_seconds", seconds)
		if err != nil || got != 0 {
			t.Fatalf("TimerDuration(%v) = %v, %v; want 0, nil", seconds, got, err)
		}
	}
}

// TestTimerDurationRejectsUnrepresentableValues pins the fail-closed boundary:
// a value that narrows to a negative duration, or that has no duration at all,
// is rejected instead of silently disabling the timer.
func TestTimerDurationRejectsUnrepresentableValues(t *testing.T) {
	t.Parallel()
	for _, seconds := range []float64{
		1e10,
		maxTimerSeconds,
		math.Inf(1),
		math.Inf(-1),
		math.NaN(),
	} {
		got, err := TimerDuration("idle_timeout_seconds", seconds)
		if err == nil {
			t.Fatalf("TimerDuration(%v) accepted as %v", seconds, got)
		}
		if !errors.Is(err, ErrInvalidTimer) {
			t.Fatalf("TimerDuration(%v) error %v does not wrap ErrInvalidTimer", seconds, err)
		}
		if got != 0 {
			t.Fatalf("TimerDuration(%v) returned %v with error", seconds, got)
		}
	}
}

// TestTimerDurationRejectsSubNanosecondValues pins that a positive value too
// small to survive the truncating conversion is rejected rather than narrowing
// to the zero duration, which every consumer reads as "unset".
func TestTimerDurationRejectsSubNanosecondValues(t *testing.T) {
	t.Parallel()
	for _, seconds := range []float64{
		1e-10,
		math.SmallestNonzeroFloat64,
		math.Nextafter(1e-9, 0),
	} {
		got, err := TimerDuration("idle_timeout_seconds", seconds)
		if err == nil {
			t.Fatalf("TimerDuration(%v) accepted as %v", seconds, got)
		}
		if !errors.Is(err, ErrInvalidTimer) {
			t.Fatalf("TimerDuration(%v) error %v does not wrap ErrInvalidTimer", seconds, err)
		}
		if got != 0 {
			t.Fatalf("TimerDuration(%v) returned %v with error", seconds, got)
		}
	}
}

// TestTimerDurationBoundIsExclusive pins that the largest representable
// duration is still reachable just below the bound.
func TestTimerDurationBoundIsExclusive(t *testing.T) {
	t.Parallel()
	got, err := TimerDuration("idle_timeout_seconds", math.Nextafter(maxTimerSeconds, 0))
	if err != nil {
		t.Fatalf("largest representable duration rejected: %v", err)
	}
	if got <= 0 {
		t.Fatalf("largest representable duration = %v, want positive", got)
	}
}
