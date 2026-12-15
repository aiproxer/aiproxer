package reasoningpreservation_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func mustYAML(tb testing.TB, s string) yaml.Node {
	tb.Helper()
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(s), &n); err != nil {
		tb.Fatalf("mustYAML: %v", err)
	}
	return n
}

func reasoningPart(dialect aipapi.ReasoningDialect, text, signature string, opaque json.RawMessage) aipapi.Part {
	var op json.RawMessage
	if len(opaque) > 0 {
		op = append(json.RawMessage(nil), opaque...)
	}
	return aipapi.Part{
		Kind: aipapi.PartReasoning,
		Reasoning: &aipapi.ReasoningPart{
			Dialect:   dialect,
			Text:      text,
			Signature: signature,
			Opaque:    op,
		},
	}
}

// itemsCallOf builds an item-authority call from legacy-shaped message
// fixtures: assistant JSON tool calls and tool results become tool items,
// remaining parts stay grouped as message content.
func itemsCallOf(tb testing.TB, msgs ...aipapi.Message) aipapi.Call {
	tb.Helper()
	return aipapi.Call{Items: messagesToOrderedItems(msgs)}
}

func messagesToOrderedItems(messages []aipapi.Message) []aipapi.Item {
	var items []aipapi.Item
	seq := 0
	nextID := func(prefix string) string {
		id := fmt.Sprintf("%s-%d", prefix, seq)
		seq++
		return id
	}
	toolResultItem := func(p aipapi.Part) aipapi.Item {
		result := &aipapi.ToolResultItem{CallID: p.ToolCallID, Name: p.ToolName}
		switch {
		case p.CustomTool:
			result.CustomOutput = append([]byte(nil), p.Content...)
			result.CustomOutputBlob = p.ContentBlob
			result.ProviderItemID = p.ProviderToolItemID
		case p.TextLen() > 0:
			result.Output, result.OutputBlob = p.Text, p.TextBlob
		default:
			result.Output, result.OutputBlob = string(p.Content), p.ContentBlob
			if p.ContentBlob != nil {
				result.Output = ""
			}
			result.RawOutput = p.Content != nil || p.ContentBlob != nil
		}
		return aipapi.Item{Kind: aipapi.ItemKindToolResult, ID: nextID("tool-result"), Status: aipapi.ItemStatusCompleted, ToolResult: result}
	}
	for _, msg := range messages {
		if msg.Role == aipapi.RoleTool {
			for _, p := range msg.Parts {
				items = append(items, toolResultItem(p))
			}
			continue
		}
		var buf []aipapi.Part
		flush := func() {
			if len(buf) == 0 {
				return
			}
			items = append(items, aipapi.Item{Kind: aipapi.ItemKindMessage, ID: nextID("msg"), Status: aipapi.ItemStatusCompleted, Role: msg.Role, Content: fixturePartsToContentParts(buf)})
			buf = nil
		}
		for _, p := range msg.Parts {
			switch {
			case p.Kind == aipapi.PartJSON && p.ToolCallID != "" && p.ToolName != "":
				flush()
				arguments := string(p.Content)
				var customArgumentJSON string
				if p.CustomTool {
					customArgumentJSON = string(p.Content)
					var decoded string
					if err := json.Unmarshal(p.Content, &decoded); err == nil {
						arguments = decoded
					}
				}
				items = append(items, aipapi.Item{Kind: aipapi.ItemKindToolCall, ID: nextID("tool-call"), Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: p.ToolCallID, Name: p.ToolName, Arguments: arguments, CustomArgumentJSON: customArgumentJSON, CustomTool: p.CustomTool, ProviderItemID: p.ProviderToolItemID}})
			case p.Kind == aipapi.PartToolResult:
				flush()
				items = append(items, toolResultItem(p))
			default:
				buf = append(buf, p)
			}
		}
		flush()
	}
	return items
}

