package openailegacy

import (
	"context"
	"testing"

	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/streamjson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestObservePreparedInputUsesFinalChatPayloadFields(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "describe"}, {Kind: aipapi.ContentPartFileRef, FileRef: "data:application/pdf;base64,QUJD", FileMIME: "application/pdf", FileName: "final.pdf"}}}}}
	params, err := ParamsForCall(&call, routing.AttemptCandidate{Primary: routing.Primary{Model: "gpt-test"}})
	if err != nil {
		t.Fatalf("ParamsForCall: %v", err)
	}
	canonical := coremetering.PreparedInputSummaryFromCall(call)
	var observed coremetering.PreparedInputSummary
	ctx := coremetering.WithPreparedInputObserver(context.Background(), func(summary coremetering.PreparedInputSummary) {
		observed = summary
	})
	observePreparedInput(ctx, params, streamjson.Fragments{})
	if observed.MethodRef != openAILegacyPreparedInputMethod {
		t.Fatalf("method=%q, want %q", observed.MethodRef, openAILegacyPreparedInputMethod)
	}
	if len(observed.Media) != 1 || observed.Media[0].Kind != coremetering.MediaDocument || !observed.Media[0].BytesPresent || observed.Media[0].Bytes != 4 {
		t.Fatalf("final provider media=%#v, want final file field bytes", observed.Media)
	}
	if len(canonical.Media) != 1 || canonical.Media[0].BytesPresent {
		t.Fatalf("canonical ingress media changed or unexpectedly has bytes: %#v", canonical.Media)
	}
	if observed.TextBytes <= canonical.TextBytes {
		t.Fatalf("provider-bound filename was not reflected in final summary: final=%d canonical=%d", observed.TextBytes, canonical.TextBytes)
	}
}
