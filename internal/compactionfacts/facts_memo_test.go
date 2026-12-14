package compactionfacts_test

import (
	"context"
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/compactionfacts"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// fakeCompactionMemoLookup serves staged facts by exact frame, with an
// optional per-index poison override. It records every consultation.
type fakeCompactionMemoLookup struct {
	byFrame map[string]compactionfacts.MemoFacts
	poison  map[int]compactionfacts.MemoFacts
	calls   int
}

func (l *fakeCompactionMemoLookup) CompactionItem(_ context.Context, index int, frame []byte) (compactionfacts.MemoFacts, bool) {
	l.calls++
	if facts, ok := l.poison[index]; ok {
		return facts, true
	}
	facts, ok := l.byFrame[string(frame)]
	return facts, ok
}

func stageCompactionFacts(t *testing.T, call aipapi.Call) (*fakeCompactionMemoLookup, []compactionfacts.DerivedCompactionItem) {
	t.Helper()
	collect := compactionfacts.NewItemMemo(context.Background(), nil, compactionfacts.CompactionMemoFormat, true)
	_, err := compactionfacts.ReadFactsWithMemo(call, collect)
	require.NoError(t, err)
	items := collect.DerivedItems()
	lookup := &fakeCompactionMemoLookup{byFrame: make(map[string]compactionfacts.MemoFacts, len(items))}
	for _, item := range items {
		require.True(t, item.HasFacts, "collected item must carry facts")
		lookup.byFrame[string(item.Frame)] = item.Facts
	}
	return lookup, items
}

func textItems(texts ...string) []aipapi.Item {
	items := make([]aipapi.Item, len(texts))
	for i, text := range texts {
		role := aipapi.RoleUser
		if i%2 == 1 {
			role = aipapi.RoleAssistant
		}
		items[i] = aipapi.Item{
			Kind: aipapi.ItemKindMessage, Role: role, Status: aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
		}
	}
	return items
}

func requireMemoEqualsCold(t *testing.T, call aipapi.Call, memo *compactionfacts.ItemMemo) compactionfacts.RequestFacts {
	t.Helper()
	want, err := compactionfacts.ReadFactsFromCall(call)
	require.NoError(t, err)
	got, err := compactionfacts.ReadFactsWithMemo(call, memo)
	require.NoError(t, err)
	require.Equal(t, want, got, "memo facts must be bit-identical to cold facts")
	require.Equal(t, compactionfacts.Digest(want, true), compactionfacts.Digest(got, true))

	wantDet, err := compactionfacts.ReadDetectorFactsFromCall(call)
	require.NoError(t, err)
	gotDet, err := compactionfacts.ReadDetectorFactsWithMemo(call, memo)
	require.NoError(t, err)
	require.Equal(t, wantDet.Summary(), gotDet.Summary(), "detector summary must match cold")
	require.Equal(t, wantDet.Hashes(), gotDet.Hashes(), "detector hashes must match cold")
	return got
}

// TestCompactionMemoEquivalenceAcrossTurnShapes proves feature-on memo
// reads (collect-only and staged-hit) produce identical facts to the cold
// path across append, edit, reorder, and blob-backed turns (requirements
// 1.1, 1.2, 3.2, 3.4, 4.1).
func TestCompactionMemoEquivalenceAcrossTurnShapes(t *testing.T) {
	base := aipapi.Call{Items: textItems("ordinary history one", "CONTEXT CHECKPOINT COMPACTION now", "tail entry")}
	base.Items[1].ToolCall = &aipapi.ToolCallItem{Name: "compact"}

	blobCall := boundedFactCall()
	source := &detectorFactSource{text: strings.Repeat("blob middle\n", 100)}
	blob, err := aipapi.NewContentBlob(source)
	require.NoError(t, err)
	blobCall.Items[11].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}

	legacy := aipapi.Call{
		Invocation:   aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions},
		Tools:        []aipapi.ToolDef{{Name: "lookup"}},
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("system context")}}},
		Items:        []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "first user turn"}}}, {Kind: aipapi.ItemKindMessage, ID: "m2", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ordinary reply with a session summary to preserve context"}}}},
	}

	rich := aipapi.Call{Items: []aipapi.Item{
		{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Status: aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "visible text", Summary: "part summary", Reasoning: &aipapi.ReasoningPart{Text: "reasoning context checkpoint"}},
				{Kind: aipapi.ContentPartText, Refusal: "refused text"},
			},
			ToolResult: &aipapi.ToolResultItem{Output: "tool output text", Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "result part text"}}},
			Reasoning:  &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Text: "item reasoning"}},
		},
		{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "following turn"}},
		},
	}}

	calls := map[string]aipapi.Call{
		"base":         base,
		"blob-backed":  blobCall,
		"legacy-mixed": legacy,
		"rich-fields":  rich,
		"empty":        {},
		"single-empty": {Items: textItems("")},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			collect := compactionfacts.NewItemMemo(context.Background(), nil, compactionfacts.CompactionMemoFormat, true)
			requireMemoEqualsCold(t, call, collect)
			require.Len(t, collect.DerivedItems(), len(aipapi.NormalizedItems(call)))

			lookup, _ := stageCompactionFacts(t, call)
			memo := compactionfacts.NewItemMemo(context.Background(), lookup, compactionfacts.CompactionMemoFormat, false)
			requireMemoEqualsCold(t, call, memo)
			if len(aipapi.NormalizedItems(call)) > 0 {
				require.Positive(t, lookup.calls, "staged memo must actually be consulted")
			}
		})
	}

	// Append, edit, and reorder turns against the base staging.
	staged, _ := stageCompactionFacts(t, base)
	appended := base
	appended.Items = append(append([]aipapi.Item{}, base.Items...), textItems("brand new turn")[0])
	edited := base
	edited.Items = append([]aipapi.Item{}, base.Items...)
	edited.Items[0].Content[0].Text = "edited first item"
	reordered := base
	reordered.Items = []aipapi.Item{base.Items[2], base.Items[0], base.Items[1]}
	for name, call := range map[string]aipapi.Call{"append": appended, "edit": edited, "reorder": reordered} {
		t.Run(name, func(t *testing.T) {
			memo := compactionfacts.NewItemMemo(context.Background(), staged, compactionfacts.CompactionMemoFormat, false)
			requireMemoEqualsCold(t, call, memo)
		})
	}
}