func fixturePartsToContentParts(parts []aipapi.Part) []aipapi.ContentPart {
	out := make([]aipapi.ContentPart, 0, len(parts))
	for _, p := range parts {
		switch p.Kind {
		case aipapi.PartText:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: p.Text, TextBlob: p.TextBlob})
		case aipapi.PartRefusal:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, Refusal: p.Text, RefusalBlob: p.TextBlob, ChatRefusalContent: p.ChatRefusalContent})
		case aipapi.PartImageRef:
			var ann *aipapi.AnnotationPart
			if len(p.Content) > 0 {
				ann = &aipapi.AnnotationPart{Type: "image_detail", Data: p.Content}
			}
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: p.ImageRef, ImageMIME: p.ImageMIME, Annotation: ann})
		case aipapi.PartFileRef:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: p.FileRef, FileMIME: p.FileMIME, FileName: p.FileName})
		case aipapi.PartReasoning:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: p.Reasoning})
		case aipapi.PartToolResult:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: p.Text, TextBlob: p.TextBlob})
		case aipapi.PartJSON:
			var ann *aipapi.AnnotationPart
			if len(p.Content) > 0 {
				ann = &aipapi.AnnotationPart{Type: "json_content", Data: p.Content}
			}
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: string(p.Content), Annotation: ann})
		default:
			if p.Text != "" {
				out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: p.Text})
			}
		}
	}
	return out
}

func assistantMsg(parts ...aipapi.Part) aipapi.Message {
	return aipapi.Message{
		Role:  aipapi.RoleAssistant,
		Parts: append([]aipapi.Part(nil), parts...),
	}
}

func redNotImplemented(t *testing.T, err error, msg string) {
	t.Helper()
	if errors.Is(err, reasoningpreservation.ErrNotImplemented) {
		t.Fatalf("RED: %s", msg)
	}
}

func newTestClock(t0 time.Time) (now func() time.Time, advance func(time.Duration)) {
	var mu sync.Mutex
	cur := t0
	return func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return cur
		}, func(d time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			cur = cur.Add(d)
		}
}

func mustOpaqueJSON(t *testing.T, raw string) json.RawMessage {
	t.Helper()
	b := json.RawMessage(raw)
	if !json.Valid(b) {
		t.Fatalf("invalid JSON opaque: %q", raw)
	}
	return append(json.RawMessage(nil), b...)
}

func jsonPart(content string) aipapi.Part {
	return aipapi.Part{
		Kind:    aipapi.PartJSON,
		Content: json.RawMessage(content),
	}
}

func boolPtr(v bool) *bool {
	return new(v)
}

func turnArtifact(id string, anchor [32]byte, reasoning ...reasoningpreservation.PlacedReasoning) reasoningpreservation.TurnArtifact {
	return reasoningpreservation.TurnArtifact{
		ID:             id,
		Anchor:         anchor,
		SourceBackend:  "src-backend",
		SourceModel:    "src-model",
		Reasoning:      append([]reasoningpreservation.PlacedReasoning(nil), reasoning...),
		CreatedAt:      time.Unix(1_700_000_000, 0).UTC(),
		ReasoningBytes: 128,
	}
}

func placedReasoning(before int, part aipapi.Part) reasoningpreservation.PlacedReasoning {
	return reasoningpreservation.PlacedReasoning{
		BeforeNonReasoningPart: before,
		Part:                   part,
	}
}

func decodeValidConfig(tb testing.TB, yamlBody string) reasoningpreservation.Config {
	tb.Helper()
	cfg, err := reasoningpreservation.DecodeConfig(mustYAML(tb, yamlBody))
	if err != nil {
		tb.Fatalf("DecodeConfig: %v", err)
	}
	return cfg
}

func decodeConfigExpectError(t *testing.T, yamlBody string) error {
	t.Helper()
	_, err := reasoningpreservation.DecodeConfig(mustYAML(t, yamlBody))
	redNotImplemented(t, err, "DecodeConfig validation must be implemented")
	return err
}

func newMemoryStore(t *testing.T, opts reasoningpreservation.StoreOptions) reasoningpreservation.TurnStore {
	t.Helper()
	st, err := reasoningpreservation.NewMemoryTurnStore(opts)
	redNotImplemented(t, err, "NewMemoryTurnStore must be implemented")
	if err != nil {
		t.Fatalf("NewMemoryTurnStore: %v", err)
	}
	return st
}
