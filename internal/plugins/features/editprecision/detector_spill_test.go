package editprecision

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestDetectorSpillTailUsesExistingBudget(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	store := func(s string) *aipapi.ContentBlob {
		t.Helper()
		source, err := session.Store(strings.NewReader(s), int64(len(s)))
		if err != nil {
			t.Fatal(err)
		}
		blob, err := aipapi.NewContentBlob(source)
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}
	const signature = "apply_patch verification failed"
	padding := strings.Repeat("x", spill.Threshold)
	detector := mustDetector(t, DefaultLimits())
	raw := store(`{"output":"` + padding + ` ` + signature + `"}`)
	output := store(padding + "\n" + signature)
	pastBudget := store(signature + "\n" + padding)
	fenced := store(padding + "\n```\n" + signature + "\n```\n")
	legacy := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{RawOutput: true, OutputBlob: raw}}}}
	ordered := func(blob *aipapi.ContentBlob) aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{OutputBlob: blob}}}}
	}
	for _, tc := range []struct {
		name string
		call aipapi.Call
		want string
	}{
		{"raw output blob", legacy, SignatureOpenCodeApplyPatchVerify},
		{"ordered output", ordered(output), SignatureOpenCodeApplyPatchVerify},
		{"outside tail", ordered(pastBudget), ""},
		{"fenced user prose", messageCall(aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: fenced}}}), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := detector.Detect(tc.call); got.PatternID != tc.want || !got.ScanLimitReached {
				t.Fatalf("detection = %+v; want pattern %q and scan limit", got, tc.want)
			}
		})
	}
	session.Close()
	if got, err := detector.detect(legacy); got.Triggered() || !errors.Is(err, aipapi.ErrContentBlobRead) {
		t.Fatalf("expired spill = %+v, %v", got, err)
	}
}