// TestCompactionMemoHitConsumesStagedValues proves a memo hit really
// supplies the per-item values: a poisoned staged item changes the item
// hash list, the estimated tokens, the tool count, and the start-rule
// evidence, while the prefix aggregate is rebuilt from the staged hashes.
func TestCompactionMemoHitConsumesStagedValues(t *testing.T) {
	call := aipapi.Call{Items: textItems("ordinary first item", "ordinary second item")}
	lookup, collected := stageCompactionFacts(t, call)
	codexBit, ok := compactionfacts.StartMarkerBit(compactionfacts.MarkerCodexCheckpoint)
	require.True(t, ok)
	var poisonHash [32]byte
	for i := range poisonHash {
		poisonHash[i] = 0xA5
	}
	lookup.poison = map[int]compactionfacts.MemoFacts{
		0: {Hash: poisonHash, RuneCount: 4001, ToolCallCount: 2, StartMarkerMask: codexBit},
	}
	memo := compactionfacts.NewItemMemo(context.Background(), lookup, compactionfacts.CompactionMemoFormat, false)
	got, err := compactionfacts.ReadFactsWithMemo(call, memo)
	require.NoError(t, err)

	require.Equal(t, poisonHash, got.ItemHashes[0])
	require.Equal(t, collected[1].Facts.Hash, got.ItemHashes[1], "unstaged item must come from its staged facts")
	wantRunes := int64(4001) + collected[1].Facts.RuneCount
	require.Equal(t, int(wantRunes/4), got.EstimatedTokens)
	require.Equal(t, 2+int(collected[1].Facts.ToolCallCount), got.ToolCount)
	require.True(t, got.StartRuleMatched)
	require.Equal(t, compactionfacts.RuleCodexLocalCheckpoint, got.StartRuleID)

	prefix := append(append([]byte{}, got.ItemHashes[0][:]...), got.ItemHashes[1][:]...)
	require.Equal(t, sha256.Sum256(prefix), got.PrefixHash, "prefix aggregate must fold the current (staged) hashes")
	require.Equal(t, got.ItemHashes[1], got.TailHashes[1])
}

// TestCompactionMemoMissOnMutation proves a changed item never reuses
// staged facts: the exact frame differs, the lookup misses, and the result
// is the cold result for the mutated call (requirements 1.2, 1.3, 3.4).
func TestCompactionMemoMissOnMutation(t *testing.T) {
	call := aipapi.Call{Items: textItems("original text", "second item")}
	lookup, _ := stageCompactionFacts(t, call)

	frameBefore, err := compactionfacts.ItemExactFrame(call.Items[0])
	require.NoError(t, err)
	mutated := call
	mutated.Items = append([]aipapi.Item{}, call.Items...)
	mutated.Items[0].Content[0].Text = "mutated text"
	frameAfter, err := compactionfacts.ItemExactFrame(mutated.Items[0])
	require.NoError(t, err)
	require.NotEqual(t, frameBefore, frameAfter)

	memo := compactionfacts.NewItemMemo(context.Background(), lookup, compactionfacts.CompactionMemoFormat, false)
	requireMemoEqualsCold(t, mutated, memo)

	// A tool-call appearing on a previously plain item is also a miss.
	withTool := call
	withTool.Items = append([]aipapi.Item{}, call.Items...)
	withTool.Items[0].ToolCall = &aipapi.ToolCallItem{Name: "late-tool"}
	requireMemoEqualsCold(t, withTool, memo)
}

