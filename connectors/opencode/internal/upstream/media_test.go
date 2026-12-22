package upstream

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Wire characterization (2601-02-01): an ordered item-authority call must
// produce the byte-identical request body as its legacy equivalent.

func TestTextOnlyRequestBuildersRejectMedia(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		call aipapi.Call
	}{
		{
			name: "image reference",
			call: aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartImageRef, ImageRef: "https://example.invalid/image.png"}}}}},
		},
		{
			name: "file reference",
			call: aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileRef: "https://example.invalid/document.pdf"}}}}},
		},
		{
			name: "video item",
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind:    aipapi.ItemKindMessage,
				Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartVideoRef, VideoRef: "https://example.invalid/video.mp4"}},
			}}},
		},
		{
			name: "tool result image part",
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind: aipapi.ItemKindToolResult,
				ToolResult: &aipapi.ToolResultItem{Parts: []aipapi.ContentPart{{
					Kind: aipapi.ContentPartImageRef, ImageRef: "https://example.invalid/tool-image.png",
				}}},
			}}},
		},
		{
			name: "tool result file part",
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind: aipapi.ItemKindToolResult,
				ToolResult: &aipapi.ToolResultItem{Parts: []aipapi.ContentPart{{
					Kind: aipapi.ContentPartFileRef, FileRef: "https://example.invalid/tool-file.pdf",
				}}},
			}}},
		},
		{
			name: "tool result video part",
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind: aipapi.ItemKindToolResult,
				ToolResult: &aipapi.ToolResultItem{Parts: []aipapi.ContentPart{{
					Kind: aipapi.ContentPartVideoRef, VideoRef: "https://example.invalid/tool-video.mp4",
				}}},
			}}},
		},
	} {
		for _, builder := range []struct {
			name  string
			build func(aipapi.Call) ([]byte, error)
		}{
			{name: "anthropic", build: func(c aipapi.Call) ([]byte, error) { return anthropicRequestBody(c, "claude", nil) }},
			{name: "gemini", build: func(c aipapi.Call) ([]byte, error) { return geminiRequestBody(c, nil) }},
		} {
			t.Run(tc.name+"/"+builder.name, func(t *testing.T) {
				t.Parallel()
				_, err := builder.build(tc.call)
				if err == nil || !strings.Contains(err.Error(), "unsupported canonical media") {
					t.Fatalf("error=%v, want explicit unsupported canonical media error", err)
				}
			})
		}
	}
}

func TestTextOnlyRequestBuilders_UnprojectableCallRejected(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "plan"}},
			{Kind: aipapi.ContentPartText, Text: "answer"},
		}},
	}}
	for _, builder := range []struct {
		name  string
		build func(aipapi.Call) ([]byte, error)
	}{
		{name: "anthropic", build: func(c aipapi.Call) ([]byte, error) { return anthropicRequestBody(c, "claude", nil) }},
		{name: "gemini", build: func(c aipapi.Call) ([]byte, error) { return geminiRequestBody(c, nil) }},
	} {
		t.Run(builder.name, func(t *testing.T) {
			t.Parallel()
			body, err := builder.build(call)
			if err == nil {
				t.Fatalf("must reject unprojectable call, got body %s", body)
			}
			if !strings.Contains(err.Error(), "opencode: project ordered call:") {
				t.Fatalf("error=%v, want opencode projection label", err)
			}
			var projErr *aipapi.ProjectionError
			if !errors.As(err, &projErr) {
				t.Fatalf("error=%v, want wrapped ProjectionError", err)
			}
		})
	}
}

func TestTextOnlyRequestBuilders_MediaErrorPrecedesProjection(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartImageRef, ImageRef: "https://example.invalid/image.png"}}},
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "plan"}},
			{Kind: aipapi.ContentPartText, Text: "answer"},
		}},
	}}
	for _, builder := range []struct {
		name  string
		build func(aipapi.Call) ([]byte, error)
	}{
		{name: "anthropic", build: func(c aipapi.Call) ([]byte, error) { return anthropicRequestBody(c, "claude", nil) }},
		{name: "gemini", build: func(c aipapi.Call) ([]byte, error) { return geminiRequestBody(c, nil) }},
	} {
		t.Run(builder.name, func(t *testing.T) {
			t.Parallel()
			_, err := builder.build(call)
			if err == nil || !strings.Contains(err.Error(), "unsupported canonical media") {
				t.Fatalf("error=%v, want media error to precede projection", err)
			}
			if strings.Contains(err.Error(), "project ordered call") {
				t.Fatalf("error=%v, media validation must run before projection", err)
			}
		})
	}
}

