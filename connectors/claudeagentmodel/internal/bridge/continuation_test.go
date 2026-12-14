package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestToolResults_ItemAuthority(t *testing.T) {
	t.Parallel()
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindToolCall, ToolCall: s3ToolCall("call_1", "Read", json.RawMessage(`{"file_path":"x"}`))},
		{Kind: aipapi.ItemKindToolResult, ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Name: "Read", Output: "done"}},
	}}
	results := ToolResults(call)
	if len(results) != 1 || results[0].CallID != "call_1" || results[0].Text != "done" {
		t.Fatalf("results=%+v", results)
	}
	if text, err := results[0].Content(); err != nil || text != "done" {
		t.Fatalf("text=%q err=%v", text, err)
	}
}

func TestToolResultContent_PreservesExactJSONAndRefusesMultimodal(t *testing.T) {
	t.Parallel()
	structured := ToolResult{CallID: "id", JSON: json.RawMessage(`{"b":1,"a": 2}`)}
	text, err := structured.Content()
	if err != nil || text != `{"a":2,"b":1}` {
		t.Fatalf("text=%q err=%v", text, err)
	}
	if _, err := (ToolResult{CallID: "id", Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartImageRef}}}).Content(); !errors.Is(err, aipapi.ErrCapabilityReject) {
		t.Fatalf("multimodal err=%v", err)
	}
	if text, err := (ToolResult{CallID: "id"}).Content(); err != nil || text != "" {
		t.Fatalf("empty text=%q err=%v", text, err)
	}
}

func TestVisiblePrefix_MatchesTheEchoedToolCall(t *testing.T) {
	t.Parallel()
	fresh := s3ItemCall(s3UserItem("read the file"))
	before, err := VisiblePrefixDigest(fresh)
	if err != nil {
		t.Fatal(err)
	}
	committed, err := extendItemPrefixWithCall(before, "", "toolu_01", "Read", json.RawMessage(`{"file_path":"x"}`))
	if err != nil {
		t.Fatal(err)
	}

	continuation := s3ItemCall(
		s3UserItem("read the file"),
		// Wire whitespace and key order may differ; the canonical content is
		// the same call.
		s3ToolCallItem("toolu_01", "Read", `{ "file_path" : "x" }`),
		s3ToolResultItem("toolu_01", "Read", "contents"),
	)
	got, found, err := VisiblePrefixThroughCall(continuation, "toolu_01")
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if !PrefixesEqual(got, committed) {
		t.Fatal("the echoed tool call must reproduce the committed prefix")
	}

	reordered := s3ItemCall(
		s3ToolCallItem("toolu_01", "Read", `{"file_path":"x"}`),
		s3UserItem("read the file"),
		s3ToolResultItem("toolu_01", "Read", "contents"),
	)
	if _, found, _ := VisiblePrefixThroughCall(reordered, "toolu_01"); !found {
		// The call is still present but the ordered digest differs.
		t.Fatal("expected the call to be found in the reordered transcript")
	} else if prefix, _, _ := VisiblePrefixThroughCall(reordered, "toolu_01"); PrefixesEqual(prefix, committed) {
		t.Fatal("a reordered transcript must not reproduce the committed prefix")
	}

	omitted := s3ItemCall(
		s3UserItem("read the file"),
		s3ToolResultItem("toolu_01", "Read", "contents"),
	)
	if _, found, _ := VisiblePrefixThroughCall(omitted, "toolu_01"); found {
		t.Fatal("an omitted assistant tool call must not match")
	}
}

