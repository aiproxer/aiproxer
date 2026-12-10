package bridge

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func continuationDigestFixture(tb testing.TB, size int, order string) (aipapi.Call, PendingCall, ToolResult) {
	tb.Helper()
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("system")}}},
	}
	for i := range 200 {
		role := aipapi.RoleUser
		if i%2 == 1 {
			role = aipapi.RoleAssistant
		}
		call.Messages = append(call.Messages, aipapi.Message{Role: role, Parts: []aipapi.Part{aipapi.TextPart(strings.Repeat("x", size/200))}})
	}
	base, err := VisiblePrefixDigest(call)
	if err != nil {
		tb.Fatal(err)
	}
	args := []byte(`{"path":"file.go"}`)
	prefix, err := ExtendPrefixWithCall(base, "reading", "call_digest", "read", args)
	if err != nil {
		tb.Fatal(err)
	}
	separate, err := extendPrefixWithSeparateText(base, "reading", "call_digest", "read", args)
	if err != nil {
		tb.Fatal(err)
	}
	part := aipapi.Part{Kind: aipapi.PartJSON, ToolCallID: "call_digest", ToolName: "read", Content: args}
	assistant := aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{part}}
	text := aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("reading")}}
	switch order {
	case "inline":
		assistant.Parts = append([]aipapi.Part{aipapi.TextPart("reading")}, part)
		call.Messages = append(call.Messages, assistant)
	case "separate":
		call.Messages = append(call.Messages, text, assistant)
	case "call-then-text":
		call.Messages = append(call.Messages, assistant, text)
	default:
		tb.Fatalf("unknown order %q", order)
	}
	call.Messages = append(call.Messages, aipapi.Message{Role: aipapi.RoleTool, Parts: []aipapi.Part{{
		Kind: aipapi.PartToolResult, ToolCallID: "call_digest", Text: "result",
	}}})
	return call, PendingCall{CallID: "call_digest", Name: "read", Prefix: prefix, PrefixSeparateText: separate}, ToolResult{CallID: "call_digest", Text: "result"}
}

func TestMatchPendingContinuation_PreservesTranscriptOrderAndResult(t *testing.T) {
	for _, order := range []string{"inline", "separate", "call-then-text"} {
		t.Run(order, func(t *testing.T) {
			call, pending, result := continuationDigestFixture(t, 4096, order)
			for _, text := range []string{"result", "changed result"} {
				call.Messages[len(call.Messages)-1].Parts[0].Text = text
				result.Text = text
				want, err := VisiblePrefixDigest(call)
				if err != nil {
					t.Fatal(err)
				}
				proof, err := MatchPendingContinuation(call, &pending, result)
				if err != nil {
					t.Fatal(err)
				}
				if proof.Prefix != pending.Prefix && proof.Prefix != pending.PrefixSeparateText {
					t.Fatal("proof lost parked-call authority")
				}
				if proof.TranscriptPrefix != want {
					t.Fatal("next-turn prefix lost actual transcript order or result")
				}
			}
			call.Instructions[0].Parts[0].Text = "tampered system"
			if _, err := MatchPendingContinuation(call, &pending, result); err == nil {
				t.Fatal("changed instructions authorized a parked call")
			}
		})
	}
}

func TestMatchPendingContinuation_ItemHistoryRetainsLegacyPendingProof(t *testing.T) {
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindToolCall, ToolCall: s3ToolCall("call_item", "read", []byte(`{}`))},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "call_item", Output: "result"}},
	}}
	prefix, found, err := VisiblePrefixThroughCall(call, "call_item")
	if err != nil || !found {
		t.Fatalf("fixture prefix: %v", err)
	}
	transcript, err := VisiblePrefixDigest(call)
	if err != nil {
		t.Fatal(err)
	}
	for _, separate := range []bool{false, true} {
		pending := PendingCall{CallID: "call_item", Prefix: prefix}
		if separate {
			pending.PrefixSeparateText, pending.Prefix = prefix, [32]byte{}
		}
		proof, err := MatchPendingContinuation(call, &pending, ToolResult{CallID: "call_item", Text: "result"})
		if err != nil || proof.Prefix != prefix || proof.TranscriptPrefix != transcript {
			t.Fatalf("separate=%t: item continuation changed: %v", separate, err)
		}
		if separate {
			pending.ItemAuthority = true
			if _, err := MatchPendingContinuation(call, &pending, ToolResult{CallID: "call_item", Text: "result"}); err == nil {
				t.Fatal("item-authoritative pending call accepted the legacy alternate prefix")
			}
		}
	}
}

