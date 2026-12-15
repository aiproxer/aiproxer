package acp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestSerializeTranscript_SingleUser(t *testing.T) {
	t.Parallel()
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("Hello")}},
	}
	got := serializeTranscript(msgs)
	if !strings.Contains(got, "Hello") {
		t.Fatalf("expected transcript to contain 'Hello', got: %s", got)
	}
	if strings.Contains(got, "Previous Context") {
		t.Fatal("single message should not have Previous Context")
	}
}

func TestSerializeTranscript_MultiTurn(t *testing.T) {
	t.Parallel()
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("First question")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("First answer")}},
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("Second question")}},
	}
	got := serializeTranscript(msgs)
	if !strings.Contains(got, "Previous Context") {
		t.Fatal("multi-turn should have Previous Context")
	}
	if !strings.Contains(got, "First question") {
		t.Fatal("missing first question")
	}
	if !strings.Contains(got, "First answer") {
		t.Fatal("missing first answer")
	}
	if !strings.Contains(got, "Second question") {
		t.Fatal("missing second question")
	}
}

func TestSerializeTranscript_NoUserMessage(t *testing.T) {
	t.Parallel()
	msgs := []aipapi.Message{
		{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("System prompt")}},
	}
	got := serializeTranscript(msgs)
	if !strings.Contains(got, "System prompt") {
		t.Fatalf("expected transcript to contain system prompt, got: %s", got)
	}
}

func TestSerializeTranscript_Empty(t *testing.T) {
	t.Parallel()
	got := serializeTranscript(nil)
	if got != "" {
		t.Fatalf("expected empty transcript, got: %s", got)
	}
}

func TestSerializeTranscriptTail(t *testing.T) {
	t.Parallel()
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("msg1")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("msg2")}},
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("msg3")}},
	}
	got := serializeTranscriptTail(msgs, 2)
	if !strings.Contains(got, "msg3") {
		t.Fatalf("expected tail to contain msg3, got: %s", got)
	}
	if strings.Contains(got, "msg1") {
		t.Fatal("tail should not contain msg1")
	}
}

func TestSerializeTranscriptTail_BeyondEnd(t *testing.T) {
	t.Parallel()
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("msg1")}},
	}
	got := serializeTranscriptTail(msgs, 5)
	if got != "" {
		t.Fatalf("expected empty tail, got: %s", got)
	}
}

func TestHashMessagesPrefix_Stable(t *testing.T) {
	t.Parallel()
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("world")}},
	}
	h1 := hashMessagesPrefix(msgs, 2)
	h2 := hashMessagesPrefix(msgs, 2)
	if h1 != h2 {
		t.Fatal("same messages should produce same hash")
	}
}

func TestHashMessagesPrefix_DifferentMessages(t *testing.T) {
	t.Parallel()
	msgs1 := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}},
	}
	msgs2 := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("goodbye")}},
	}
	h1 := hashMessagesPrefix(msgs1, 1)
	h2 := hashMessagesPrefix(msgs2, 1)
	if h1 == h2 {
		t.Fatal("different messages should produce different hashes")
	}
}

func TestHashMessagesPrefix_PartialHash(t *testing.T) {
	t.Parallel()
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("msg1")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("msg2")}},
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("msg3")}},
	}
	h1 := hashMessagesPrefix(msgs, 2)
	h2 := hashMessagesPrefix(msgs, 3)
	if h1 == h2 {
		t.Fatal("different prefix lengths should produce different hashes")
	}
}

func TestExtractLastUserMessage(t *testing.T) {
	t.Parallel()
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("first")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("reply")}},
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("second")}},
	}
	got := extractLastUserMessage(msgs)
	if got != "second" {
		t.Fatalf("got %q, want 'second'", got)
	}
}

func TestExtractLastUserMessage_NoUser(t *testing.T) {
	t.Parallel()
	msgs := []aipapi.Message{
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("reply")}},
	}
	got := extractLastUserMessage(msgs)
	if got != "" {
		t.Fatalf("expected empty, got %q", got)
	}
}

func TestComputeHistory_FreshProcess(t *testing.T) {
	t.Parallel()
	hc := &TranscriptHistoryCoordinator{}
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("hello")}},
	}
	result := hc.ComputeHistoryAndUserMessage(msgs, historyState{})
	if result.UserMessage == "" {
		t.Fatal("expected non-empty user message for fresh process")
	}
	if !strings.Contains(result.UserMessage, "hello") {
		t.Fatalf("expected message to contain 'hello', got: %s", result.UserMessage)
	}
	if result.HistoryState.messageCount != 1 {
		t.Fatalf("expected messageCount=1, got %d", result.HistoryState.messageCount)
	}
	if result.ResetNeeded {
		t.Fatal("fresh process must not request reset")
	}
}

