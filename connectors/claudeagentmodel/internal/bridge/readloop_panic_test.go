package bridge

import (
	"testing"
)

func TestTurnReadLoop_PanickingFrameMapperIsContained(t *testing.T) {
	proc := &Process{lines: make(chan lineResult, 1)}
	sess := &Session{closed: true, proc: proc}
	turn := &Turn{
		sess:      sess,
		requestID: "r1",
		items:     make(chan item, 4),
		done:      make(chan struct{}),
		events:    turnEvents{sanitize: func(string) string { panic("sanitize boom") }},
	}
	proc.lines <- lineResult{line: []byte(`{"kind":"warning","code":"c","message":"m"}`)}

	escaped := false
	func() {
		defer func() {
			if recover() != nil {
				escaped = true
			}
		}()
		turn.readLoop()
	}()
	if escaped {
		t.Fatal("readLoop panic escaped its recovery boundary")
	}
	sawErr := false
	for it := range turn.items {
		if it.err != nil {
			sawErr = true
		}
	}
	if !sawErr {
		t.Fatal("panicking readLoop did not publish an error item")
	}
}
