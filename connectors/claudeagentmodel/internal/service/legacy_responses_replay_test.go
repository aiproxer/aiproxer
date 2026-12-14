package service

import (
	"context"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/connectors/claudeagentmodel/internal/bridge"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestS3_EarlierSameCallResultDoesNotReleaseAndRetryResumes proves an earlier
// result for the committed call id is not silently dropped by releasing the
// final result. The request is refused, the parked call survives, and the
// correct retry resumes it.
func TestS3_EarlierSameCallResultDoesNotReleaseAndRetryResumes(t *testing.T) {
	t.Parallel()
	eng := toolEngine(t, "")
	defer func() { _ = eng.Close(context.Background()) }()
	openAndPark(t, eng, chatToolCallCall("duplicate result probe"))

	parked, err := eng.sessions.Lookup("toolu_01ABC", "")
	if err != nil {
		t.Fatal(err)
	}

	duplicate := chatContinuationCall("duplicate result probe", "let me look", "toolu_01ABC", `"contents"`)
	last := len(duplicate.Items) - 1
	duplicate.Items = append(duplicate.Items[:last], append([]aipapi.Item{
		responsesToolResultItem("toolu_01ABC", "Read", "FIRST_RESULT"),
	}, duplicate.Items[last])...)

	stream, openErr := eng.Open(context.Background(), duplicate)
	if openErr == nil {
		_ = stream.Close()
		t.Fatal("earlier same-call result released the parked invocation")
	}
	if code := terminalCode(t, openErr); !strings.Contains(code, bridge.CodeUnsupportedParallelToolCalls) {
		t.Fatalf("wrong refusal for earlier same-call result: %s", code)
	}
	if _, ok := parked.PendingSnapshot(); !ok {
		t.Fatal("refused duplicate consumed the original pending call")
	}

	stream, err = eng.Open(context.Background(), chatContinuationCall("duplicate result probe", "let me look", "toolu_01ABC", `"contents"`))
	if err != nil {
		t.Fatalf("correct retry rejected after duplicate-result refusal: %v", err)
	}
	events, err := drainEvents(t, stream)
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for _, event := range events {
		if event.Kind == aipapi.EventTextDelta {
			text.WriteString(event.Delta)
		}
	}
	if text.String() != "got:contents" {
		t.Fatalf("correct retry did not resume the retained pending call: %q", text.String())
	}
}