type trackedBlobSource struct {
	opens *int
	text  string
}

func (s trackedBlobSource) Len() int64 { return int64(len(s.text)) }

func (s trackedBlobSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.text)) }

func (s trackedBlobSource) Open() (io.ReadCloser, error) {
	*s.opens++
	return nil, errors.New("blob store unavailable")
}

func TestTextOnlyRequestBuilders_MediaErrorPrecedesBlobMaterialization(t *testing.T) {
	t.Parallel()

	for _, builder := range textOnlyBuilders() {
		t.Run(builder.name, func(t *testing.T) {
			t.Parallel()
			opens := 0
			blob, err := aipapi.NewContentBlob(trackedBlobSource{opens: &opens, text: "spilled hello"})
			if err != nil {
				t.Fatalf("message blob: %v", err)
			}
			call := aipapi.Call{Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}},
				{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartImageRef, ImageRef: "https://example.invalid/image.png"}}},
			}}
			body, err := builder.build(call)
			if err == nil || !strings.Contains(err.Error(), "unsupported canonical media") {
				t.Fatalf("error=%v, want media error to precede blob materialization (body %s)", err, body)
			}
			if opens != 0 {
				t.Fatalf("blob opened %d times before media rejection, want 0", opens)
			}
		})
	}
}

func textOnlyBuilders() []struct {
	name  string
	build func(aipapi.Call) ([]byte, error)
} {
	return []struct {
		name  string
		build func(aipapi.Call) ([]byte, error)
	}{
		{name: "anthropic", build: func(c aipapi.Call) ([]byte, error) { return anthropicRequestBody(c, "claude", nil) }},
		{name: "gemini", build: func(c aipapi.Call) ([]byte, error) { return geminiRequestBody(c, nil) }},
	}
}

func textMessageItem(id string, role aipapi.Role, text string) aipapi.Item {
	return aipapi.Item{Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: role, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}
}

type anthropicTextPayload struct {
	System   string `json:"system"`
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
}

type geminiTextPayload struct {
	SystemInstruction *struct {
		Parts []struct {
			Text string `json:"text"`
		} `json:"parts"`
	} `json:"systemInstruction"`
	Contents []struct {
		Role  string `json:"role"`
		Parts []struct {
			Text string `json:"text"`
		} `json:"parts"`
	} `json:"contents"`
}

type wantGeminiContent struct {
	role  string
	texts []string
}

func assertTextOnlyPayloads(t *testing.T, call aipapi.Call, wantSystem string, wantMessages [][2]string, wantContents []wantGeminiContent) {
	t.Helper()

	anthropicBody, err := anthropicRequestBody(call, "claude", nil)
	if err != nil {
		t.Fatalf("anthropic: %v", err)
	}
	var anthropic anthropicTextPayload
	if err := jsoncodec.Unmarshal(anthropicBody, &anthropic); err != nil {
		t.Fatalf("anthropic decode %s: %v", anthropicBody, err)
	}
	if anthropic.System != wantSystem {
		t.Fatalf("anthropic system=%q, want %q (body %s)", anthropic.System, wantSystem, anthropicBody)
	}
	if len(anthropic.Messages) != len(wantMessages) {
		t.Fatalf("anthropic messages=%+v, want %v (body %s)", anthropic.Messages, wantMessages, anthropicBody)
	}
	for i, want := range wantMessages {
		if got := anthropic.Messages[i]; got.Role != want[0] || got.Content != want[1] {
			t.Fatalf("anthropic message[%d]=%+v, want role=%q content=%q", i, got, want[0], want[1])
		}
	}

	geminiBody, err := geminiRequestBody(call, nil)
	if err != nil {
		t.Fatalf("gemini: %v", err)
	}
	var gemini geminiTextPayload
	if err := jsoncodec.Unmarshal(geminiBody, &gemini); err != nil {
		t.Fatalf("gemini decode %s: %v", geminiBody, err)
	}
	if wantSystem == "" {
		if gemini.SystemInstruction != nil {
			t.Fatalf("gemini systemInstruction=%+v, want none (body %s)", gemini.SystemInstruction, geminiBody)
		}
	} else if gemini.SystemInstruction == nil || len(gemini.SystemInstruction.Parts) != 1 || gemini.SystemInstruction.Parts[0].Text != wantSystem {
		t.Fatalf("gemini systemInstruction=%+v, want one part %q (body %s)", gemini.SystemInstruction, wantSystem, geminiBody)
	}
	if len(gemini.Contents) != len(wantContents) {
		t.Fatalf("gemini contents=%+v, want %+v (body %s)", gemini.Contents, wantContents, geminiBody)
	}
	for i, want := range wantContents {
		got := gemini.Contents[i]
		if got.Role != want.role || len(got.Parts) != len(want.texts) {
			t.Fatalf("gemini content[%d]=%+v, want role=%q texts=%v", i, got, want.role, want.texts)
		}
		for j, text := range want.texts {
			if got.Parts[j].Text != text {
				t.Fatalf("gemini content[%d].parts[%d]=%q, want %q", i, j, got.Parts[j].Text, text)
			}
		}
	}
}

