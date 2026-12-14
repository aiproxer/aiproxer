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
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, TextBlob: first},
				{Kind: aipapi.ContentPartText, TextBlob: second},
				{Kind: aipapi.ContentPartText, Text: value},
			}},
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
	if call.Items[0].Content[0].TextBlob != first || call.Items[0].Content[1].TextBlob != second ||
		call.Items[1].ToolResult.CustomOutputBlob != first || call.Items[2].ToolResult.CustomOutputBlob != second {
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
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}}}
	log, out := debugLog(t)
	ready, err := blobread.ForConsumer(call, inlineConsumer{id: "inline-policy"}, false, blobread.MaterializeDiag{Log: log, Stage: "request_wide_shaping"})
	if err != nil {
		t.Fatal(err)
	}
	if part := ready.Items[0].Content[0]; part.Text != text || part.TextBlob != nil {
		t.Fatalf("unmarked consumer did not receive inline content: %+v", part)
	}
	if call.Items[0].Content[0].TextBlob != blob || call.Items[0].Content[0].Text != "" {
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
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}}}
	log, out := debugLog(t)
	ready, err := blobread.ForConsumer(call, markedConsumer{id: "blob-aware"}, false, blobread.MaterializeDiag{Log: log, Stage: "request_wide_shaping"})
	if err != nil {
		t.Fatal(err)
	}
	if part := ready.Items[0].Content[0]; part.TextBlob != blob || part.Text != "" {
		t.Fatalf("marked consumer received inline content: %+v", part)
	}
	if out.Len() != 0 {
		t.Fatalf("marked consumer emitted a degradation: %s", out.String())
	}
}

func TestForConsumer_OutlivingConsumerMaterializesDespiteMarker(t *testing.T) {
	blob, _ := blobfixture.New(t, "fixture")
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}}}
	ready, err := blobread.ForConsumer(call, markedConsumer{id: "async"}, true, blobread.MaterializeDiag{})
	if err != nil {
		t.Fatal(err)
	}
	if part := ready.Items[0].Content[0]; part.Text != "fixture" || part.TextBlob != nil {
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

func TestMaterializeOrderedCallItemAuthorityMaterializesInstructionsAndItems(t *testing.T) {
	instrBlob, _ := blobfixture.New(t, "instr")
	itemBlob, _ := blobfixture.New(t, "item-text")
	outputBlob, _ := blobfixture.New(t, `{"result":1}`)
	customBlob, _ := blobfixture.New(t, `[1,2]`)
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: instrBlob}}}},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: itemBlob}}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c1", OutputBlob: outputBlob, RawOutput: true}},
			{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "c2", CustomOutputBlob: customBlob}},
		},
	}
	out, err := blobread.MaterializeOrderedCall(call)
	if err != nil {
		t.Fatal(err)
	}
	if part := out.Instructions[0].Parts[0]; part.Text != "instr" || part.TextBlob != nil {
		t.Fatalf("instructions not materialized: %+v", part)
	}
	if part := out.Items[0].Content[0]; part.Text != "item-text" || part.TextBlob != nil {
		t.Fatalf("ordered item text not materialized: %+v", part)
	}
	if result := out.Items[1].ToolResult; result.Output != `{"result":1}` || result.OutputBlob != nil || !result.RawOutput {
		t.Fatalf("ordered raw output not materialized with RawOutput preserved: %+v", result)
	}
	if result := out.Items[2].ToolResult; string(result.CustomOutput) != `[1,2]` || result.CustomOutputBlob != nil {
		t.Fatalf("ordered custom output not materialized: %+v", result)
	}
	if part := call.Items[0].Content[0]; part.TextBlob != itemBlob || part.Text != "" {
		t.Fatalf("materialization mutated the input call: %+v", part)
	}
	if !out.HasItemAuthority() {
		t.Fatalf("item authority changed: %+v", out)
	}
}
