package anthropic

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type responseIDBenchExec struct{}

func (responseIDBenchExec) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	panic("not used")
}

func (responseIDBenchExec) CancelALeg(context.Context, aipapi.ALegCancelRequest) error { return nil }

func (responseIDBenchExec) WallClock() func() time.Time { return time.Now }

func TestBuildEncodeOpts_UsesInjectedIDOnce(t *testing.T) {
	count := 0
	h := &Handler{ResponseIDSource: func() string { count++; return "msg_injected" }}
	opts := h.spec().BuildEncodeOpts(&frontendpipe.Decoded{Call: &aipapi.Call{}})
	if opts.MessageID != "msg_injected" || count != 1 {
		t.Fatalf("id=%q source calls=%d", opts.MessageID, count)
	}
}

func BenchmarkBuildEncodeOpts(b *testing.B) {
	h := &Handler{Exec: responseIDBenchExec{}}
	build := h.spec().BuildEncodeOpts
	for _, size := range []int{64 << 10, 1 << 20} {
		b.Run(fmt.Sprintf("size=%d", size), func(b *testing.B) {
			call := &aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("You are a coding agent.")}}}}
			text := strings.Repeat("a", size/200)
			for i := range 200 {
				role := aipapi.RoleUser
				if i%2 != 0 {
					role = aipapi.RoleAssistant
				}
				call.Items = append(call.Items, aipapi.Item{Kind: aipapi.ItemKindMessage, ID: fmt.Sprintf("m%d", i), Status: aipapi.ItemStatusCompleted, Role: role, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}})
			}
			decoded := &frontendpipe.Decoded{Call: call}
			b.ReportAllocs()
			for b.Loop() {
				_ = build(decoded)
			}
		})
	}
}