// TestTextOnlyRequestBuilders_PreserveTurns pins the decoded wire payload of
// both builders for successful projections. Positional system/developer
// messages are explicit degradations: their text is preserved in the
// top-level system text (folding is logged), never dropped or reordered
// relative to the surviving turns.
func TestTextOnlyRequestBuilders_PreserveTurns(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		call         aipapi.Call
		wantSystem   string
		wantMessages [][2]string
		wantContents []wantGeminiContent
	}{
		{
			name: "instructions and turn order",
			call: aipapi.Call{
				Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("system instruction")}}},
				Items: []aipapi.Item{
					textMessageItem("m1", aipapi.RoleUser, "first"),
					textMessageItem("m2", aipapi.RoleAssistant, "reply"),
					textMessageItem("m3", aipapi.RoleUser, "second"),
				},
			},
			wantSystem:   "system instruction",
			wantMessages: [][2]string{{"user", "first"}, {"assistant", "reply"}, {"user", "second"}},
			wantContents: []wantGeminiContent{{"user", []string{"first"}}, {"model", []string{"reply"}}, {"user", []string{"second"}}},
		},
		{
			name: "system message after assistant folded to top-level system",
			call: aipapi.Call{
				Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("top instruction")}}},
				Items: []aipapi.Item{
					textMessageItem("m1", aipapi.RoleUser, "first"),
					textMessageItem("m2", aipapi.RoleAssistant, "reply"),
					textMessageItem("m3", aipapi.RoleSystem, "mid directive"),
					textMessageItem("m4", aipapi.RoleUser, "second"),
				},
			},
			wantSystem:   "top instruction\n\nmid directive",
			wantMessages: [][2]string{{"user", "first"}, {"assistant", "reply"}, {"user", "second"}},
			wantContents: []wantGeminiContent{{"user", []string{"first"}}, {"model", []string{"reply"}}, {"user", []string{"second"}}},
		},
		{
			name: "system message between user turns merged in gemini",
			call: aipapi.Call{
				Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("top instruction")}}},
				Items: []aipapi.Item{
					textMessageItem("m1", aipapi.RoleUser, "first"),
					textMessageItem("m2", aipapi.RoleSystem, "mid directive"),
					textMessageItem("m3", aipapi.RoleUser, "second"),
				},
			},
			wantSystem:   "top instruction\n\nmid directive",
			wantMessages: [][2]string{{"user", "first"}, {"user", "second"}},
			wantContents: []wantGeminiContent{{"user", []string{"first", "second"}}},
		},
		{
			name: "consecutive user turns",
			call: aipapi.Call{Items: []aipapi.Item{
				textMessageItem("m1", aipapi.RoleUser, "first"),
				textMessageItem("m2", aipapi.RoleUser, "second"),
			}},
			wantMessages: [][2]string{{"user", "first"}, {"user", "second"}},
			wantContents: []wantGeminiContent{{"user", []string{"first", "second"}}},
		},
		{
			name: "multipart whitespace preserved",
			call: aipapi.Call{Items: []aipapi.Item{
				multiPartTextMessageItem("m1", aipapi.RoleUser, "hello", " ", "world"),
				multiPartTextMessageItem("m2", aipapi.RoleUser, "line1", "\n", "line2"),
			}},
			wantMessages: [][2]string{{"user", "hello world"}, {"user", "line1\nline2"}},
			wantContents: []wantGeminiContent{{"user", []string{"hello world", "line1\nline2"}}},
		},
		{
			name: "developer message coerced to user",
			call: aipapi.Call{Items: []aipapi.Item{
				textMessageItem("m1", aipapi.RoleUser, "first"),
				textMessageItem("m2", aipapi.RoleDeveloper, "dev note"),
				textMessageItem("m3", aipapi.RoleUser, "second"),
			}},
			wantMessages: [][2]string{{"user", "first"}, {"user", "dev note"}, {"user", "second"}},
			wantContents: []wantGeminiContent{{"user", []string{"first", "dev note", "second"}}},
		},
		{
			name: "leading developer folded to system",
			call: aipapi.Call{Items: []aipapi.Item{
				textMessageItem("m1", aipapi.RoleDeveloper, "dev lead"),
				textMessageItem("m2", aipapi.RoleUser, "hello"),
			}},
			wantSystem:   "dev lead",
			wantMessages: [][2]string{{"user", "hello"}},
			wantContents: []wantGeminiContent{{"user", []string{"hello"}}},
		},
		{
			name: "consecutive assistant turns",
			call: aipapi.Call{Items: []aipapi.Item{
				textMessageItem("m1", aipapi.RoleUser, "q"),
				textMessageItem("m2", aipapi.RoleAssistant, "a1"),
				textMessageItem("m3", aipapi.RoleAssistant, "a2"),
				textMessageItem("m4", aipapi.RoleUser, "q2"),
			}},
			wantMessages: [][2]string{{"user", "q"}, {"assistant", "a1"}, {"assistant", "a2"}, {"user", "q2"}},
			wantContents: []wantGeminiContent{{"user", []string{"q"}}, {"model", []string{"a1", "a2"}}, {"user", []string{"q2"}}},
		},
		{
			name: "assistant first turn preserved",
			call: aipapi.Call{Items: []aipapi.Item{
				textMessageItem("m1", aipapi.RoleAssistant, "greeting"),
				textMessageItem("m2", aipapi.RoleUser, "hello"),
			}},
			wantMessages: [][2]string{{"assistant", "greeting"}, {"user", "hello"}},
			wantContents: []wantGeminiContent{{"model", []string{"greeting"}}, {"user", []string{"hello"}}},
		},
		{
			name: "blank turns omitted",
			call: aipapi.Call{
				Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("top instruction")}}},
				Items: []aipapi.Item{
					textMessageItem("m1", aipapi.RoleUser, "first"),
					multiPartTextMessageItem("m2", aipapi.RoleAssistant, " ", "\n"),
					textMessageItem("m3", aipapi.RoleSystem, "  "),
					textMessageItem("m4", aipapi.RoleAssistant, "reply"),
					textMessageItem("m5", aipapi.RoleDeveloper, "\t"),
					textMessageItem("m6", aipapi.RoleUser, "second"),
				},
			},
			wantSystem:   "top instruction",
			wantMessages: [][2]string{{"user", "first"}, {"assistant", "reply"}, {"user", "second"}},
			wantContents: []wantGeminiContent{{"user", []string{"first"}}, {"model", []string{"reply"}}, {"user", []string{"second"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertTextOnlyPayloads(t, tc.call, tc.wantSystem, tc.wantMessages, tc.wantContents)
		})
	}
}

