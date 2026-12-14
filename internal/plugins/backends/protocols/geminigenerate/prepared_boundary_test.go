package geminigenerate

import (
	"context"
	"strings"
	"testing"

	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/streamjson"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestObservePreparedInputCountsProjectedSpilledText(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("α", 2048)
	blob, _ := blobfixture.New(t, text)
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("system")}}},
		Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}},
	}
	projected, fragments, err := streamjson.ProjectJoinedInstructions(t.Context(), call, streamjson.GeminiToolResult)
	if err != nil {
		t.Fatalf("ProjectJoinedInstructions: %v", err)
	}
	params, err := StreamParamsForCall(&projected, routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-test"}})
	if err != nil {
		t.Fatalf("StreamParamsForCall: %v", err)
	}

	var observed coremetering.PreparedInputSummary
	ctx := coremetering.WithPreparedInputObserver(context.Background(), func(summary coremetering.PreparedInputSummary) {
		observed = summary
	})
	observePreparedInput(ctx, params, fragments)
	canonical := coremetering.PreparedInputSummaryFromCall(call)
	if observed.TextBytes != canonical.TextBytes {
		t.Fatalf("prepared text bytes = %d, canonical = %d", observed.TextBytes, canonical.TextBytes)
	}
}

func TestObservePreparedInputUsesDecodedGeminiProviderRepresentation(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "describe"}, {Kind: aipapi.ContentPartImageRef, ImageRef: "data:image/png;base64,QUJD", ImageMIME: "image/png"}}}}}
	params, err := StreamParamsForCall(&call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gemini-test"}})
	if err != nil {
		t.Fatalf("StreamParamsForCall: %v", err)
	}
	canonical := coremetering.PreparedInputSummaryFromCall(call)
	var observed coremetering.PreparedInputSummary
	ctx := coremetering.WithPreparedInputObserver(context.Background(), func(summary coremetering.PreparedInputSummary) {
		observed = summary
	})
	observePreparedInput(ctx, params)
	if observed.MethodRef != geminiPreparedInputMethod {
		t.Fatalf("method=%q, want %q", observed.MethodRef, geminiPreparedInputMethod)
	}
	if len(observed.Media) != 1 || observed.Media[0].Kind != coremetering.MediaImage || !observed.Media[0].BytesPresent || observed.Media[0].Bytes != 3 {
		t.Fatalf("final provider media=%#v, want decoded image bytes", observed.Media)
	}
	if len(canonical.Media) != 1 || canonical.Media[0].BytesPresent {
		t.Fatalf("canonical ingress media changed or unexpectedly has bytes: %#v", canonical.Media)
	}
	if observed.TextBytes != canonical.TextBytes {
		t.Fatalf("text bytes changed unexpectedly: final=%d canonical=%d", observed.TextBytes, canonical.TextBytes)
	}
}
