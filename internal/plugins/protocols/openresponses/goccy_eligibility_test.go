//go:build !jsoncodec_stdlib

package openresponses

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// TestWireDecodeStructsRemainGoccyEligible guards the OpenResponses decode
// hot path against silently losing goccy fast-path eligibility: a custom
// UnmarshalJSON or ",string" field anywhere in WireResponseParam routes the
// whole destination to encoding/json (see #2549 Slice A). WireItem keeps
// its exported UnmarshalJSON by design and is intentionally not asserted
// here; its internal decode uses a plain struct asserted in Slice B.
func TestWireDecodeStructsRemainGoccyEligible(t *testing.T) {
	t.Parallel()
	if !jsoncodec.Eligible(&WireResponseParam{}) {
		t.Fatal("WireResponseParam must stay eligible for the goccy fast path")
	}
}

func TestWireItemRawRemainsGoccyEligible(t *testing.T) {
	t.Parallel()
	if !jsoncodec.Eligible(&wireItemRaw{}) {
		t.Fatal("wireItemRaw must stay eligible for the goccy fast path")
	}
}