func multiPartTextMessageItem(id string, role aipapi.Role, texts ...string) aipapi.Item {
	parts := make([]aipapi.ContentPart, 0, len(texts))
	for _, text := range texts {
		parts = append(parts, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: text})
	}
	return aipapi.Item{Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: role, Content: parts}
}

func TestTextOnlyRequestBuilders_UnsupportedInstructionAndRoleRejected(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		call aipapi.Call
		want string
	}{
		{
			name: "non-text instruction part",
			call: aipapi.Call{
				Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartJSON, Content: jsoncodec.RawMessage(`{}`)}}}},
				Items:        []aipapi.Item{textMessageItem("m1", aipapi.RoleUser, "hello")},
			},
			want: `unsupported instruction part "json"`,
		},
		{
			name: "tool role message",
			call: aipapi.Call{Items: []aipapi.Item{
				textMessageItem("m1", aipapi.RoleUser, "first"),
				textMessageItem("m2", aipapi.RoleTool, "tooltext"),
			}},
			want: `unsupported message role "tool"`,
		},
		{
			name: "empty tool role message",
			call: aipapi.Call{Items: []aipapi.Item{
				textMessageItem("m1", aipapi.RoleUser, "first"),
				textMessageItem("m2", aipapi.RoleTool, " "),
			}},
			want: `unsupported message role "tool"`,
		},
	} {
		for _, builder := range textOnlyBuilders() {
			t.Run(tc.name+"/"+builder.name, func(t *testing.T) {
				t.Parallel()
				body, err := builder.build(tc.call)
				if err == nil {
					t.Fatalf("must reject explicitly, got body %s", body)
				}
				if !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error=%v, want explicit %q rejection", err, tc.want)
				}
				if len(body) != 0 {
					t.Fatalf("body=%s, want no payload on rejection", body)
				}
			})
		}
	}
}

