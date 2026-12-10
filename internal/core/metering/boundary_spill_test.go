package metering

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkmetering "github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func TestPreparedInputSummarySpillParity(t *testing.T) {
	t.Parallel()
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	text := strings.Repeat("x", spill.Threshold)
	raw := json.RawMessage(`"` + text + `"`)
	blob := func(data []byte) *aipapi.ContentBlob {
		t.Helper()
		src, err := session.Store(bytes.NewReader(data), int64(len(data)))
		if err != nil || src == nil {
			t.Fatalf("spill source present=%v: %v", src != nil, err)
		}
		b, err := aipapi.NewContentBlob(src)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	textBlob, rawBlob := blob([]byte(text)), blob(raw)
	legacy := func(part aipapi.Part) aipapi.Call {
		return aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{part}}}}
	}
	ordered := func(part aipapi.ContentPart) aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{part}}}}
	}
	result := func(tr aipapi.ToolResultItem) aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &tr}}}
	}
	for _, tc := range []struct {
		name  string
		call  aipapi.Call
		media bool
	}{
		{"legacy text", legacy(aipapi.Part{Kind: aipapi.PartText, TextBlob: textBlob}), false},
		{"legacy refusal", legacy(aipapi.Part{Kind: aipapi.PartRefusal, TextBlob: textBlob}), false},
		{"legacy raw result", legacy(aipapi.Part{Kind: aipapi.PartToolResult, ToolCallID: "c", ContentBlob: rawBlob}), false},
		{"ordered text", ordered(aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: textBlob}), false},
		{"ordered json", ordered(aipapi.ContentPart{Kind: aipapi.ContentPartJSON, TextBlob: rawBlob}), false},
		{"ordered refusal", ordered(aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, RefusalBlob: textBlob}), false},
		{"ordered file", ordered(aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileDataBlob: textBlob}), true},
		{"ordered result", result(aipapi.ToolResultItem{CallID: "c", OutputBlob: textBlob}), false},
		{"ordered custom result", result(aipapi.ToolResultItem{CallID: "c", CustomOutputBlob: rawBlob}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inline, err := aipapi.MaterializeBlobs(tc.call)
			if err != nil {
				t.Fatal(err)
			}
			a, b := NewBoundaryAccumulator(), NewBoundaryAccumulator()
			for acc, call := range map[*BoundaryAccumulator]aipapi.Call{a: tc.call, b: inline} {
				acc.PrepareCall(call)
				acc.MarkAttempted()
				acc.MarkAccepted(true)
			}
			got, want := a.Snapshot().Input, b.Snapshot().Input
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("spill summary %+v differs from inline %+v", got, want)
			}
			if tc.media {
				if len(got.Media) != 1 || !got.Media[0].BytesPresent || got.Media[0].Bytes != spill.Threshold {
					t.Fatalf("file data bytes missing: %+v", got.Media)
				}
			} else {
				if !got.TextBytesPresent || got.TextBytes != DefaultBoundaryMaxTextBytes || got.TextTokens == 0 {
					t.Fatalf("missing bounded text evidence: %+v", got)
				}
				found := false
				for _, obs := range a.Observations(testBoundaryIdentity()) {
					if obs.Boundary != sdkmetering.BoundaryBackendEgress {
						continue
					}
					for _, m := range obs.Measures {
						if m.Key.Component == "text_bytes" {
							found = m.Value != nil && m.Value.Coefficient == "65536" && m.Quality == sdkmetering.QualityEstimated
						}
					}
				}
				if !found {
					t.Fatal("missing nonzero estimated backend-egress text measurement")
				}
			}
		})
	}
}
