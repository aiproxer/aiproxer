package source

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/stretchr/testify/require"
)

// Characterization goldens for restoredWatermarkPrefix. wantDigest is the
// pre-port oracle digest (ProjectItemsToLegacyView -> legacyViewItems ->
// digestItems) captured before the ordered expansion replaced the legacy
// round trip; want is the exact predecessor-domain trajectory. A digest pin
// changes only when the canonical item schema intentionally changes (for
// example #2886 added the ReasoningPart ID/Status carriers, which are
// untagged and therefore serialized in the identity JSON). Any other digest
// divergence, or any restored-prefix mismatch, means a divergent expansion:
// do not re-pin here to make it pass.

type groupedPrefixCase struct {
	name          string
	call          aipapi.Call
	want          []aipapi.Item
	wantDigest    string
	representable bool
}

func envGroup(items []aipapi.Item, groupID string, origin aipapi.MessageOrigin, role aipapi.Role) []aipapi.Item {
	for i := range items {
		items[i].MessageEnvelope = &aipapi.MessageEnvelope{
			GroupID: groupID, Index: i, Count: len(items), Origin: origin, Role: role,
		}
	}
	return items
}

func derivedMsg(id string, role aipapi.Role, content ...aipapi.ContentPart) aipapi.Item {
	if content == nil {
		content = []aipapi.ContentPart{}
	}
	return aipapi.Item{
		Kind: aipapi.ItemKindMessage, ID: id, Status: aipapi.ItemStatusCompleted, Role: role, Content: content,
	}
}

func jsonPart(text string) aipapi.ContentPart {
	return aipapi.ContentPart{
		Kind: aipapi.ContentPartJSON, Text: text,
		Annotation: &aipapi.AnnotationPart{Type: "json_content", Data: jsoncodec.RawMessage(text)},
	}
}

func msgWithPart(id string, role aipapi.Role, part aipapi.ContentPart) aipapi.Item {
	return aipapi.Item{Kind: aipapi.ItemKindMessage, ID: id, Role: role, Content: []aipapi.ContentPart{part}}
}

func markedTextItem(groupID string) []aipapi.Item {
	return envGroup([]aipapi.Item{msgWithPart("m1", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "hi"})}, groupID, aipapi.MessageOriginMessages, aipapi.RoleUser)
}

func precedingToolCall() aipapi.Item {
	return aipapi.Item{Kind: aipapi.ItemKindToolCall, ID: "call1", ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "shell", Arguments: `{"x":1}`}}
}

func withPrecedingToolCall(items []aipapi.Item) []aipapi.Item {
	return append([]aipapi.Item{precedingToolCall()}, items...)
}

func toolResultDerived(parts ...aipapi.ContentPart) []aipapi.Item {
	return []aipapi.Item{
		derivedMsg("msg-0", aipapi.RoleAssistant, jsonPart(`{"x":1}`)),
		derivedMsg("msg-1", aipapi.RoleTool, parts...),
	}
}

