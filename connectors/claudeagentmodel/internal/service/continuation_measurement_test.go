package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/connectors/claudeagentmodel/internal/bridge"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const measurementCallID = "toolu_01ABC"

func measurementCalls(form string, size int) (*aipapi.Call, *aipapi.Call, *aipapi.Call) {
	start := chatToolCallCall("Read the configured document.")
	first := chatContinuationCall("Read the configured document.", "let me look", measurementCallID, `"contents"`)
	second := chatContinuationCall("Read the configured document.", "let me look", measurementCallID, `"contents"`)
	switch form {
	case "name":
		first = geminiContinuation("Read the configured document.", "let me look", "Read", `{"file_path":"x"}`, "contents")
		second = geminiContinuation("Read the configured document.", "let me look", "Read", `{"file_path":"x"}`, "contents")
	case "item":
		start = responsesItemCall("Read the configured document.")
		first = responsesContinuation("Read the configured document.", "let me look", measurementCallID, "contents")
		second = responsesContinuation("Read the configured document.", "let me look", measurementCallID, "contents")
	}
	if form == "item" {
		second.Items = append(second.Items, responsesAssistantItem("got:contents"), responsesToolCallItem("toolu_02SECOND", "Read", `{"file_path":"z"}`), responsesToolResultItem("toolu_02SECOND", "Read", "ok"))
	} else {
		tail := chatContinuationCall("unused", "got:contents", "toolu_02SECOND", `"ok"`)
		tail.Messages[1].Parts[1].Content = []byte(`{"file_path":"z"}`)
		if form == "name" {
			tail = geminiContinuation("unused", "got:contents", "Read", `{"file_path":"z"}`, "ok")
		}
		second.Messages = append(second.Messages, tail.Messages[1:]...)
	}
	// A fixed history of alternating user and assistant text. The payload budget
	// covers the historical text (not framing, catalogue, or tool results).
	var history []aipapi.Message
	var items []aipapi.Item
	for i := range 16 {
		sentence := fmt.Sprintf("Entry %02d: the document review recorded a synthetic observation. ", i)
		payload := strings.Repeat(sentence, (size/16+len(sentence)-1)/len(sentence))[:size/16]
		role := aipapi.RoleUser
		if i%2 == 1 {
			role = aipapi.RoleAssistant
		}
		history = append(history, aipapi.Message{Role: role, Parts: []aipapi.Part{aipapi.TextPart(payload)}})
		items = append(items, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: role, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: payload}}})
	}
	for _, call := range []*aipapi.Call{start, first, second} {
		call.Session.AuthoritativeSessionID = "synthetic-measurement-session"
		if form == "item" {
			call.Items = append(append([]aipapi.Item(nil), items...), call.Items...)
		} else {
			call.Instructions = []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("Report observations without modifying the file.")}}}
			call.Messages = append(append([]aipapi.Message(nil), history...), call.Messages...)
		}
	}
	return start, first, second
}

func measurementStep(t testing.TB, eng *engine, call *aipapi.Call, finish, text string) {
	t.Helper()
	stream, err := eng.Open(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := stream.Close(); err != nil {
			t.Errorf("close measurement stream: %v", err)
		}
	}()
	events, err := drainEvents(t, stream)
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for _, event := range events {
		if event.Kind == aipapi.EventTextDelta {
			got.WriteString(event.Delta)
		}
	}
	if len(events) == 0 || events[len(events)-1].Kind != aipapi.EventResponseFinished || events[len(events)-1].FinishReason != finish || got.String() != text {
		t.Fatalf("unexpected response: kinds=%v finish=%s text length=%d", eventKindsOf(events), finish, got.Len())
	}
}

func measurementRefusal(t *testing.T, eng *engine, call *aipapi.Call, code string) {
	t.Helper()
	stream, err := eng.Open(context.Background(), call)
	if stream != nil {
		_ = stream.Close()
	}
	if err == nil || !strings.Contains(terminalCode(t, err), code) {
		t.Fatalf("expected %s, got %v", code, err)
	}
}

func TestContinuationMeasurement(t *testing.T) {
	for _, form := range []string{"exact", "name", "item"} {
		for _, size := range []int{4096, 1 << 20} {
			t.Run(fmt.Sprintf("%s/%d", form, size), func(t *testing.T) {
				eng := toolEngine(t, "second_tool")
				defer func() {
					if err := eng.Close(context.Background()); err != nil {
						t.Errorf("close measurement engine: %v", err)
					}
				}()
				start, first, second := measurementCalls(form, size)
				t.Log("phase park")
				measurementStep(t, eng, start, "tool_use", "let me look")
				for _, change := range []string{"instructions", "history", "args", "catalog", "invalid-args"} {
					if (change == "instructions" || change == "invalid-args") && form == "item" {
						continue
					}
					_, changed, _ := measurementCalls(form, size)
					switch change {
					case "instructions":
						changed.Instructions[0].Parts = []aipapi.Part{aipapi.TextPart("Report observations without modifying the FILE.")}
					case "history":
						if form == "item" {
							changed.Items[0].Content = []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: strings.ToUpper(changed.Items[0].Content[0].Text)}}
						} else {
							changed.Messages[0].Parts = []aipapi.Part{aipapi.TextPart(strings.ToUpper(changed.Messages[0].Parts[0].Text))}
						}
					case "args":
						if form == "item" {
							changed.Items[len(changed.Items)-2] = responsesToolCallItem(measurementCallID, "Read", `{"file_path":"y"}`)
						} else {
							changed.Messages[len(changed.Messages)-2].Parts[1].Content = []byte(`{"file_path":"y"}`)
						}
					case "catalog":
						changed.Tools[0].Description = "Read a file"
					case "invalid-args":
						changed.Messages[len(changed.Messages)-2].Parts[1].Content = []byte(`{"file_path":`)
					}
					t.Log("phase changed-" + change)
					measurementRefusal(t, eng, changed, bridge.CodeContinuationMismatch)
				}
				t.Log("phase resume-and-park")
				measurementStep(t, eng, first, "tool_use", "got:contents")
				t.Log("phase resume-final")
				measurementStep(t, eng, second, "end_turn", "got:ok")
				t.Log("phase resend-consumed")
				measurementRefusal(t, eng, second, bridge.CodeContinuationConsumed)
			})
		}
	}
}

func BenchmarkContinuationMeasurement(b *testing.B) {
	for _, form := range []string{"exact", "name", "item"} {
		for _, size := range []int{4096, 1 << 20} {
			for _, scope := range []string{"cycle", "resume"} {
				b.Run(fmt.Sprintf("%s/%d/%s", form, size, scope), func(b *testing.B) {
					start, first, second := measurementCalls(form, size)
					b.ReportAllocs()
					for b.Loop() {
						b.StopTimer()
						eng := toolEngine(b, "second_tool")
						if scope == "resume" {
							measurementStep(b, eng, start, "tool_use", "let me look")
						}
						b.StartTimer()
						if scope == "cycle" {
							measurementStep(b, eng, start, "tool_use", "let me look")
						}
						measurementStep(b, eng, first, "tool_use", "got:contents")
						measurementStep(b, eng, second, "end_turn", "got:ok")
						b.StopTimer()
						if err := eng.Close(context.Background()); err != nil {
							b.Fatal(err)
						}
						b.StartTimer()
					}
				})
			}
		}
	}
}
