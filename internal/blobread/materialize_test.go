package blobread_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestPrepareConsumerRestoresOnlyUnchangedLogicalFields(t *testing.T) {
	text := strings.Repeat("x", 70<<10)
	jsonText := `{"value":"` + text + `"}`
	textBlob, _ := blobfixture.New(t, text)
	rawBlob, _ := blobfixture.New(t, jsonText)
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: textBlob}, {Kind: aipapi.ContentPartFileRef, FileDataBlob: textBlob}}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CustomOutputBlob: rawBlob}},
	}}
	finish, err := blobread.PrepareConsumer(&call, nil, true, blobread.MaterializeDiag{})
	if err != nil {
		t.Fatal(err)
	}
	if call.Items[0].Content[0].Text != text || string(call.Items[1].ToolResult.CustomOutput) != jsonText {
		t.Fatal("callback view lacks complete data")
	}
	// A callback can reorder messages and change payloads independently.
	call.Items[0].Content[1].FileData = strings.Repeat("y", len(text))
	call.Items[0], call.Items[1] = call.Items[1], call.Items[0]
	finish()
	if call.Items[0].ToolResult.CustomOutputBlob != rawBlob || call.Items[0].ToolResult.CustomOutput != nil {
		t.Fatal("unchanged raw output was not restored")
	}
	p := call.Items[1].Content
	if p[0].TextBlob != textBlob || p[0].Text != "" {
		t.Fatal("unchanged reordered text was not restored")
	}
	if p[1].FileDataBlob != nil || p[1].FileData != strings.Repeat("y", len(text)) {
		t.Fatal("changed data was overwritten")
	}
	// Raw content modified in-place must not be mistaken for the original.
	finish, err = blobread.PrepareConsumer(&call, nil, true, blobread.MaterializeDiag{})
	if err != nil {
		t.Fatal(err)
	}
	call.Items[0].ToolResult.CustomOutput[10] = 'y'
	finish()
	if call.Items[0].ToolResult.CustomOutputBlob != nil || string(call.Items[0].ToolResult.CustomOutput) != jsonText[:10]+"y"+jsonText[11:] {
		t.Fatal("changed raw content was overwritten")
	}
}

func TestPrepareConsumerPreservesIdenticalFragmentBacking(t *testing.T) {
	const value = `{"value":"same"}`
	first, _ := blobfixture.New(t, value)
	second, _ := blobfixture.New(t, value)
	call := aipapi.Call{
		Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{
			{Kind: aipapi.PartText, TextBlob: first},
			{Kind: aipapi.PartText, TextBlob: second},
			{Kind: aipapi.PartText, Text: value},
		}}},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CustomOutputBlob: first}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CustomOutputBlob: second}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CustomOutput: json.RawMessage(value)}},
		},
	}
	before := aipapi.CloneCall(call)
	finish, err := blobread.PrepareConsumer(&call, nil, false, blobread.MaterializeDiag{})
	if err != nil {
		t.Fatal(err)
	}
	finish()
	if !reflect.DeepEqual(before, call) {
		t.Fatal("no-op consumer appears to have mutated identical logical fragments")
	}
	if call.Messages[0].Parts[0].TextBlob != first || call.Messages[0].Parts[1].TextBlob != second ||
		call.Items[0].ToolResult.CustomOutputBlob != first || call.Items[1].ToolResult.CustomOutputBlob != second {
		t.Fatal("original backing handles were replaced")
	}
}

type markedConsumer struct{ id string }

func (c markedConsumer) ID() string                { return c.id }
func (c markedConsumer) AcceptsContentBlobs() bool { return true }

type inlineConsumer struct{ id string }

func (c inlineConsumer) ID() string { return c.id }

func debugLog(t *testing.T) (*slog.Logger, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	return slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})), &out
}

func TestForConsumer_UnmarkedConsumerReceivesInlineAndReportsSpilledBytes(t *testing.T) {
	const text = "payload-marker fixture"
	blob, _ := blobfixture.New(t, text)
	call := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}}}}}
	log, out := debugLog(t)
	ready, err := blobread.ForConsumer(call, inlineConsumer{id: "inline-policy"}, false, blobread.MaterializeDiag{Log: log, Stage: "request_wide_shaping"})
	if err != nil {
		t.Fatal(err)
	}
	if part := ready.Messages[0].Parts[0]; part.Text != text || part.TextBlob != nil {
		t.Fatalf("unmarked consumer did not receive inline content: %+v", part)
	}
	if call.Messages[0].Parts[0].TextBlob != blob || call.Messages[0].Parts[0].Text != "" {
		t.Fatal("consumer adaptation mutated the original call")
	}
	line := out.String()
	for _, want := range []string{"stage=request_wide_shaping", "bytes=22", "consumer=inline-policy"} {
		if !strings.Contains(line, want) {
			t.Fatalf("diagnostic missing %q: %s", want, line)
		}
	}
	if strings.Contains(line, "payload-marker") {
		t.Fatalf("diagnostic leaked content: %s", line)
	}
}

func TestForConsumer_MarkedConsumerKeepsSpillBackedCallWithoutDiagnostic(t *testing.T) {
	blob, _ := blobfixture.New(t, "fixture")
	call := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}}}}}
	log, out := debugLog(t)
	ready, err := blobread.ForConsumer(call, markedConsumer{id: "blob-aware"}, false, blobread.MaterializeDiag{Log: log, Stage: "request_wide_shaping"})
	if err != nil {
		t.Fatal(err)
	}
	if part := ready.Messages[0].Parts[0]; part.TextBlob != blob || part.Text != "" {
		t.Fatalf("marked consumer received inline content: %+v", part)
	}
	if out.Len() != 0 {
		t.Fatalf("marked consumer emitted a degradation: %s", out.String())
	}
}

func TestForConsumer_OutlivingConsumerMaterializesDespiteMarker(t *testing.T) {
	blob, _ := blobfixture.New(t, "fixture")
	call := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}}}}}
	ready, err := blobread.ForConsumer(call, markedConsumer{id: "async"}, true, blobread.MaterializeDiag{})
	if err != nil {
		t.Fatal(err)
	}
	if part := ready.Messages[0].Parts[0]; part.Text != "fixture" || part.TextBlob != nil {
		t.Fatalf("outliving consumer kept a spill handle: %+v", part)
	}
}

func TestPrepareConsumer_ReportsAllSpilledPayloadBytes(t *testing.T) {
	const text = "abcdef"
	const output = "12"
	textBlob, _ := blobfixture.New(t, text)
	outputBlob, _ := blobfixture.New(t, output)
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: textBlob}}},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{OutputBlob: outputBlob}},
	}}
	log, out := debugLog(t)
	finish, err := blobread.PrepareConsumer(&call, inlineConsumer{id: "inline-policy"}, false, blobread.MaterializeDiag{Log: log, Stage: "submit_request"})
	if err != nil {
		t.Fatal(err)
	}
	finish()
	line := out.String()
	for _, want := range []string{"stage=submit_request", "bytes=8", "consumer=inline-policy"} {
		if !strings.Contains(line, want) {
			t.Fatalf("diagnostic missing %q: %s", want, line)
		}
	}
	if call.Items[0].Content[0].TextBlob != textBlob || call.Items[1].ToolResult.OutputBlob != outputBlob {
		t.Fatal("original spill backing was not restored")
	}
}