func groupedPrefixCases(t *testing.T) []groupedPrefixCase {
	t.Helper()
	probeBlobText, _ := blobfixture.New(t, "tres-blob")
	probeBlobJSON, _ := blobfixture.New(t, `{"b":2}`)
	probeBlobSide, _ := blobfixture.New(t, "side-text")

	cases := []groupedPrefixCase{
		{
			name: "predecessor fixture",
			call: func() aipapi.Call {
				ordered, _ := groupedHistoryFixture(t)
				return ordered
			}(),
			want: []aipapi.Item{
				derivedMsg("inst-0", aipapi.RoleSystem, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "Active request instructions."}),
				derivedMsg("msg-0", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "Decision: retain the original history."}),
				derivedMsg("msg-1", aipapi.RoleAssistant,
					aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "before"},
					jsonPart(`{"value":1}`),
					jsonPart(`{"value":2}`),
					aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "after"}),
				derivedMsg("msg-2", aipapi.RoleTool, aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: "first result"}),
				derivedMsg("msg-3", aipapi.RoleTool, aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: "second result"}),
				derivedMsg("msg-4", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "continue"}),
			},
			wantDigest:    "3c2bb93df3852a1f7f1c5cd101bf4f66654cdb396498730918133e2affb39fc9",
			representable: true,
		},
		{
			name: "json annotation resynthesized",
			call: aipapi.Call{Items: envGroup([]aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "m1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartJSON, Text: `{"a":1}`, Annotation: &aipapi.AnnotationPart{Type: "custom", Data: jsoncodec.RawMessage("zzz")}},
					{Kind: aipapi.ContentPartText, Text: "hi"},
				}},
			}, "g-json", aipapi.MessageOriginMessages, aipapi.RoleUser)},
			want: []aipapi.Item{
				derivedMsg("msg-0", aipapi.RoleUser, jsonPart(`{"a":1}`), aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "hi"}),
			},
			wantDigest:    "86f9451930f4dd1ac31028bc47710bc0426971d56ce70e63f8d54d8a8b125f82",
			representable: true,
		},
		{
			name: "mixed content conversions",
			call: aipapi.Call{Items: envGroup([]aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "m1", Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartImageRef, ImageRef: "img1", ImageMIME: "image/png", Annotation: &aipapi.AnnotationPart{Type: "custom_type", Data: jsoncodec.RawMessage("detaildata")}},
					{Kind: aipapi.ContentPartImageRef, ImageRef: "img2", Annotation: &aipapi.AnnotationPart{Type: "x"}},
					{Kind: aipapi.ContentPartFileRef, FileRef: "file1", FileMIME: "application/pdf", FileName: "f.pdf", FileData: "inline-data"},
					{Kind: aipapi.ContentPartToolResult, TextBlob: probeBlobText},
					{Kind: aipapi.ContentPartText, TextBlob: probeBlobSide},
				}},
			}, "g-mixed", aipapi.MessageOriginMessages, aipapi.RoleAssistant)},
			want: []aipapi.Item{
				derivedMsg("msg-0", aipapi.RoleAssistant,
					aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: "img1", ImageMIME: "image/png", Annotation: &aipapi.AnnotationPart{Type: "image_detail", Data: jsoncodec.RawMessage("detaildata")}},
					aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: "img2"},
					aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: "file1", FileMIME: "application/pdf", FileName: "f.pdf"},
					aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, TextBlob: probeBlobText},
					aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: probeBlobSide}),
			},
			wantDigest:    "0ef470291626fd4894e914cfb5b28c3184c22c060dad696239564a31bc2ff343",
			representable: true,
		},
		{
			name: "json blob inlined",
			call: aipapi.Call{Items: envGroup([]aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "m1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartJSON, TextBlob: probeBlobJSON, Annotation: &aipapi.AnnotationPart{Type: "custom", Data: jsoncodec.RawMessage("q")}},
				}},
			}, "g-jsonblob", aipapi.MessageOriginMessages, aipapi.RoleUser)},
			want: []aipapi.Item{
				derivedMsg("msg-0", aipapi.RoleUser, jsonPart(`{"b":2}`)),
			},
			wantDigest:    "a98485cecd5a19c30a802f2f895739f8dfaf00bebd965fec7fe2343bee5a4409",
			representable: true,
		},
		{
			name: "toolcall folded into assistant group",
			call: aipapi.Call{Items: envGroup([]aipapi.Item{
				{Kind: aipapi.ItemKindMessage, ID: "m1", Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "calling"}}},
				{Kind: aipapi.ItemKindToolCall, ID: "t1", ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "work", Arguments: `{"x":1}`}},
			}, "g-call", aipapi.MessageOriginMessages, aipapi.RoleAssistant)},
			want: []aipapi.Item{
				derivedMsg("msg-0", aipapi.RoleAssistant, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "calling"}, jsonPart(`{"x":1}`)),
			},
			wantDigest:    "9f6f71386f28ccd6236e3152f1043bbc7a1aa70a2d8c5bf1b099bec4f9da85cc",
			representable: true,
		},
		{
			name: "custom toolcall uses argument json",
			call: aipapi.Call{Items: envGroup([]aipapi.Item{
				{Kind: aipapi.ItemKindToolCall, ID: "t1", ToolCall: &aipapi.ToolCallItem{CallID: "c9", Name: "free", Arguments: "freeform", CustomTool: true, CustomArgumentJSON: `"freeform"`}},
			}, "g-custom", aipapi.MessageOriginMessages, aipapi.RoleAssistant)},
			want: []aipapi.Item{
				derivedMsg("msg-0", aipapi.RoleAssistant, jsonPart(`"freeform"`)),
			},
			wantDigest:    "1689eb3b2bec179070988bbdf038765a1b506b6204ed58370333e62e12fe22e4",
			representable: true,
		},
		{
			name: "toolresult output",
			call: aipapi.Call{Items: withPrecedingToolCall(envGroup([]aipapi.Item{
				{Kind: aipapi.ItemKindToolResult, ID: "r1", ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "shell", Output: "out"}},
			}, "g-tr", aipapi.MessageOriginMessages, aipapi.RoleTool))},
			want:          toolResultDerived(aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: "out"}),
			wantDigest:    "30e764bcafa85c412cadcd30926d7a55297120c40a1b64b1baeb545fd4249399",
			representable: true,
		},
		{
			name: "toolresult raw output dropped",
			call: aipapi.Call{Items: withPrecedingToolCall(envGroup([]aipapi.Item{
				{Kind: aipapi.ItemKindToolResult, ID: "r1", ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "shell", Output: `{"r":1}`, RawOutput: true}},
			}, "g-trraw", aipapi.MessageOriginMessages, aipapi.RoleTool))},
			want:          toolResultDerived(aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: ""}),
			wantDigest:    "ecc579e7ccff804fbf90f15871155a2318d45b0fac752b8e4f8562801789a512",
			representable: true,
		},
		{
			name: "toolresult parts",
			call: aipapi.Call{Items: withPrecedingToolCall(envGroup([]aipapi.Item{
				{Kind: aipapi.ItemKindToolResult, ID: "r1", ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "shell", Parts: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartText, Text: "p1"},
					{Kind: aipapi.ContentPartText, TextBlob: probeBlobSide},
				}}},
			}, "g-trparts", aipapi.MessageOriginMessages, aipapi.RoleTool))},
			want: toolResultDerived(
				aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: "p1"},
				aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, TextBlob: probeBlobSide}),
			wantDigest:    "f2cfdb6bc3eb6546681306cdbda766b7068cc4e30b8cd5abb86ed1b1fbd6413c",
			representable: true,
		},
		{
			name: "toolresult empty",
			call: aipapi.Call{Items: withPrecedingToolCall(envGroup([]aipapi.Item{
				{Kind: aipapi.ItemKindToolResult, ID: "r1", ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "shell"}},
			}, "g-trempty", aipapi.MessageOriginMessages, aipapi.RoleTool))},
			want:          toolResultDerived(aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: ""}),
			wantDigest:    "ecc579e7ccff804fbf90f15871155a2318d45b0fac752b8e4f8562801789a512",
			representable: true,
		},
		{
			name: "instructions field plus enveloped instructions",
			call: aipapi.Call{
				Instructions: []aipapi.Message{
					{Role: aipapi.RoleSystem, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: "sys0"}}},
					{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{
						{Kind: aipapi.PartJSON, ToolCallID: "t1", ToolName: "n1", Content: jsoncodec.RawMessage(`{"i":1}`)},
						{Kind: aipapi.PartReasoning, Reasoning: &aipapi.ReasoningPart{Text: "think", Dialect: "d1"}},
						{Kind: aipapi.PartToolResult, ToolCallID: "c9", Text: "itres", Content: jsoncodec.RawMessage(`{"ignored":1}`)},
					}},
				},
				Items: append(
					envGroup([]aipapi.Item{
						{Kind: aipapi.ItemKindMessage, ID: "s1", Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "sys-env"}}},
					}, "g-inst", aipapi.MessageOriginInstructions, aipapi.RoleSystem),
					append([]aipapi.Item{
						{Kind: aipapi.ItemKindMessage, ID: "s2", Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "lead-sys"}}},
					}, envGroup([]aipapi.Item{
						{Kind: aipapi.ItemKindMessage, ID: "u1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}},
					}, "g-user", aipapi.MessageOriginMessages, aipapi.RoleUser)...)...),
			},
			want: []aipapi.Item{
				derivedMsg("inst-0", aipapi.RoleSystem, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "sys0"}),
				derivedMsg("inst-1", aipapi.RoleAssistant, jsonPart(`{"i":1}`),
					aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Text: "think", Dialect: "d1"}},
					aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: "itres"}),
				derivedMsg("inst-2", aipapi.RoleSystem, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "sys-env"}),
				derivedMsg("msg-0", aipapi.RoleSystem, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "lead-sys"}),
				derivedMsg("msg-1", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "hello"}),
			},
			wantDigest:    "2ec570c6b5dc6179511223b7aa2d1235627b96405271b633665395828c5c7e24",
			representable: true,
		},
		{
			name: "leading unmarked system developer",
			call: aipapi.Call{Items: append(
				[]aipapi.Item{
					{Kind: aipapi.ItemKindMessage, ID: "s1", Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "s1"}}},
					{Kind: aipapi.ItemKindMessage, ID: "d1", Role: aipapi.RoleDeveloper, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "d1"}}},
				},
				append(envGroup([]aipapi.Item{
					{Kind: aipapi.ItemKindMessage, ID: "u1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "u1"}}},
				}, "g-u", aipapi.MessageOriginMessages, aipapi.RoleUser),
					[]aipapi.Item{
						{Kind: aipapi.ItemKindMessage, ID: "s2", Role: aipapi.RoleSystem, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "s2"}}},
					}...)...)},
			want: []aipapi.Item{
				derivedMsg("inst-0", aipapi.RoleSystem, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "s1"}),
				derivedMsg("inst-1", aipapi.RoleDeveloper, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "d1"}),
				derivedMsg("msg-0", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "u1"}),
				derivedMsg("msg-1", aipapi.RoleSystem, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: "s2"}),
			},
			wantDigest:    "9127bfc60d40b7fe21bfd0ba6abbe160a7b438680538b1ec5933295ef7c834db",
			representable: true,
		},
	}
	unrepresentable := []struct {
		name string
		call aipapi.Call
	}{
		{"refusal part", aipapi.Call{Items: envGroup([]aipapi.Item{msgWithPart("m1", aipapi.RoleAssistant, aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, Refusal: "no"})}, "u-refusal", aipapi.MessageOriginMessages, aipapi.RoleAssistant)}},
		{"summary part", aipapi.Call{Items: envGroup([]aipapi.Item{msgWithPart("m1", aipapi.RoleAssistant, aipapi.ContentPart{Kind: aipapi.ContentPartSummary, Summary: "s"})}, "u-summary", aipapi.MessageOriginMessages, aipapi.RoleAssistant)}},
		{"video part", aipapi.Call{Items: envGroup([]aipapi.Item{msgWithPart("m1", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartVideoRef, VideoRef: "v1"})}, "u-video", aipapi.MessageOriginMessages, aipapi.RoleUser)}},
		{"annotation part", aipapi.Call{Items: envGroup([]aipapi.Item{msgWithPart("m1", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartAnnotation, Annotation: &aipapi.AnnotationPart{Type: "t", Data: jsoncodec.RawMessage(`{"a":1}`)}})}, "u-ann", aipapi.MessageOriginMessages, aipapi.RoleUser)}},
		{"assistant ref part", aipapi.Call{Items: envGroup([]aipapi.Item{msgWithPart("m1", aipapi.RoleAssistant, aipapi.ContentPart{Kind: aipapi.ContentPartAssistantRef, AssistantRef: "r1"})}, "u-asstref", aipapi.MessageOriginMessages, aipapi.RoleAssistant)}},
		{"extension part", aipapi.Call{Items: envGroup([]aipapi.Item{msgWithPart("m1", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartExtension, Extension: &aipapi.ExtensionContentPart{Type: "acme:part", Data: jsoncodec.RawMessage(`{"type":"acme:part"}`)}})}, "u-ext", aipapi.MessageOriginMessages, aipapi.RoleUser)}},
		{"reasoning part nonnil", aipapi.Call{Items: envGroup([]aipapi.Item{msgWithPart("m1", aipapi.RoleAssistant, aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{Text: "t", Dialect: "d1"}})}, "u-reaspart", aipapi.MessageOriginMessages, aipapi.RoleAssistant)}},
		{"reasoning item", aipapi.Call{Items: append(markedTextItem("u-mark"), aipapi.Item{Kind: aipapi.ItemKindReasoning, ID: "r1", Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Text: "t", Dialect: "d1"}}})}},
		{"item reference", aipapi.Call{Items: append(markedTextItem("u-mark2"), aipapi.Item{Kind: aipapi.ItemKindItemReference, ID: "r1", Reference: &aipapi.ItemReference{ID: "ref1"}})}},
		{"compaction item", aipapi.Call{Items: append(markedTextItem("u-mark3"), aipapi.Item{Kind: aipapi.ItemKindCompaction, ID: "c1", Compaction: &aipapi.CompactionItem{EncapsulatedID: "e1"}})}},
		{"phase", aipapi.Call{Items: append(markedTextItem("u-mark4"), aipapi.Item{Kind: aipapi.ItemKindMessage, ID: "m2", Role: aipapi.RoleAssistant, Phase: aipapi.AssistantPhaseCommentary, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ph"}}})}},
		{"semantic extension", aipapi.Call{SemanticExtensions: []aipapi.SemanticExtension{{Namespace: "acme", Type: "thing", Implementor: "proxy", Direction: aipapi.SemanticExtensionDirectionRequest, Presence: aipapi.SemanticExtensionValue, Data: jsoncodec.RawMessage(`{}`)}}, Items: markedTextItem("u-sem")}},
		{"file ref empty", aipapi.Call{Items: envGroup([]aipapi.Item{msgWithPart("m1", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileData: "data"})}, "u-file", aipapi.MessageOriginMessages, aipapi.RoleUser)}},
		{"toolcall invalid json", aipapi.Call{Items: envGroup([]aipapi.Item{{Kind: aipapi.ItemKindToolCall, ID: "t1", ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "work", Arguments: "not json"}}}, "u-args", aipapi.MessageOriginMessages, aipapi.RoleAssistant)}},
		{"toolresult parts nontext", aipapi.Call{Items: withPrecedingToolCall(envGroup([]aipapi.Item{{Kind: aipapi.ItemKindToolResult, ID: "r1", ToolResult: &aipapi.ToolResultItem{CallID: "c1", Name: "shell", Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, Text: `{"x":1}`}}}}}, "u-trparts", aipapi.MessageOriginMessages, aipapi.RoleTool))}},
		{"bogus content kind", aipapi.Call{Items: envGroup([]aipapi.Item{msgWithPart("m1", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartKind("bogus"), Text: "x"})}, "u-bogus", aipapi.MessageOriginMessages, aipapi.RoleUser)}},
		{"custom result gate", aipapi.Call{Items: withPrecedingToolCall(envGroup([]aipapi.Item{{Kind: aipapi.ItemKindToolResult, ID: "r1", ToolResult: &aipapi.ToolResultItem{CallID: "c1", CustomOutput: jsoncodec.RawMessage(`"x"`)}}}, "u-customres", aipapi.MessageOriginMessages, aipapi.RoleTool))}},
		{"json blob unreadable", aipapi.Call{Items: envGroup([]aipapi.Item{msgWithPart("m1", aipapi.RoleUser, aipapi.ContentPart{Kind: aipapi.ContentPartJSON, TextBlob: lyingJSONBlob()})}, "u-lyingblob", aipapi.MessageOriginMessages, aipapi.RoleUser)}},
		{"empty message content", aipapi.Call{Items: envGroup([]aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Role: aipapi.RoleUser}}, "u-emptymsg", aipapi.MessageOriginMessages, aipapi.RoleUser)}},
	}
	for _, u := range unrepresentable {
		cases = append(cases, groupedPrefixCase{name: u.name, call: u.call})
	}
	return cases
}

