package anthropicmessages_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestParamsForCallRejectsUnprojectedSpill(t *testing.T) {
	t.Parallel()
	s := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(s.Close)
	src, err := s.Store(strings.NewReader(strings.Repeat("x", spill.Threshold)), spill.Threshold)
	if err != nil || src == nil {
		t.Fatalf("spill source present=%v: %v", src != nil, err)
	}
	blob, err := aipapi.NewContentBlob(src)
	if err != nil {
		t.Fatal(err)
	}
	call := aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}}}}, Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}}}}
	_, err = anthropicmessages.ParamsForCall(&call, routing.AttemptCandidate{Primary: routing.Primary{Model: "m"}})
	if !errors.Is(err, aipapi.ErrUnmaterializedContentBlob) {
		t.Fatalf("unprojected payload must not silently lose content: %v", err)
	}
}