func TestItemProofBindsInstructionEnvelope(t *testing.T) {
	call := s3ItemCall(s3UserItem("read the file"), s3AssistantItem("let me look"),
		s3ToolCallItem("toolu_01ABC", "Read", `{"file_path":"x"}`), s3ToolResultItem("toolu_01ABC", "Read", "contents"))
	unbound, found, err := VisiblePrefixThroughCall(call, "toolu_01ABC")
	if err != nil || !found || fmt.Sprintf("%x", unbound) != "5a644d37d8d2d290e35dd922cdb267029df952385fc58f6dd7c3427af353ae84" {
		t.Fatalf("no-envelope prefix changed: %x found=%t err=%v", unbound, found, err)
	}
	call.Instructions = []aipapi.Message{
		{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("keep the parked instruction")}},
		{Role: aipapi.RoleDeveloper, Parts: []aipapi.Part{aipapi.TextPart("second instruction")}},
	}
	prefix, found, err := VisiblePrefixThroughCall(call, "toolu_01ABC")
	if err != nil || !found {
		t.Fatalf("found=%t err=%v", found, err)
	}
	transcript, err := VisiblePrefixDigest(call)
	if err != nil {
		t.Fatal(err)
	}
	call.Instructions[0], call.Instructions[1] = call.Instructions[1], call.Instructions[0]
	changed, found, err := VisiblePrefixThroughCall(call, "toolu_01ABC")
	if err != nil || !found || changed == prefix || prefix == unbound {
		t.Fatalf("item prefix ignored envelope/order: found=%t err=%v", found, err)
	}
	changedTranscript, err := VisiblePrefixDigest(call)
	if err != nil || changedTranscript == transcript {
		t.Fatalf("whole item transcript ignored envelope order: %v", err)
	}
}

func BenchmarkContinuationProofAndTranscript(b *testing.B) {
	for _, order := range []string{"inline", "call-then-text"} {
		b.Run(order, func(b *testing.B) {
			call, pending, result := continuationDigestFixture(b, 1<<20, order)
			want, err := VisiblePrefixDigest(call)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				proof, err := MatchPendingContinuation(call, &pending, result)
				if err != nil || proof.TranscriptPrefix != want {
					b.Fatalf("continuation transcript mismatch: %v", err)
				}
			}
		})
	}
}

func BenchmarkItemContinuationLegacyAlternatePrefix(b *testing.B) {
	call := s3ItemCall()
	for range 200 {
		call.Items = append(call.Items, s3UserItem(strings.Repeat("x", (1<<20)/200)))
	}
	call.Items = append(call.Items, s3AssistantItem("reading"), s3ToolCallItem("call_item", "Read", "{}"), s3ToolResultItem("call_item", "Read", "result"))
	prefix, found, err := VisiblePrefixThroughCall(call, "call_item")
	if err != nil || !found {
		b.Fatalf("fixture prefix: %v", err)
	}
	want, err := VisiblePrefixDigest(call)
	if err != nil {
		b.Fatal(err)
	}
	pending := PendingCall{CallID: "call_item", PrefixSeparateText: prefix}
	result := ToolResult{CallID: "call_item", Text: "result"}
	b.ReportAllocs()
	for b.Loop() {
		proof, err := MatchPendingContinuation(call, &pending, result)
		if err != nil || proof.Prefix != prefix || proof.TranscriptPrefix != want {
			b.Fatalf("continuation proof mismatch: %v", err)
		}
	}
}

func TestNameProofTranscriptMatchesVisiblePrefix(t *testing.T) {
	call := s3NameOnlyContinuationFor(strings.Repeat("x", 1<<20), "reading", "Read", `{"path":"file.go"}`, "result")
	proof, shape, err := NameContinuation(call, "Read")
	if err != nil || shape != ContinuationReady {
		t.Fatalf("name continuation: shape=%v err=%v", shape, err)
	}
	want, err := VisiblePrefixDigest(call)
	if err != nil {
		t.Fatal(err)
	}
	got, err := proof.Transcript(call)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatal("name proof transcript lost the client-visible order or content")
	}
	call.Messages[len(call.Messages)-1].Parts[0].Text = "changed result"
	changed, err := proof.Transcript(call)
	if err != nil {
		t.Fatal(err)
	}
	if changed == want {
		t.Fatal("name proof transcript ignored the trailing result content")
	}
}
