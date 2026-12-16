package stream

import "testing"

func TestTimerWheel_LoopRecoversInvalidTickAndClosesJobs(t *testing.T) {
	w := &TimerWheel{
		tickDur: 0,
		done:    make(chan struct{}),
		jobs:    make(chan *WheelSlot),
	}
	escaped := false
	func() {
		defer func() {
			if recover() != nil {
				escaped = true
			}
		}()
		w.loop()
	}()
	if escaped {
		t.Fatal("loop panic escaped its recovery boundary")
	}
	select {
	case _, ok := <-w.jobs:
		if ok {
			t.Fatal("jobs channel delivered a value after loop exit")
		}
	default:
		t.Fatal("jobs channel was not closed after recovered loop panic")
	}
}