func lyingJSONBlob() *aipapi.ContentBlob {
	b, _ := aipapi.NewContentBlob(lyingBlob(`{"b":2}`))
	return b
}

type lyingBlob string

func (s lyingBlob) Len() int64       { return int64(len(s)) + 100 }
func (s lyingBlob) SHA256() [32]byte { return sha256.Sum256([]byte(s)) }
func (s lyingBlob) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(s))), nil
}

func TestGroupedPrefix(t *testing.T) {
	for _, tc := range groupedPrefixCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.representable {
				restored, h, err := restoredWatermarkPrefix(tc.call, HighWatermark{ItemCount: 1, Digest: strings.Repeat("0", 64)})
				require.NoError(t, err)
				require.Nil(t, restored)
				require.Nil(t, h)
				return
			}
			full, err := digestItems(tc.want)
			require.NoError(t, err)
			if tc.wantDigest != "" {
				require.Equal(t, tc.wantDigest, full, "golden digest drift")
			}
			for n := 1; n <= len(tc.want); n++ {
				prefixDigest, err := digestItems(tc.want[:n])
				require.NoError(t, err)
				restored, h, err := restoredWatermarkPrefix(tc.call, HighWatermark{ItemCount: n, Digest: prefixDigest})
				require.NoError(t, err)
				require.Equal(t, tc.want, restored, "prefix %d", n)
				require.Equal(t, prefixDigest, hex.EncodeToString(h.Sum(nil)), "prefix %d", n)
			}
			restored, _, err := restoredWatermarkPrefix(tc.call, HighWatermark{ItemCount: len(tc.want) + 1, Digest: full})
			require.NoError(t, err)
			require.Nil(t, restored)
			restored, _, err = restoredWatermarkPrefix(tc.call, HighWatermark{ItemCount: 0, Digest: full})
			require.NoError(t, err)
			require.Nil(t, restored)
		})
	}
}
