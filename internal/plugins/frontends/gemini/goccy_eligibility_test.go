//go:build !jsoncodec_stdlib

package gemini

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// TestWireDecodeStructsRemainGoccyEligible guards the Gemini decode hot
// path against silently losing goccy fast-path eligibility: a custom
// UnmarshalJSON or ",string" field anywhere in the wire structs routes the
// whole destination to encoding/json (see #2549 Slice A).
func TestWireDecodeStructsRemainGoccyEligible(t *testing.T) {
	t.Parallel()
	if !jsoncodec.Eligible(&wireGenerate{}) {
		t.Fatal("wireGenerate must stay eligible for the goccy fast path")
	}
	if !jsoncodec.Eligible(&wireContent{}) {
		t.Fatal("wireContent must stay eligible for the goccy fast path")
	}
}