func TestVisiblePrefix_ChangedArgumentsDoNotMatch(t *testing.T) {
	t.Parallel()
	fresh := s3ItemCall(s3UserItem("read the file"))
	before, err := VisiblePrefixDigest(fresh)
	if err != nil {
		t.Fatal(err)
	}
	committed, err := extendItemPrefixWithCall(before, "", "toolu_01", "Read", json.RawMessage(`{"file_path":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	tampered := s3ItemCall(
		s3UserItem("read the file"),
		s3ToolCallItem("toolu_01", "Read", `{"file_path":"/etc/passwd"}`),
	)
	got, found, err := VisiblePrefixThroughCall(tampered, "toolu_01")
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if PrefixesEqual(got, committed) {
		t.Fatal("changed arguments must not reproduce the committed prefix")
	}
}

func TestCanonicalJSON_IsOrderInsensitive(t *testing.T) {
	t.Parallel()
	first, err := canonicalJSON(json.RawMessage(`{"b":1,"a":[true,null]}`))
	if err != nil {
		t.Fatal(err)
	}
	second, err := canonicalJSON(json.RawMessage(`{ "a": [true, null], "b": 1 }`))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatalf("first=%s second=%s", first, second)
	}
	if _, err := canonicalJSON(json.RawMessage(`{`)); err == nil {
		t.Fatal("expected invalid JSON rejection")
	}
	if _, err := canonicalJSON(nil); err != nil {
		t.Fatal(err)
	}
}

func TestClassifyContinuation(t *testing.T) {
	t.Parallel()
	user := s3UserItem("go")
	assistant := s3ToolCallItem("toolu_01", "Read", `{}`)
	result := s3ToolResultItem("toolu_01", "Read", "done")
	call := s3ItemCall(user, assistant, result)

	trailing, ok := TrailingResults(call)
	if !ok || len(trailing) != 1 || trailing[0].CallID != "toolu_01" {
		t.Fatalf("trailing=%+v ok=%v", trailing, ok)
	}
	if shape := ClassifyContinuation(call, "toolu_01"); shape != ContinuationReady {
		t.Fatalf("shape=%v", shape)
	}
	// A mismatched id is not a continuation for that id, but the trailing group is
	// still a single result the caller must classify.
	if _, ok := TrailingResults(call); !ok {
		t.Fatal("the trailing result group must be detected")
	}
	if shape := ClassifyContinuation(call, "toolu_other"); shape != ContinuationNoCall {
		t.Fatalf("foreign shape=%v", shape)
	}

	// A separate user item between the committed call and its result is not a
	// clean suffix; the suffix contains content that cannot be dropped.
	intervening := s3ItemCall(user, assistant, s3UserItem("also check this"), result)
	if trailing, ok := TrailingResults(intervening); !ok || len(trailing) != 1 {
		t.Fatalf("intervening trailing=%+v ok=%v", trailing, ok)
	}
	if shape := ClassifyContinuation(intervening, "toolu_01"); shape != ContinuationMixed {
		t.Fatalf("intervening shape=%v", shape)
	}

	// Assistant text after the call (with none before it) is the Codex
	// call-then-text serialization, bound by the exact item prefix proof.
	afterCall := s3ItemCall(user, assistant, s3AssistantItem("also check this"), result)
	if shape := ClassifyContinuation(afterCall, "toolu_01"); shape != ContinuationCallThenText {
		t.Fatalf("after-call shape=%v", shape)
	}

	// Content after the result is a new turn, not a continuation.
	after := s3ItemCall(user, assistant, result, s3UserItem("next"))
	if _, ok := TrailingResults(after); ok {
		t.Fatal("content after the result must not be a trailing result group")
	}

	// Two occurrences of the same opaque call id cannot establish one authority.
	duplicate := s3ItemCall(user, assistant, s3AssistantItem("INJECTED-VISIBLE-TEXT"), s3ToolCallItem("toolu_01", "Read", `{}`), result)
	if trailing, ok := TrailingResults(duplicate); !ok || len(trailing) != 1 {
		t.Fatalf("duplicate trailing=%+v ok=%v", trailing, ok)
	}
	if shape := ClassifyContinuation(duplicate, "toolu_01"); shape != ContinuationDuplicate {
		t.Fatalf("duplicate shape=%v", shape)
	}
	if _, found, err := VisiblePrefixThroughCall(duplicate, "toolu_01"); err != nil || found {
		t.Fatalf("duplicate prefix found=%v err=%v", found, err)
	}

	// Two results in the trailing group are a parallel submission.
	two := s3ItemCall(user, assistant, result, s3ToolResultItem("toolu_02", "Read", "b"))
	if trailing, ok := TrailingResults(two); !ok || len(trailing) != 2 {
		t.Fatalf("two trailing=%+v ok=%v", trailing, ok)
	}
	if shape := ClassifyContinuation(two, "toolu_01"); shape != ContinuationMixed {
		t.Fatalf("two-result shape=%v", shape)
	}
}

func TestLookup_FreshHostSessionFallsBackToTheExactCallID(t *testing.T) {
	t.Parallel()
	admission := &countingAdmission{limit: 4}
	m := NewManager(admission, 5*time.Second, time.Minute, 5*time.Second, time.Now)
	turn, err := m.Start(context.Background(), toolTestLocation(t), toolTestRuntime(t, ""), TurnRequest{
		RequestID: "req-1", Prompt: "read the file", Catalog: toolTestCatalog(t, "Read"),
		SessionKey: "host-session-1", Prefix: firstTextPrefix(t, freshCall("read the file")), PendingTTL: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := drainTurn(t, turn); err != nil {
		t.Fatal(err)
	}
	_ = turn.Close()
	// A different host-issued id must not hide the only matching pending call; the
	// exact-ID and prefix proof still guard the release.
	if _, err := m.Lookup("toolu_01ABC", "host-session-2"); err != nil {
		t.Fatalf("fresh host session blocked the stateless proof: %v", err)
	}
	if _, err := m.Lookup("toolu_OTHER", "host-session-3"); err == nil {
		t.Fatal("a foreign call id must not resolve")
	}
	_ = m.Close()
}