func TestComputeHistory_AppendOnly(t *testing.T) {
	t.Parallel()
	hc := &TranscriptHistoryCoordinator{}
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("first")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("reply")}},
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("second")}},
	}
	priorState := historyState{
		messageCount: 2,
		prefixHash:   hashMessagesPrefix(msgs, 2),
	}
	result := hc.ComputeHistoryAndUserMessage(msgs, priorState)
	if !strings.Contains(result.UserMessage, "second") {
		t.Fatalf("expected tail to contain 'second', got: %s", result.UserMessage)
	}
	if strings.Contains(result.UserMessage, "first") {
		t.Fatal("append-only tail should not contain 'first'")
	}
	if result.HistoryState.messageCount != 3 {
		t.Fatalf("expected messageCount=3, got %d", result.HistoryState.messageCount)
	}
	if result.ResetNeeded {
		t.Fatal("append-only must not request reset")
	}
}

func TestComputeHistory_SameMessages(t *testing.T) {
	t.Parallel()
	hc := &TranscriptHistoryCoordinator{}
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("same question")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("same answer")}},
	}
	priorState := historyState{
		messageCount: 2,
		prefixHash:   hashMessagesPrefix(msgs, 2),
	}
	result := hc.ComputeHistoryAndUserMessage(msgs, priorState)
	// Same message count — should extract just the last user message.
	if result.UserMessage != "same question" {
		t.Fatalf("got %q, want 'same question'", result.UserMessage)
	}
	if result.HistoryState != priorState {
		t.Fatal("state should be unchanged for same messages")
	}
	if result.ResetNeeded {
		t.Fatal("same-messages retry must not request reset")
	}
}

func TestComputeHistory_Diverged(t *testing.T) {
	t.Parallel()
	hc := &TranscriptHistoryCoordinator{}
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("edited question")}},
		{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("answer")}},
	}
	// Prior state has a different prefix hash → divergence.
	priorState := historyState{
		messageCount: 2,
		prefixHash:   "different_hash_value_here",
	}
	result := hc.ComputeHistoryAndUserMessage(msgs, priorState)
	if !strings.Contains(result.UserMessage, "edited question") {
		t.Fatalf("expected full transcript on divergence, got: %s", result.UserMessage)
	}
	if result.HistoryState.messageCount != 2 {
		t.Fatalf("expected messageCount=2, got %d", result.HistoryState.messageCount)
	}
	if !result.ResetNeeded {
		t.Fatal("divergence must request reset")
	}
}

func TestComputeHistory_Shrunk(t *testing.T) {
	t.Parallel()
	hc := &TranscriptHistoryCoordinator{}
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("only one now")}},
	}
	// Prior state thought there were 3 messages — history shrank.
	priorState := historyState{
		messageCount: 3,
		prefixHash:   hashMessagesPrefix(msgs, 1), // correct hash but wrong count
	}
	result := hc.ComputeHistoryAndUserMessage(msgs, priorState)
	// len(messages) < n → should serialize full transcript and request reset.
	if !strings.Contains(result.UserMessage, "only one now") {
		t.Fatalf("expected full transcript on shrink, got: %s", result.UserMessage)
	}
	if !result.ResetNeeded {
		t.Fatal("shrink must request reset")
	}
}

func TestRoleLabel(t *testing.T) {
	t.Parallel()
	cases := []struct {
		role aipapi.Role
		want string
	}{
		{aipapi.RoleUser, "User"},
		{aipapi.RoleAssistant, "Assistant"},
		{aipapi.RoleSystem, "System"},
		{aipapi.RoleTool, "Tool"},
	}
	for _, c := range cases {
		if got := roleLabel(c.role); got != c.want {
			t.Errorf("roleLabel(%q) = %q, want %q", c.role, got, c.want)
		}
	}
}

func TestNewHistoryState(t *testing.T) {
	t.Parallel()
	msgs := []aipapi.Message{
		{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("test")}},
	}
	state := newHistoryState(msgs)
	if state.messageCount != 1 {
		t.Fatalf("messageCount = %d, want 1", state.messageCount)
	}
	if state.prefixHash == "" {
		t.Fatal("expected non-empty prefixHash")
	}
}

func TestFreshHistoryState_IsZero(t *testing.T) {
	t.Parallel()
	s := FreshHistoryState()
	if s.messageCount != 0 || s.prefixHash != "" {
		t.Fatalf("FreshHistoryState must be zero, got %+v", s)
	}
}

func TestPrepareTranscriptCall_NilReturnsNil(t *testing.T) {
	t.Parallel()
	if got := prepareTranscriptCall(nil, "anything"); got != nil {
		t.Fatalf("expected nil for nil orig, got %+v", got)
	}
}

func TestPrepareTranscriptCall_EmptyUserMessagePreservesMessages(t *testing.T) {
	t.Parallel()
	orig := &aipapi.Call{
		ID:           "c1",
		Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "no user here"}}}},
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("be brief")}}},
	}
	got := prepareTranscriptCall(orig, "")
	if len(got.Items) != len(orig.Items) {
		t.Fatalf("empty userMessage must preserve messages: got %d, want %d", len(got.Items), len(orig.Items))
	}
	if len(got.Instructions) != len(orig.Instructions) {
		t.Fatal("Instructions must be preserved")
	}
	if got.ID != orig.ID {
		t.Fatal("ID must be preserved")
	}
}