func TestTextOnlyRequestBuilders_NoUsableTurnRejected(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		call aipapi.Call
		want string
	}{
		{
			name: "instructions only without items",
			call: aipapi.Call{Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("system instruction")}}}},
			want: "no text messages",
		},
		{
			name: "empty call",
			call: aipapi.Call{},
			want: "no text messages",
		},
		{
			name: "whitespace only user turn",
			call: aipapi.Call{Items: []aipapi.Item{textMessageItem("m1", aipapi.RoleUser, "   ")}},
			want: "no text messages",
		},
		{
			name: "instructions with whitespace only user turn",
			call: aipapi.Call{
				Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("system instruction")}}},
				Items:        []aipapi.Item{textMessageItem("m1", aipapi.RoleUser, " \t\n")},
			},
			want: "no text messages",
		},
	} {
		for _, builder := range textOnlyBuilders() {
			t.Run(tc.name+"/"+builder.name, func(t *testing.T) {
				t.Parallel()
				body, err := builder.build(tc.call)
				if err == nil {
					t.Fatalf("must reject explicitly instead of fabricating a turn, got body %s", body)
				}
				if !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error=%v, want explicit %q rejection", err, tc.want)
				}
				if len(body) != 0 {
					t.Fatalf("body=%s, want no payload on rejection", body)
				}
			})
		}
	}
}

type blobTextSource struct{ text string }

func (s blobTextSource) Len() int64 { return int64(len(s.text)) }

func (s blobTextSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.text)) }

func (s blobTextSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(s.text)), nil
}

func TestTextOnlyRequestBuilders_BlobBackedTextPreserved(t *testing.T) {
	t.Parallel()

	blob, err := aipapi.NewContentBlob(blobTextSource{text: "spilled hello"})
	if err != nil {
		t.Fatalf("message blob: %v", err)
	}
	instrBlob, err := aipapi.NewContentBlob(blobTextSource{text: "spilled instruction"})
	if err != nil {
		t.Fatalf("instruction blob: %v", err)
	}
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: instrBlob}}}},
		Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}},
	}

	anthropicBody, err := anthropicRequestBody(call, "claude", nil)
	if err != nil {
		t.Fatalf("anthropic: %v", err)
	}
	var anthropic anthropicTextPayload
	if err := jsoncodec.Unmarshal(anthropicBody, &anthropic); err != nil {
		t.Fatalf("anthropic decode %s: %v", anthropicBody, err)
	}
	if anthropic.System != "spilled instruction" {
		t.Fatalf("anthropic system=%q, want %q (body %s)", anthropic.System, "spilled instruction", anthropicBody)
	}
	if len(anthropic.Messages) != 1 || anthropic.Messages[0].Role != "user" || anthropic.Messages[0].Content != "spilled hello" {
		t.Fatalf("anthropic messages=%+v, want one spilled hello user turn (body %s)", anthropic.Messages, anthropicBody)
	}

	geminiBody, err := geminiRequestBody(call, nil)
	if err != nil {
		t.Fatalf("gemini: %v", err)
	}
	var gemini geminiTextPayload
	if err := jsoncodec.Unmarshal(geminiBody, &gemini); err != nil {
		t.Fatalf("gemini decode %s: %v", geminiBody, err)
	}
	if gemini.SystemInstruction == nil || len(gemini.SystemInstruction.Parts) != 1 || gemini.SystemInstruction.Parts[0].Text != "spilled instruction" {
		t.Fatalf("gemini systemInstruction=%+v, want spilled instruction (body %s)", gemini.SystemInstruction, geminiBody)
	}
	if len(gemini.Contents) != 1 || gemini.Contents[0].Role != "user" || len(gemini.Contents[0].Parts) != 1 || gemini.Contents[0].Parts[0].Text != "spilled hello" {
		t.Fatalf("gemini contents=%+v, want one spilled hello user content (body %s)", gemini.Contents, geminiBody)
	}
}

