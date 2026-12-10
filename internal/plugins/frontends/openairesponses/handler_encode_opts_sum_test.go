package openairesponses

import (
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type fixedClockExec struct {
	encodeTestExecutor
	clock func() time.Time
}

func (e *fixedClockExec) WallClock() func() time.Time { return e.clock }

func TestBuildEncodeOptsOpaqueIdentityAndClock(t *testing.T) {
	t.Parallel()
	fixed := time.Unix(1700000000, 0).UTC()
	handlers := map[string]*Handler{
		"nil-clock":   {Exec: &encodeTestExecutor{}},
		"fixed-clock": {Exec: &fixedClockExec{clock: func() time.Time { return fixed }}},
	}
	calls := map[string]*aipapi.Call{
		"empty":        {},
		"explicit-id":  {ID: "explicit-id"},
		"aleg-only":    testCallWithSession("a-leg-123", ""),
		"aleg-session": testCallWithSession("a-leg-123", "sess-123"),
	}
	for hname, h := range handlers {
		for cname, call := range calls {
			t.Run(hname+"/"+cname, func(t *testing.T) {
				t.Parallel()
				before := time.Now().Unix()
				opts := h.Spec().BuildEncodeOpts(&frontendpipe.Decoded{Call: call})
				if !strings.HasPrefix(opts.ResponseID, transientResponsePrefix) {
					t.Fatalf("ResponseID = %q", opts.ResponseID)
				}
				if opts.MessageID != "msg_"+opts.ResponseID {
					t.Fatalf("MessageID = %q, want %q", opts.MessageID, "msg_"+opts.ResponseID)
				}
				low, high := before, time.Now().Unix()
				if clk := h.Exec.WallClock(); clk != nil {
					low = clk().Unix()
					high = low
				}
				if opts.CreatedAt < low || opts.CreatedAt > high {
					t.Fatalf("CreatedAt = %d, want [%d,%d]", opts.CreatedAt, low, high)
				}
			})
		}
	}
}