// TestCompactionMemoMarkerBoundaries proves per-item marker masks combine
// to the full-call scan across item and field boundaries: markers split by
// a canonical field separator never match in either path, while markers
// inside one field (even split across chunks) match in both.
func TestCompactionMemoMarkerBoundaries(t *testing.T) {
	bigChunkText := strings.Repeat("x", 32*1024-5) + "context checkpoint compaction" + strings.Repeat("y", 64)

	for name, tc := range map[string]struct {
		call    aipapi.Call
		codex   bool
		matched bool
	}{
		"split across items": {
			call:  aipapi.Call{Items: textItems("context checkpo", "int compaction")},
			codex: false,
		},
		"split across fields in one item": {
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartText, Text: "contex"},
					{Kind: aipapi.ContentPartText, Text: "", Summary: "t checkpoint compaction"},
				},
			}}},
			codex: false,
		},
		"split across empty fields": {
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartText, Text: "context checkpoint "},
					{Kind: aipapi.ContentPartText, Text: ""},
					{Kind: aipapi.ContentPartText, Text: "compaction"},
				},
			}}},
			codex: false,
		},
		"marker in later item only": {
			call:    aipapi.Call{Items: textItems("ordinary opening", "now CONTEXT CHECKPOINT COMPACTION please")},
			codex:   true,
			matched: true,
		},
		"split across inline chunks": {
			call:    aipapi.Call{Items: textItems(bigChunkText)},
			codex:   true,
			matched: true,
		},
		"marker in tool result output": {
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
				ToolResult: &aipapi.ToolResultItem{Output: "CONTEXT CHECKPOINT COMPACTION"},
			}}},
			codex:   true,
			matched: true,
		},
		"marker in reasoning text": {
			call: aipapi.Call{Items: []aipapi.Item{{
				Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
				Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Text: "context checkpoint compaction"}},
			}}},
			codex:   true,
			matched: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			lookup, _ := stageCompactionFacts(t, tc.call)
			memo := compactionfacts.NewItemMemo(context.Background(), lookup, compactionfacts.CompactionMemoFormat, false)
			got := requireMemoEqualsCold(t, tc.call, memo)
			if tc.codex {
				require.True(t, got.StartRuleMatched)
				require.Equal(t, compactionfacts.RuleCodexLocalCheckpoint, got.StartRuleID)
			} else {
				require.NotEqual(t, compactionfacts.RuleCodexLocalCheckpoint, got.StartRuleID, "split marker must not match across field boundaries")
			}
			require.Equal(t, tc.matched, got.StartRuleMatched, "start-rule expectation for %s", name)
		})
	}
}

// TestCompactionMemoBlobChunkBoundaryAndErrors proves blob-backed items
// (including a marker crossing the 32 KiB read window) derive identical
// facts through the memo path, and unreadable blobs keep the cold error.
func TestCompactionMemoBlobChunkBoundaryAndErrors(t *testing.T) {
	text := strings.Repeat("x", 32*1024-9) + "context checkpoint compaction" + strings.Repeat("y", 128)
	source := &detectorFactSource{text: text}
	blob, err := aipapi.NewContentBlob(source)
	require.NoError(t, err)
	call := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}},
	}}}
	lookup, _ := stageCompactionFacts(t, call)
	memo := compactionfacts.NewItemMemo(context.Background(), lookup, compactionfacts.CompactionMemoFormat, false)
	got := requireMemoEqualsCold(t, call, memo)
	require.Equal(t, compactionfacts.RuleCodexLocalCheckpoint, got.StartRuleID)

	badBlob, err := aipapi.NewContentBlob(boundaryReadErrorSource("failed interior"))
	require.NoError(t, err)
	badCall := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: badBlob}},
	}}}
	_, err = compactionfacts.ReadFactsFromCall(badCall)
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	collect := compactionfacts.NewItemMemo(context.Background(), nil, compactionfacts.CompactionMemoFormat, true)
	gotFacts, err := compactionfacts.ReadFactsWithMemo(badCall, collect)
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.Empty(t, gotFacts)
}