func TestTextOnlyRequestBuilders_DegradationsLogged(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("top instruction")}}},
		Items: []aipapi.Item{
			textMessageItem("m1", aipapi.RoleUser, "first"),
			textMessageItem("m2", aipapi.RoleAssistant, " "),
			textMessageItem("m3", aipapi.RoleSystem, "mid directive"),
			textMessageItem("m4", aipapi.RoleDeveloper, "dev note"),
			textMessageItem("m5", aipapi.RoleUser, "second"),
		},
	}
	wantEvents := []string{
		"omitted blank text message",
		"system message folded into top-level system text",
		"developer message coerced to user wire role",
	}
	for _, builder := range []struct {
		name  string
		build func(aipapi.Call, *slog.Logger) ([]byte, error)
	}{
		{name: "anthropic", build: func(c aipapi.Call, l *slog.Logger) ([]byte, error) { return anthropicRequestBody(c, "claude", l) }},
		{name: "gemini", build: func(c aipapi.Call, l *slog.Logger) ([]byte, error) { return geminiRequestBody(c, l) }},
	} {
		t.Run(builder.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&buf, nil))
			body, err := builder.build(call, logger)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			if len(body) == 0 {
				t.Fatalf("body is empty")
			}
			for _, event := range wantEvents {
				if !strings.Contains(buf.String(), event) {
					t.Fatalf("log %q does not contain degradation %q (body %s)", buf.String(), event, body)
				}
			}
		})
	}
}

func TestTextOnlyRequestBuilders_CacheCarrierRejected(t *testing.T) {
	t.Parallel()

	auto, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTLDefault)
	if err != nil {
		t.Fatalf("automatic cache carrier: %v", err)
	}
	anchor, err := aipapi.NewOrderedCacheAnchor(string(aipapi.OrderedCacheScopeMessage), 0, 0, aipapi.AutomaticCacheTTLDefault, "hello")
	if err != nil {
		t.Fatalf("ordered cache anchor: %v", err)
	}
	ordered, err := aipapi.NewOrderedCacheBreakpoints([]aipapi.OrderedCacheAnchor{anchor})
	if err != nil {
		t.Fatalf("ordered cache carrier: %v", err)
	}

	for _, tc := range []struct {
		name string
		ext  aipapi.SemanticExtension
	}{
		{name: "automatic cache control", ext: auto},
		{name: "ordered cache breakpoints", ext: ordered},
	} {
		call := aipapi.Call{
			Items:              []aipapi.Item{textMessageItem("m1", aipapi.RoleUser, "hello")},
			SemanticExtensions: []aipapi.SemanticExtension{tc.ext},
		}
		for _, builder := range textOnlyBuilders() {
			t.Run(tc.name+"/"+builder.name, func(t *testing.T) {
				t.Parallel()
				body, err := builder.build(call)
				if err == nil {
					t.Fatalf("cache carrier must negotiate/fail explicitly, got body %s", body)
				}
				if !strings.Contains(err.Error(), "cache") {
					t.Fatalf("error=%v, want explicit cache rejection", err)
				}
				if len(body) != 0 {
					t.Fatalf("body=%s, want no payload on rejection", body)
				}
			})
		}
	}
}

