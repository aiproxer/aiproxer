package bridge

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func itemPendingContinuation(t *testing.T, prompt, assistant, callID string) PendingCall {
	t.Helper()
	fresh := s3ItemCall(s3UserItem(prompt))
	before, err := VisiblePrefixDigest(fresh)
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := extendItemPrefixWithCall(before, assistant, callID, "Read", json.RawMessage(`{"file_path":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	return PendingCall{CallID: callID, Name: "Read", Prefix: prefix}
}

func itemContinuationCall(prompt, assistant, callID, result string) aipapi.Call {
	return s3ItemCall(
		s3UserItem(prompt),
		s3AssistantItem(assistant),
		s3ToolCallItem(callID, "Read", `{"file_path":"x"}`),
		s3ToolResultItem(callID, "Read", result),
	)
}

func TestS3_ItemContinuationProvesExactContinuation(t *testing.T) {
	t.Parallel()
	pending := itemPendingContinuation(t, "responses read", "let me look", "toolu_1")
	continuation := itemContinuationCall("responses read", "let me look", "toolu_1", "contents")
	results, ok := TrailingResults(continuation)
	if !ok || len(results) != 1 || results[0].CallID != "toolu_1" {
		t.Fatalf("trailing results=%+v ok=%v", results, ok)
	}
	if shape := ClassifyContinuation(continuation, "toolu_1"); shape != ContinuationReady {
		t.Fatalf("shape=%v", shape)
	}
	proof, err := MatchPendingContinuation(continuation, &pending, results[0])
	if err != nil {
		t.Fatalf("MatchPendingContinuation: %v", err)
	}
	if !PrefixesEqual(proof.Prefix, pending.Prefix) {
		t.Fatal("item continuation proof does not reproduce the parked prefix")
	}
}

func TestS3_ItemCallThenTextOrderProvesContinuation(t *testing.T) {
	t.Parallel()
	pending := itemPendingContinuation(t, "codex order", "let me look", "toolu_1")
	continuation := s3ItemCall(
		s3UserItem("codex order"),
		s3ToolCallItem("toolu_1", "Read", `{"file_path":"x"}`),
		s3AssistantItem("let me look"),
		s3ToolResultItem("toolu_1", "Read", "contents"),
	)
	if shape := ClassifyContinuation(continuation, "toolu_1"); shape != ContinuationCallThenText {
		t.Fatalf("shape=%v, want call-then-text", shape)
	}
	proof, err := MatchPendingContinuation(continuation, &pending, ToolResult{CallID: "toolu_1", Text: "contents"})
	if err != nil {
		t.Fatalf("MatchPendingContinuation: %v", err)
	}
	if !PrefixesEqual(proof.Prefix, pending.Prefix) {
		t.Fatal("call-then-text proof does not reproduce the parked prefix")
	}
	wantTranscript, err := VisiblePrefixDigest(continuation)
	if err != nil {
		t.Fatal(err)
	}
	if proof.TranscriptPrefix != wantTranscript {
		t.Fatal("call-then-text transcript lost the client-visible order")
	}

	tampered := s3ItemCall(
		s3UserItem("codex order"),
		s3ToolCallItem("toolu_1", "Read", `{"file_path":"x"}`),
		s3AssistantItem("let me read"),
		s3ToolResultItem("toolu_1", "Read", "contents"),
	)
	if _, err := MatchPendingContinuation(tampered, &pending, ToolResult{CallID: "toolu_1", Text: "contents"}); err == nil {
		t.Fatal("changed assistant text reproduced the parked prefix")
	}
	// The honest retry still releases after the tamper refusal.
	if _, err := MatchPendingContinuation(continuation, &pending, ToolResult{CallID: "toolu_1", Text: "contents"}); err != nil {
		t.Fatalf("honest retry after tamper refusal: %v", err)
	}
}

func TestS3_ItemToolOnlyPendingInjectedSuffixRefused(t *testing.T) {
	t.Parallel()
	base, err := VisiblePrefixDigest(s3ItemCall(s3UserItem("codex order")))
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := extendItemPrefixWithCall(base, "", "toolu_1", "Read", []byte(`{"file_path":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	pending := PendingCall{CallID: "toolu_1", Name: "Read", Prefix: prefix}
	injected := s3ItemCall(
		s3UserItem("codex order"),
		s3ToolCallItem("toolu_1", "Read", `{"file_path":"x"}`),
		s3AssistantItem("CLIENT_INJECTED"),
		s3ToolResultItem("toolu_1", "Read", "contents"),
	)
	if _, err := MatchPendingContinuation(injected, &pending, ToolResult{CallID: "toolu_1", Text: "contents"}); err == nil {
		t.Fatal("injected assistant suffix released a tool-only pending call")
	}
	honest := s3ItemCall(
		s3UserItem("codex order"),
		s3ToolCallItem("toolu_1", "Read", `{"file_path":"x"}`),
		s3ToolResultItem("toolu_1", "Read", "contents"),
	)
	if _, err := MatchPendingContinuation(honest, &pending, ToolResult{CallID: "toolu_1", Text: "contents"}); err != nil {
		t.Fatalf("honest retry after injected-suffix refusal: %v", err)
	}
}