func TestPrepareTranscriptCall_NonEmptyReplacesWithSingleUserMessage(t *testing.T) {
	t.Parallel()
	orig := &aipapi.Call{
		ID:    "c2",
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "first"}}}, {Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "reply"}}}, {Kind: aipapi.ItemKindMessage, ID: "m3", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "second"}}}},
	}
	got := prepareTranscriptCall(orig, "Previous Context:\n\n**User:** first\n\n---\n\n**User:** second")
	// 2601-06A: the replacement is a single user message item (the prompt
	// mapper consumes the checked legacy view of it).
	if len(got.Items) != 1 {
		t.Fatalf("expected single replacement item, got %d", len(got.Items))
	}
	if got.Items[0].Kind != aipapi.ItemKindMessage || got.Items[0].Role != aipapi.RoleUser {
		t.Fatalf("expected user message item, got %+v", got.Items[0])
	}
	if len(got.Items[0].Content) != 1 || got.Items[0].Content[0].Kind != aipapi.ContentPartText {
		t.Fatalf("expected single text content part, got %+v", got.Items[0].Content)
	}
	if !strings.Contains(got.Items[0].Content[0].Text, "second") {
		t.Fatalf("expected transcript text in part, got %q", got.Items[0].Content[0].Text)
	}
	if got.ID != orig.ID {
		t.Fatal("ID must be preserved on transcript replacement")
	}
}

type countingHistoryHash struct {
	hash.Hash
	bytes int
}

func (h *countingHistoryHash) Write(p []byte) (int, error) {
	h.bytes += len(p)
	return h.Hash.Write(p)
}

func TestComputeHistory_HashesEachMessageOnce(t *testing.T) {
	h := &TranscriptHistoryCoordinator{}
	prior := []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("before")}}}
	state := newHistoryState(prior)
	for _, tc := range []struct {
		name, first, last string
		reset             bool
	}{
		{"append", "before", "after", false},
		{"edit", "edited", "after", true},
		{"retry", "before", "", false},
		{"shrink", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var messages []aipapi.Message
			var serialized string
			for _, text := range []string{tc.first, tc.last} {
				if text == "" {
					continue
				}
				messages = append(messages, aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(text)}})
				serialized += "user|text:" + text + "|\n"
			}
			counter := &countingHistoryHash{Hash: sha256.New()}
			got := h.computeHistoryAndUserMessage(messages, state, counter)
			digest := sha256.Sum256([]byte(serialized))
			if got.ResetNeeded != tc.reset || got.HistoryState.prefixHash != hex.EncodeToString(digest[:]) || got.HistoryState.messageCount != len(messages) || counter.bytes != len(serialized) {
				t.Fatalf("result=%+v bytes=%d want reset=%v bytes=%d digest=%x", got, counter.bytes, tc.reset, len(serialized), digest)
			}
		})
	}
}

func BenchmarkComputeHistoryAppend(b *testing.B) {
	for _, size := range []int{64 << 10, 1 << 20} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			messages := make([]aipapi.Message, 200)
			for i := range messages {
				messages[i] = aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart(strings.Repeat("x", size/len(messages)))}}
			}
			state := newHistoryState(messages[:199])
			h := &TranscriptHistoryCoordinator{}
			b.ReportAllocs()
			for b.Loop() {
				h.ComputeHistoryAndUserMessage(messages, state)
			}
		})
	}
}

// hashMessagesPrefix computes a stable SHA-256 hash of the first endExclusive
// messages, used for conversation-prefix divergence detection.
func hashMessagesPrefix(messages []aipapi.Message, endExclusive int) string {
	if endExclusive <= 0 || endExclusive > len(messages) {
		endExclusive = len(messages)
	}
	h := sha256.New()
	appendMessageHash(h, messages[:endExclusive])
	return hex.EncodeToString(h.Sum(nil))
}

// newHistoryState creates a history state from the full message list.
func newHistoryState(messages []aipapi.Message) historyState {
	return historyState{
		messageCount: len(messages),
		prefixHash:   hashMessagesPrefix(messages, len(messages)),
	}
}

// An item-authority original keeps its instructions on the transcript
// copy, and the caller's call is never mutated.
func TestPrepareTranscriptCall_ItemOriginal(t *testing.T) {
	t.Parallel()
	orig := &aipapi.Call{
		ID:           "item-1",
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("be brief")}}},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "first"}}},
			{Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "reply"}}},
		},
	}
	got := prepareTranscriptCall(orig, "transcript")
	if len(got.Items) != 1 || got.Items[0].Content[0].Text != "transcript" {
		t.Fatalf("transcript item = %+v", got.Items)
	}
	if len(got.Instructions) != 1 {
		t.Fatalf("instructions drifted: %d", len(got.Instructions))
	}
	if len(orig.Items) != 2 || len(orig.Instructions) != 1 {
		t.Fatal("caller call must not be modified")
	}
}
