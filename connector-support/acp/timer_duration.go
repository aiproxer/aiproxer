package acp

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// ErrInvalidTimer reports an operator timer that a time.Duration cannot carry.
var ErrInvalidTimer = errors.New("acp: invalid subprocess timer")

// maxTimerSeconds is the exclusive upper bound of a seconds value whose
// nanosecond duration still fits int64. float64(math.MaxInt64) rounds up to
// 2^63, so the bound itself is excluded rather than converted.
const maxTimerSeconds = float64(math.MaxInt64) / float64(time.Second)

// TimerDuration converts one operator-configured seconds value into the pool
// timer it denotes.
//
// A non-positive value returns zero, which every connector and the runtime
// pool read as "unset": the connector keeps its own default, or the timer is
// disabled. Zero is therefore a declared state, not a conversion result.
//
// A non-finite value, one whose nanosecond duration does not fit int64, or a
// positive value that narrows to less than one nanosecond, is rejected. That
// conversion is the only narrowing here: it wraps a value past
// math.MaxInt64 nanoseconds into a negative duration, and it truncates a
// positive sub-nanosecond value to zero. Every timer consumer reads a
// non-positive duration as "disabled", so either result would silently become
// no bound at all instead of failing the configuration.
func TimerDuration(field string, seconds float64) (time.Duration, error) {
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds >= maxTimerSeconds {
		return 0, fmt.Errorf("%w: %s must be a finite number of seconds less than %g, got %v",
			ErrInvalidTimer, field, maxTimerSeconds, seconds)
	}
	if seconds <= 0 {
		return 0, nil
	}
	nanos := seconds * float64(time.Second)
	if nanos < 1 {
		// A positive value below one nanosecond truncates to the zero duration,
		// which every consumer reads as "unset"; reject it instead.
		return 0, fmt.Errorf("%w: %s positive duration must be at least 1ns, got %v seconds",
			ErrInvalidTimer, field, seconds)
	}
	if nanos >= float64(math.MaxInt64) {
		// The multiplication rounds to a representable value that can still
		// exceed int64 nanoseconds; never publish a wrapped duration.
		return 0, fmt.Errorf("%w: %s must be a finite number of seconds less than %g, got %v",
			ErrInvalidTimer, field, maxTimerSeconds, seconds)
	}
	return time.Duration(nanos), nil
}
