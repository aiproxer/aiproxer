package compactionfacts

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"strconv"
	"strings"
	"sync"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// CompactionMemoFormat is the slot format identity for per-item compaction
// facts staged by callers. A staged slot is usable only under this format
// (possibly epoch-qualified by the detector turn view) and an exact frame
// for the current item; the runtime adapter binds it to the leaf-1
// prefixreuse memo slot.
const CompactionMemoFormat = "compactionfacts/item/v1"

// MemoFacts holds the exact per-item compaction facts for one item: the
// canonical item hash, the UTF-8 rune count contributed by the item's text
// fields, the item's tool-call count, and the known-start-marker bitmask
// over knownStartMarkers (field-separated per item).
type MemoFacts struct {
	Hash            [32]byte
	RuneCount       int64
	ToolCallCount   int64
	StartMarkerMask uint64
}

// MemoLookup supplies staged per-item compaction facts by exact frame. The
// runtime binds the leaf-1 RequestMemo to this interface; compactionfacts
// itself stays free of the prefixreuse import so prefixreuse's own internal
// tests may keep importing this package without a cycle.
type MemoLookup interface {
	CompactionItem(ctx context.Context, index int, frame []byte) (MemoFacts, bool)
}

// DerivedCompactionItem is one collected item slot: the exact frame and,
// when derivable, its per-item compaction facts.
type DerivedCompactionItem struct {
	Frame    []byte
	Facts    MemoFacts
	HasFacts bool
}

// ItemMemo carries the request-local exact-input lookup into facts
// derivation. It supplies per-item facts only: request-level aggregates,
// start-rule matches, and every detector transaction are rebuilt from the
// current call on every turn. A nil lookup (or a nil ItemMemo) is the
// ordinary cold path.
type ItemMemo struct {
	ctx     context.Context
	lookup  MemoLookup
	format  string
	collect bool
	items   []DerivedCompactionItem
}

// NewItemMemo binds lookup to ctx for facts derivation under format. With
// collect, every derivation also records the derived item (frame plus
// facts) in normalized-item order for later staging under the leaf-1
// candidate contract; collection is a single-trajectory-pass facility and
// records nothing when derivations arrive out of order.
func NewItemMemo(ctx context.Context, lookup MemoLookup, format string, collect bool) *ItemMemo {
	return &ItemMemo{ctx: ctx, lookup: lookup, format: format, collect: collect}
}

// Format returns the slot format this memo looks up and collects under.
func (m *ItemMemo) Format() string {
	if m == nil {
		return ""
	}
	return m.format
}

// DerivedItems returns independent copies of the items recorded during
// collection, one per normalized item in order. Elements without derivable
// facts carry no value, preserving alignment for later elements.
func (m *ItemMemo) DerivedItems() []DerivedCompactionItem {
	if m == nil {
		return nil
	}
	out := make([]DerivedCompactionItem, len(m.items))
	for i, item := range m.items {
		out[i] = DerivedCompactionItem{
			Frame:    append([]byte(nil), item.Frame...),
			Facts:    item.Facts,
			HasFacts: item.HasFacts,
		}
	}
	return out
}

func (m *ItemMemo) lookupItem(index int, frame []byte) (MemoFacts, bool) {
	if m == nil || m.lookup == nil || m.ctx == nil {
		return MemoFacts{}, false
	}
	return m.lookup.CompactionItem(m.ctx, index, frame)
}

func (m *ItemMemo) recordItem(index int, item DerivedCompactionItem) {
	if m == nil || !m.collect || index != len(m.items) {
		return
	}
	m.items = append(m.items, item)
}

type exactField struct {
	present bool
	data    []byte
}