func TestTextOnlyRequestBuilders_MalformedCacheCarrierRejected(t *testing.T) {
	t.Parallel()

	valid, err := aipapi.NewAutomaticCacheControl(aipapi.AutomaticCacheTTLDefault)
	if err != nil {
		t.Fatalf("automatic cache carrier: %v", err)
	}
	bogusTTL := valid
	bogusTTL.Data = []byte(`"bogus-ttl"`)
	wrongDirection := valid
	wrongDirection.Direction = aipapi.SemanticExtensionDirectionResponse

	for _, tc := range []struct {
		name string
		exts []aipapi.SemanticExtension
	}{
		{name: "bogus ttl data", exts: []aipapi.SemanticExtension{bogusTTL}},
		{name: "duplicate carrier", exts: []aipapi.SemanticExtension{valid, valid}},
		{name: "wrong direction", exts: []aipapi.SemanticExtension{wrongDirection}},
	} {
		call := aipapi.Call{
			Items:              []aipapi.Item{textMessageItem("m1", aipapi.RoleUser, "hello")},
			SemanticExtensions: tc.exts,
		}
		for _, builder := range textOnlyBuilders() {
			t.Run(tc.name+"/"+builder.name, func(t *testing.T) {
				t.Parallel()
				body, err := builder.build(call)
				if err == nil {
					t.Fatalf("malformed cache carrier must reject explicitly, got body %s", body)
				}
				if !strings.HasPrefix(err.Error(), "opencode:") {
					t.Fatalf("error=%v, want labeled opencode rejection", err)
				}
				if len(body) != 0 {
					t.Fatalf("body=%s, want no payload on rejection", body)
				}
			})
		}
	}
}

func TestTextOnlyRequestBuilders_NonTextPartRejected(t *testing.T) {
	t.Parallel()

	toolResultCall := aipapi.Call{Items: []aipapi.Item{
		textMessageItem("m1", aipapi.RoleUser, "first"),
		{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartToolResult, Text: "result"}}},
	}}
	toolCallCall := aipapi.Call{Items: []aipapi.Item{
		textMessageItem("m1", aipapi.RoleUser, "first"),
		{Kind: aipapi.ItemKindToolCall, ID: "t1", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call-1", Name: "lookup", Arguments: `{"q":"x"}`}},
	}}

	for _, tc := range []struct {
		name string
		call aipapi.Call
		want string
	}{
		{name: "tool result", call: toolResultCall, want: "tool_result"},
		{name: "tool call", call: toolCallCall, want: "json"},
	} {
		for _, builder := range textOnlyBuilders() {
			t.Run(tc.name+"/"+builder.name, func(t *testing.T) {
				t.Parallel()
				body, err := builder.build(tc.call)
				if err == nil {
					t.Fatalf("non-text part must fail explicitly instead of being dropped, got body %s", body)
				}
				if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "text-only") {
					t.Fatalf("error=%v, want explicit text-only rejection naming %q", err, tc.want)
				}
				if len(body) != 0 {
					t.Fatalf("body=%s, want no payload on rejection", body)
				}
			})
		}
	}
}

func TestTextOnlyRequestBuilders_ToolDefinitionsRejected(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Items: []aipapi.Item{textMessageItem("m1", aipapi.RoleUser, "hello")},
		Tools: []aipapi.ToolDef{{Name: "lookup", Description: "Look up a value", Parameters: jsoncodec.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)}},
	}
	for _, builder := range textOnlyBuilders() {
		t.Run(builder.name, func(t *testing.T) {
			t.Parallel()
			body, err := builder.build(call)
			if err == nil || !strings.Contains(err.Error(), "tool definitions") || !strings.Contains(err.Error(), "text-only route") {
				t.Fatalf("error=%v, want explicit tool-definition rejection instead of silent drop (body %s)", err, body)
			}
			if len(body) != 0 {
				t.Fatalf("body=%s, want no payload on rejection", body)
			}
		})
	}
}

func TestTextOnlyRequestBuildersAcceptText(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}}
	anthropicBody, err := anthropicRequestBody(call, "claude", nil)
	if err != nil {
		t.Fatalf("anthropic text request: %v", err)
	}
	if want := `{"max_tokens":4096,"messages":[{"content":"hello","role":"user"}],"model":"claude"}`; string(anthropicBody) != want {
		t.Fatalf("anthropic body=%s, want %s", anthropicBody, want)
	}
	geminiBody, err := geminiRequestBody(call, nil)
	if err != nil {
		t.Fatalf("gemini text request: %v", err)
	}
	if want := `{"contents":[{"parts":[{"text":"hello"}],"role":"user"}]}`; string(geminiBody) != want {
		t.Fatalf("gemini body=%s, want %s", geminiBody, want)
	}
}
