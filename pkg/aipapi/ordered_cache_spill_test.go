package aipapi_test

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestOrderedCacheSlotSpillBlankParity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, text string
		valid      bool
	}{
		{"nonblank", strings.Repeat("\u2003", spill.Threshold) + "x", true},
		{"blank", strings.Repeat("\u2003", spill.Threshold), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := spill.NewSession(spill.NewLedger(), nil)
			t.Cleanup(s.Close)
			src, err := s.Store(strings.NewReader(tc.text), int64(len(tc.text)))
			if err != nil || src == nil {
				t.Fatalf("spill source present=%v: %v", src != nil, err)
			}
			b, err := aipapi.NewContentBlob(src)
			if err != nil {
				t.Fatal(err)
			}
			anchor, err := aipapi.NewOrderedCacheAnchor("system", 0, 0, aipapi.AutomaticCacheTTLDefault, tc.text)
			if err != nil {
				t.Fatal(err)
			}
			ext, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{anchor})
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range []aipapi.Part{aipapi.TextPart(tc.text), {Kind: aipapi.PartText, TextBlob: b}} {
				c := aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{part}}}, SemanticExtensions: []aipapi.SemanticExtension{ext}}
				if err := aipapi.ValidateOrderedCacheBreakpoints(c); (err == nil) != tc.valid {
					t.Fatalf("spill=%v: expected valid=%v: %v", part.TextBlob != nil, tc.valid, err)
				}
			}
		})
	}
}
