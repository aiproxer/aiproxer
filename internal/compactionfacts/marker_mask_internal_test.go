package compactionfacts

import (
	"crypto/sha256"
	"io"
	"math/rand"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type maskBlobSource struct{ text string }

func (s maskBlobSource) Len() int64       { return int64(len(s.text)) }
func (s maskBlobSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.text)) }
func (s maskBlobSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(s.text)), nil
}

// requireMaskCombination proves the design's field-separated claim on one
// trajectory: OR-combining per-item start-marker masks, rune counts, tool
// counts and hashes equals the single full-call Builder scan exactly.
func requireMaskCombination(t *testing.T, items []aipapi.Item) {
	t.Helper()
	b := NewBuilder(aipapi.Operation(""), 0)
	for _, item := range items {
		if err := b.AddItem(item); err != nil {
			t.Fatalf("cold AddItem: %v", err)
		}
	}
	if _, err := b.Build(); err != nil {
		t.Fatalf("cold Build: %v", err)
	}
	var wantMask uint64
	for i, marker := range knownStartMarkers {
		if b.textMatcher.HasText(marker) {
			wantMask |= 1 << uint(i)
		}
	}

	var gotMask uint64
	var gotRunes int64
	var gotTools int64
	gotHashes := make([][32]byte, 0, len(items))
	for _, item := range items {
		facts, err := computeItemMemoFacts(item)
		if err != nil {
			t.Fatalf("computeItemMemoFacts: %v", err)
		}
		gotMask |= facts.StartMarkerMask
		gotRunes += facts.RuneCount
		gotTools += facts.ToolCallCount
		gotHashes = append(gotHashes, facts.Hash)
	}
	if gotMask != wantMask {
		t.Fatalf("per-item mask OR %064b != full-call mask %064b", gotMask, wantMask)
	}
	if gotRunes != int64(b.totalRunes) {
		t.Fatalf("per-item rune sum %d != full-call %d", gotRunes, b.totalRunes)
	}
	if gotTools != int64(b.toolCount) {
		t.Fatalf("per-item tool sum %d != full-call %d", gotTools, b.toolCount)
	}
	if len(gotHashes) != len(b.itemHashes) {
		t.Fatalf("hash count %d != %d", len(gotHashes), len(b.itemHashes))
	}
	for i := range gotHashes {
		if gotHashes[i] != b.itemHashes[i] {
			t.Fatalf("hash %d differs", i)
		}
	}
}

func maskTextItem(text string) aipapi.Item {
	return aipapi.Item{
		Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
		Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}},
	}
}

func TestMaskCombinationCraftedBoundaries(t *testing.T) {
	blob, err := aipapi.NewContentBlob(maskBlobSource{text: strings.Repeat("é", 16*1024-2) + " context checkpoint compaction "})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][]aipapi.Item{
		"none":               {},
		"split items":        {maskTextItem("context checkpo"), maskTextItem("int compaction")},
		"split items mid":    {maskTextItem("prefix context checkpoint compactio"), maskTextItem("n suffix")},
		"marker second item": {maskTextItem("ordinary"), maskTextItem("CONTEXT CHECKPOINT COMPACTION")},
		"marker at field end/start": {{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "context checkpoint compaction"},
				{Kind: aipapi.ContentPartText, Text: "context checkpoint compactio"},
			},
		}},
		"empty fields between": {{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "summar"},
				{Kind: aipapi.ContentPartText, Text: ""},
				{Kind: aipapi.ContentPartText, Text: "ize the checkpoint and context", Summary: ""},
			},
		}, maskTextItem("")},
		"blob multibyte chunk split": {{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}},
		}},
		"invalid utf8 fields": {
			maskTextItem(string([]byte{'a', 0xC3})),
			maskTextItem(string([]byte{0xA9, 'b', 0xFF, 0xFE})),
			maskTextItem("context checkpoint compaction " + string([]byte{0xE2, 0x82})),
		},
		"kelvin and case folding": {maskTextItem("CONTEXT CHECKPOINT COMPACTION Kelvin")},
		"tool result and reasoning fields": {{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Status: aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartText, Text: "contex", Reasoning: &aipapi.ReasoningPart{Text: "t checkpoint compaction"}},
			},
			ToolCall:   &aipapi.ToolCallItem{Name: "compact"},
			ToolResult: &aipapi.ToolResultItem{Output: "earlier context was compacted", Parts: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "more summary text"}}},
			Reasoning:  &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Text: "session summary preserve context"}},
		}},
	}
	for name, items := range cases {
		t.Run(name, func(t *testing.T) {
			requireMaskCombination(t, items)
		})
	}
}

// TestMaskCombinationSeededSequences sweeps deterministic pseudo-random
// trajectories built from marker fragments, field shapes, multibyte and
// invalid UTF-8 text, proving the OR-combination on every trajectory.
func TestMaskCombinationSeededSequences(t *testing.T) {
	fragments := []string{
		"", "ordinary ", "context", " checkpoint", " compaction", "CONTEXT CHECKPOINT COMPACTION",
		"summar", "ize", "session summary", "preserve", "K", "é", "context checkpoint compactio", "n",
		"<conversation>", "objective", "work state", "text only", string([]byte{0xC3}), string([]byte{0xA9}),
		string([]byte{0xFF, 'x'}), "\n", "checkpoint",
	}
	rng := rand.New(rand.NewSource(20261209))
	for seq := 0; seq < 300; seq++ {
		nItems := rng.Intn(7)
		items := make([]aipapi.Item, 0, nItems)
		for i := 0; i < nItems; i++ {
			nParts := rng.Intn(4)
			parts := make([]aipapi.ContentPart, 0, nParts)
			for p := 0; p < nParts; p++ {
				part := aipapi.ContentPart{Kind: aipapi.ContentPartText}
				part.Text = fragments[rng.Intn(len(fragments))] + fragments[rng.Intn(len(fragments))]
				if rng.Intn(3) == 0 {
					part.Summary = fragments[rng.Intn(len(fragments))]
				}
				if rng.Intn(4) == 0 {
					part.Refusal = fragments[rng.Intn(len(fragments))]
				}
				if rng.Intn(4) == 0 {
					part.Reasoning = &aipapi.ReasoningPart{Text: fragments[rng.Intn(len(fragments))]}
				}
				parts = append(parts, part)
			}
			item := aipapi.Item{
				Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
				Content: parts,
			}
			if rng.Intn(4) == 0 {
				item.ToolCall = &aipapi.ToolCallItem{Name: "tool"}
			}
			if rng.Intn(4) == 0 {
				item.ToolResult = &aipapi.ToolResultItem{
					Output: fragments[rng.Intn(len(fragments))],
					Parts:  []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: fragments[rng.Intn(len(fragments))]}},
				}
			}
			if rng.Intn(5) == 0 {
				item.Reasoning = &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{Text: fragments[rng.Intn(len(fragments))]}}
			}
			items = append(items, item)
		}
		requireMaskCombination(t, items)
	}
}