// frameExactFields length-frames fields so field order, presence and split
// points are all part of the snapshot. The encoding matches the leaf-1
// prefixreuse framed snapshot (presence byte, uvarint length, bytes), so
// frames staged through the runtime adapter compare byte-equal.
func frameExactFields(fields []exactField) []byte {
	var buf []byte
	var tmp [binary.MaxVarintLen64]byte
	for _, f := range fields {
		if f.present {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
		n := binary.PutUvarint(tmp[:], uint64(len(f.data)))
		buf = append(buf, tmp[:n]...)
		buf = append(buf, f.data...)
	}
	return buf
}

// appendTextExactFields frames one text-or-blob field exactly as the facts
// derivation consumes it: inline bytes, or for blob-backed fields the
// current extent's length and blobread-verified digest (never pointer or
// declared-digest trust alone). An error means the current blob extent
// could not be verified; callers fall back to the ordinary computation,
// which reproduces the original read error.
func appendTextExactFields(fields []exactField, text string, blob *aipapi.ContentBlob) ([]exactField, error) {
	if blob == nil {
		return append(fields,
			exactField{present: false},
			exactField{present: true, data: []byte(text)},
		), nil
	}
	sum, err := blobread.Digest(blob)
	if err != nil {
		return nil, err
	}
	payload := append([]byte(strconv.FormatInt(blob.Len(), 10)+":"), sum[:]...)
	return append(fields,
		exactField{present: true},
		exactField{present: true, data: payload},
	), nil
}

func appendReasoningExactFields(fields []exactField, reasoning *aipapi.ReasoningPart) []exactField {
	if reasoning == nil {
		return append(fields, exactField{present: false}, exactField{present: false})
	}
	return append(fields,
		exactField{present: true},
		exactField{present: true, data: []byte(reasoning.Text)},
	)
}

func appendContentPartExactFields(fields []exactField, cp aipapi.ContentPart) ([]exactField, error) {
	fields = append(fields, exactField{present: true, data: []byte(string(cp.Kind))})
	var err error
	if fields, err = appendTextExactFields(fields, cp.Text, cp.TextBlob); err != nil {
		return nil, err
	}
	if fields, err = appendTextExactFields(fields, cp.Refusal, cp.RefusalBlob); err != nil {
		return nil, err
	}
	fields = append(fields, exactField{present: true, data: []byte(cp.Summary)})
	fields = appendReasoningExactFields(fields, cp.Reasoning)
	return fields, nil
}

// ItemExactFrame frames every field the per-item compaction facts consume
// for item: kind and role, per content part the kind, text and refusal
// (inline bytes or blob length plus verified digest), summary and part
// reasoning text, the tool-call presence and name, the tool-result
// presence, output (inline or blob) and result-part fields, and the item
// reasoning text. Field count is fixed per shape, so presence, order and
// split points are all part of the snapshot. Fields the facts derivation
// never reads (IDs, status, references, extensions) are excluded, so
// changes to them cannot spuriously invalidate a verified item.
func ItemExactFrame(item aipapi.Item) ([]byte, error) {
	fields := make([]exactField, 0, 8+len(item.Content)*8)
	fields = append(fields,
		exactField{present: true, data: []byte(string(item.Kind))},
		exactField{present: true, data: []byte(string(item.Role))},
		exactField{present: true, data: []byte(strconv.Itoa(len(item.Content)))},
	)
	for _, cp := range item.Content {
		var err error
		if fields, err = appendContentPartExactFields(fields, cp); err != nil {
			return nil, err
		}
	}
	if item.ToolCall != nil {
		fields = append(fields,
			exactField{present: true},
			exactField{present: true, data: []byte(item.ToolCall.Name)},
		)
	} else {
		fields = append(fields, exactField{present: false}, exactField{present: false})
	}
	if item.ToolResult != nil {
		fields = append(fields,
			exactField{present: true},
			exactField{present: true, data: []byte(strconv.Itoa(len(item.ToolResult.Parts)))},
		)
		var err error
		if fields, err = appendTextExactFields(fields, item.ToolResult.Output, item.ToolResult.OutputBlob); err != nil {
			return nil, err
		}
		for _, cp := range item.ToolResult.Parts {
			if fields, err = appendContentPartExactFields(fields, cp); err != nil {
				return nil, err
			}
		}
	} else {
		fields = append(fields, exactField{present: false})
	}
	var itemReasoning *aipapi.ReasoningPart
	if item.Reasoning != nil {
		itemReasoning = item.Reasoning.Reasoning
	}
	fields = appendReasoningExactFields(fields, itemReasoning)
	return frameExactFields(fields), nil
}

// startMarkerMask returns the known-start-marker bitmask for everything
// this matcher has seen, using HasText as the authority so the mask matches
// the full-call matcher's answers marker-for-marker.
func (tm *TextMatcher) startMarkerMask() uint64 {
	var mask uint64
	for i, marker := range knownStartMarkers {
		if tm.HasText(marker) {
			mask |= 1 << uint(i)
		}
	}
	return mask
}

var markerIndexByLower map[string]int

func init() {
	markerIndexByLower = make(map[string]int, len(knownStartMarkers))
	for i, marker := range knownStartMarkers {
		markerIndexByLower[strings.ToLower(marker)] = i
	}
}

// StartMarkerBit returns the mask bit for a known start marker.
func StartMarkerBit(marker string) (uint64, bool) {
	i, ok := markerIndexByLower[strings.ToLower(marker)]
	if !ok {
		return 0, false
	}
	return 1 << uint(i), true
}

func maskHasText(mask uint64) func(string) bool {
	return func(marker string) bool {
		i, ok := markerIndexByLower[strings.ToLower(marker)]
		return ok && mask&(1<<uint(i)) != 0
	}
}

// computeItemMemoFacts derives one item's facts through a single-item
// Builder, so hash, rune count, tool-call count and marker mask are exactly
// the values the full-call Builder would attribute to this item.
func computeItemMemoFacts(item aipapi.Item) (MemoFacts, error) {
	var op aipapi.Operation
	b := NewBuilder(op, 0)
	if err := b.AddItem(item); err != nil {
		return MemoFacts{}, err
	}
	if _, err := b.Build(); err != nil {
		return MemoFacts{}, err
	}
	return MemoFacts{
		Hash:            b.itemHashes[0],
		RuneCount:       int64(b.totalRunes),
		ToolCallCount:   int64(b.toolCount),
		StartMarkerMask: b.textMatcher.startMarkerMask(),
	}, nil
}

func resolveItemFacts(items []aipapi.Item, memo *ItemMemo) ([]MemoFacts, error) {
	out := make([]MemoFacts, len(items))
	for i, item := range items {
		var frame []byte
		frameErr := error(nil)
		if memo != nil {
			frame, frameErr = ItemExactFrame(item)
		}
		if memo != nil && frameErr == nil {
			if facts, ok := memo.lookupItem(i, frame); ok {
				out[i] = facts
				memo.recordItem(i, DerivedCompactionItem{Frame: frame, Facts: facts, HasFacts: true})
				continue
			}
		}
		facts, err := computeItemMemoFacts(item)
		if err != nil {
			return nil, err
		}
		out[i] = facts
		if memo != nil {
			if frameErr == nil {
				memo.recordItem(i, DerivedCompactionItem{Frame: frame, Facts: facts, HasFacts: true})
			} else {
				memo.recordItem(i, DerivedCompactionItem{})
			}
		}
	}
	return out, nil
}

// buildFactsFromItems rebuilds the request-level aggregates and the
// start-rule match from current per-item facts, mirroring Builder.Build:
// prefix and tail hashes fold the current item hashes, estimated tokens
// divide the summed rune count, and the tool count adds the call's tools
// to the summed per-item tool calls.
func buildFactsFromItems(op aipapi.Operation, toolBase int, itemFacts []MemoFacts) (RequestFacts, [][32]byte) {
	var hashes [][32]byte
	if len(itemFacts) > 0 {
		hashes = make([][32]byte, len(itemFacts))
	}
	var totalRunes int64
	toolCount := toolBase
	var mask uint64
	for i, facts := range itemFacts {
		hashes[i] = facts.Hash
		totalRunes += facts.RuneCount
		toolCount += int(facts.ToolCallCount)
		mask |= facts.StartMarkerMask
	}
	facts := RequestFacts{
		Operation:       op,
		ToolCount:       toolCount,
		EstimatedTokens: int(totalRunes / 4),
		ItemCount:       len(itemFacts),
	}
	nTail := min(len(hashes), HeuristicTailItems)
	for i := range nTail {
		facts.TailHashes[i] = hashes[len(hashes)-nTail+i]
	}
	facts.TailLen = nTail
	nPrefix := min(len(hashes), HeuristicPrefixItems)
	var prefix []byte
	for i := range nPrefix {
		prefix = append(prefix, hashes[i][:]...)
	}
	facts.PrefixHash = sha256.Sum256(prefix)
	facts.PrefixItems = nPrefix
	rule, matched := MatchStartRule(op, toolCount, maskHasText(mask))
	facts.StartRuleMatched = matched
	facts.StartRuleID = rule.ID
	facts.StartRuleMode = rule.Mode
	facts.StartRuleEvidence = rule.Evidence
	return facts, hashes
}

// ReadFactsWithMemo extracts canonical facts like ReadFactsFromCall,
// reusing verified per-item facts from memo where the exact current frame
// matches and computing the rest through the current-input path. The
// returned facts are bit-identical to the cold path for the same call.
// The memo's bound context drives lookup revalidation.
func ReadFactsWithMemo(call aipapi.Call, memo *ItemMemo) (RequestFacts, error) {
	items := aipapi.NormalizedItems(call)
	itemFacts, err := resolveItemFacts(items, memo)
	if err != nil {
		return RequestFacts{}, err
	}
	facts, hashes := buildFactsFromItems(call.Invocation.Operation, len(call.Tools), itemFacts)
	facts.ItemHashes = hashes
	return facts, nil
}

// ReadDetectorFactsWithMemo is ReadDetectorFactsFromCall with per-item memo
// reuse. The summary aggregates and the completed hash list are rebuilt
// from current per-item facts on every call; no detector history, decision,
// event or preview is ever supplied by the memo.
func ReadDetectorFactsWithMemo(call aipapi.Call, memo *ItemMemo) (DetectorFacts, error) {
	items := aipapi.NormalizedItems(call)
	itemFacts, err := resolveItemFacts(items, memo)
	if err != nil {
		return DetectorFacts{}, err
	}
	summary, hashes := buildFactsFromItems(call.Invocation.Operation, len(call.Tools), itemFacts)
	return DetectorFacts{summary: summary, hashes: sync.OnceValue(func() [][32]byte {
		return hashes
	})}, nil
}
