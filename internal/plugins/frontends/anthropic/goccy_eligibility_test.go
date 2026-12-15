//go:build !jsoncodec_stdlib

package anthropic

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// TestWireDecodeStructsRemainGoccyEligible guards the Anthropic decode hot
// path against silently losing goccy fast-path eligibility: a custom
// UnmarshalJSON or ",string" field anywhere in wireCreate routes the whole
// destination to encoding/json (see #2549 Slice A).
func TestWireDecodeStructsRemainGoccyEligible(t *testing.T) {
	t.Parallel()
	if !jsoncodec.Eligible(&wireCreate{}) {
		t.Fatal("wireCreate must stay eligible for the goccy fast path")
	}
	if !jsoncodec.Eligible(&wireThinking{}) {
		t.Fatal("wireThinking must stay eligible for the goccy fast path")
	}
}
