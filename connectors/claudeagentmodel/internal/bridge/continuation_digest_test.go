package bridge

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func continuationDigestFixture(tb testing.TB, size int) (aipapi.Call, PendingCall, ToolResult) {
	tb.Helper()
	call := aipapi.Call{
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("system")}}},
		Items:        []aipapi.Item{},
	}
	for i := range 200 {
		text := "user"
		if i%2 == 1 {
			text = "assistant"
		}
		call.Items = append(call.Items, aipapi.Item{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: strings.Repeat("x", size/200) + text}},
		})
	}
	base, err := VisiblePrefixDigest(call)
	if err != nil {
		tb.Fatal(err)
	}
	args := []byte(`{"path":"file.go"}`)
	prefix, err := extendItemPrefixWithCall(base, "reading", "call_digest", "read", args)
	if err != nil {
		tb.Fatal(err)
	}
	call.Items = append(call.Items,
		s3AssistantItem("reading"),
		s3ToolCallItem("call_digest", "read", string(args)),
		s3ToolResultItem("call_digest", "read", "result"),
	)
	return call, PendingCall{CallID: "call_digest", Name: "read", Prefix: prefix}, ToolResult{CallID: "call_digest", Text: "result"}
}

func TestMatchPendingContinuation_PreservesTranscriptOrderAndResult(t *testing.T) {
	call, pending, result := continuationDigestFixture(t, 4096)
	for _, text := range []string{"result", "changed result"} {
		call.Items[len(call.Items)-1].ToolResult.Output = text
		result.Text = text
		want, err := VisiblePrefixDigest(call)
		if err != nil {
			t.Fatal(err)
		}
		proof, err := MatchPendingContinuation(call, &pending, result)
		if err != nil {
			t.Fatal(err)
		}
		if proof.Prefix != pending.Prefix {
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
}

func TestMatchPendingContinuation_LegacyDigestNeverAcceptedAsItemDigest(t *testing.T) {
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
	pending := PendingCall{CallID: "call_item", Prefix: prefix}
	proof, err := MatchPendingContinuation(call, &pending, ToolResult{CallID: "call_item", Text: "result"})
	if err != nil || proof.Prefix != prefix || proof.TranscriptPrefix != transcript {
		t.Fatalf("item continuation changed: %v", err)
	}
	legacyDigest := sha256.Sum256([]byte("legacy message prefix digest"))
	legacyPending := PendingCall{CallID: "call_item", Prefix: legacyDigest}
	if _, err := MatchPendingContinuation(call, &legacyPending, ToolResult{CallID: "call_item", Text: "result"}); err == nil {
		t.Fatal("a legacy digest was accepted as an item digest")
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
	call, pending, result := continuationDigestFixture(b, 1<<20)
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
}

func TestItemParityProofReleasesExactAndNameOnly(t *testing.T) {
	args := []byte(`{"file_path":"x"}`)
	itemCall := s3ItemCall(s3UserItem("read the file"), s3AssistantItem("let me look"), s3ToolCallItem("call_1", "Read", string(args)), s3ToolResultItem("call_1", "Read", "contents"))
	itemPrefix, found, err := VisiblePrefixThroughCall(itemCall, "call_1")
	if err != nil || !found {
		t.Fatalf("item prefix: found=%v err=%v", found, err)
	}
	transcript, err := VisiblePrefixDigest(itemCall)
	if err != nil {
		t.Fatal(err)
	}
	itemPending := &PendingCall{CallID: "call_1", Name: "Read", Prefix: itemPrefix}
	proof, err := MatchPendingContinuation(itemCall, itemPending, ToolResult{CallID: "call_1", Text: "contents"})
	if err != nil || proof.Prefix != itemPrefix || proof.TranscriptPrefix != transcript {
		t.Fatalf("item parity exact-ID release: proof=%+v err=%v", proof, err)
	}
	byNameBase, err := VisiblePrefixDigest(s3ItemCall(s3UserItem("read the file")))
	if err != nil {
		t.Fatal(err)
	}
	byNamePrefix, err := extendItemPrefixWithCall(byNameBase, "let me look", "Read", "Read", args)
	if err != nil {
		t.Fatal(err)
	}
	argsDigestValue, err := argsDigest(args)
	if err != nil {
		t.Fatal(err)
	}
	geminiCall := s3GeminiItemContinuationFor("read the file", "let me look", "Read", string(args), "contents")
	geminiPending := &PendingCall{CallID: "toolu_01ABC", Name: "Read", PrefixByName: byNamePrefix, ArgsDigest: argsDigestValue}
	if _, err := MatchPendingContinuation(geminiCall, geminiPending, ToolResult{CallID: "gemini-call-1", Name: "Read", Text: "contents"}); err != nil {
		t.Fatalf("item parity name-only release: %v", err)
	}
	// The instruction envelope is part of the name-only item prefix: a Gemini
	// continuation carrying system instructions must reproduce the parked
	// by-name digest seeded with those instructions.
	instructions := []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("be helpful")}}}
	geminiInstrCall := geminiCall
	geminiInstrCall.Instructions = instructions
	instrFresh := s3ItemCall(s3UserItem("read the file"))
	instrFresh.Instructions = instructions
	instrBase, err := VisiblePrefixDigest(instrFresh)
	if err != nil {
		t.Fatal(err)
	}
	instrByName, err := extendItemPrefixWithCall(instrBase, "let me look", "Read", "Read", args)
	if err != nil {
		t.Fatal(err)
	}
	instrPending := &PendingCall{CallID: "toolu_01ABC", Name: "Read", PrefixByName: instrByName, ArgsDigest: argsDigestValue}
	if _, err := MatchPendingContinuation(geminiInstrCall, instrPending, ToolResult{CallID: "gemini-call-1", Name: "Read", Text: "contents"}); err != nil {
		t.Fatalf("item parity name-only release with instructions: %v", err)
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
	call.Items[len(call.Items)-1].ToolResult.Output = "changed result"
	changed, err := proof.Transcript(call)
	if err != nil {
		t.Fatal(err)
	}
	if changed == want {
		t.Fatal("name proof transcript ignored the trailing result content")
	}
}
