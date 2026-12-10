package openailegacy_test

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
)

func TestBuildEncodeOpts_UsesInjectedIDOnce(t *testing.T) {
	count := 0
	h := &openailegacy.Handler{Exec: chatClockFixedExec(), ResponseIDSource: func() string { count++; return "chatcmpl_injected" }}
	opts := h.Spec().BuildEncodeOpts(&frontendpipe.Decoded{Call: chatClockCall()})
	if opts.CompletionID != "chatcmpl_injected" || count != 1 || opts.CreatedAt != chatClockFixedCreatedAt {
		t.Fatalf("id=%q clock=%d source calls=%d", opts.CompletionID, opts.CreatedAt, count)
	}
}
