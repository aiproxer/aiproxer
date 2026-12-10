package compactionfacts

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const maxMarkerLen = 64

var knownStartMarkers = []string{
	MarkerCodexCheckpoint,
	MarkerConversationTag,
	MarkerPiSummaryCarrier,
	MarkerClineSummaryPost,
	MarkerSystemNotice,
	MarkerClineCompactedPost,
	MarkerOpenCodeHistoryHead,
	MarkerHermesRefOnly,
	MarkerHermesLegacySummary,
	MarkerKiloObjective,
	MarkerKiloDetails,
	MarkerKiloWorkState,
	MarkerKiloNextMove,
	MarkerKiloFiles,
	MarkerAiderUserTag,
	MarkerAiderAssistantTag,
	"summar",
	"checkpoint",
	"continuation-note",
	"text only",
	"compaction",
	"conversation",
	"state snapshot",
	"generate",
	"verify",
	"condense",
	"session summary",
	"preserve",
	"context",
}

var knownStartMarkersBytes [][]byte

func init() {
	knownStartMarkersBytes = make([][]byte, len(knownStartMarkers))
	for i, m := range knownStartMarkers {
		knownStartMarkersBytes[i] = []byte(m)
	}
	startMarkerAutomaton = newMarkerAutomaton(knownStartMarkersBytes)
}

// foldRune applies canonical strings.ToLower Unicode mapping and folding.
// It maps uppercase runes to lowercase (including Kelvin sign \u212A -> 'k')
// matching canonical strings.ToLower marker expectations.
func foldRune(r rune) rune {
	return unicode.ToLower(r)
}

// TextMatcher performs bounded substring matching for start-rule markers
// across streamed chunks of text without buffering full request text.
// It distinguishes chunks within ONE field (carrying overlap and incomplete UTF-8 bytes)
// from different fields (separated by the canonical '\n' field boundary).
type TextMatcher struct {
	found          map[string]bool
	tailOverlap    [maxMarkerLen]byte
	tailOverlapLen int
	pendingUTF8    [4]byte
	pendingUTF8Len int
	buf            []byte
	scratch        []byte
}

// NewTextMatcher constructs an empty bounded text matcher.
func NewTextMatcher() *TextMatcher {
	return &TextMatcher{
		found:   make(map[string]bool, len(knownStartMarkers)),
		buf:     make([]byte, 0, 32*1024+maxMarkerLen+4),
		scratch: make([]byte, 0, 32*1024+4),
	}
}

// incompleteUTF8SuffixLen returns the number of trailing bytes (1..3) that form
// an incomplete multi-byte UTF-8 sequence at the end of data.
func incompleteUTF8SuffixLen(data []byte) int {
	n := len(data)
	if n == 0 {
		return 0
	}
	b0 := data[n-1]
	if b0 >= 0xC2 && b0 <= 0xF4 {
		return 1
	}
	if n >= 2 && isContinuation(data[n-1]) {
		b1 := data[n-2]
		if b1 >= 0xE0 && b1 <= 0xF4 {
			return 2
		}
	}
	if n >= 3 && isContinuation(data[n-1]) && isContinuation(data[n-2]) {
		b2 := data[n-3]
		if b2 >= 0xF0 && b2 <= 0xF4 {
			return 3
		}
	}
	return 0
}

func isContinuation(b byte) bool {
	return b >= 0x80 && b <= 0xBF
}

func (tm *TextMatcher) feed(chunkBytes []byte, chunkStr string, isStr bool) int {
	chunkLen := len(chunkBytes)
	if isStr {
		chunkLen = len(chunkStr)
	}
	if chunkLen == 0 && tm.pendingUTF8Len == 0 {
		return 0
	}

	tm.buf = tm.buf[:0]
	if tm.tailOverlapLen > 0 {
		tm.buf = append(tm.buf, tm.tailOverlap[:tm.tailOverlapLen]...)
	}

	tm.scratch = tm.scratch[:0]
	if tm.pendingUTF8Len > 0 {
		tm.scratch = append(tm.scratch, tm.pendingUTF8[:tm.pendingUTF8Len]...)
		tm.pendingUTF8Len = 0
	}

	if isStr {
		tm.scratch = append(tm.scratch, chunkStr...)
	} else {
		tm.scratch = append(tm.scratch, chunkBytes...)
	}

	inc := incompleteUTF8SuffixLen(tm.scratch)
	if inc > 0 {
		copy(tm.pendingUTF8[:], tm.scratch[len(tm.scratch)-inc:])
		tm.pendingUTF8Len = inc
		tm.scratch = tm.scratch[:len(tm.scratch)-inc]
	}

	if len(tm.scratch) == 0 {
		return 0
	}

	raw := tm.scratch
	runes := 0
	for len(raw) > 0 {
		if len(raw) >= 8 {
			word := binary.LittleEndian.Uint64(raw)
			if word&0x8080808080808080 == 0 {
				// ASCII additions cannot carry between bytes. The high bit
				// differs between the two sums only for bytes in A..Z.
				upper := ((word + 0x3f3f3f3f3f3f3f3f) ^ (word + 0x2525252525252525)) & 0x8080808080808080
				tm.buf = binary.LittleEndian.AppendUint64(tm.buf, word|upper>>2)
				raw = raw[8:]
				runes += 8
				continue
			}
		}
		if c := raw[0]; c < utf8.RuneSelf {
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			tm.buf = append(tm.buf, c)
			raw = raw[1:]
			runes++
			continue
		}
		r, size := utf8.DecodeRune(raw)
		raw = raw[size:]
		runes++
		lr := foldRune(r)
		if lr < utf8.RuneSelf {
			tm.buf = append(tm.buf, byte(lr))
		} else {
			var runeBuf [utf8.UTFMax]byte
			n := utf8.EncodeRune(runeBuf[:], lr)
			tm.buf = append(tm.buf, runeBuf[:n]...)
		}
	}

	tm.markerSearches(tm.buf)

	if len(tm.buf) > maxMarkerLen {
		copy(tm.tailOverlap[:], tm.buf[len(tm.buf)-maxMarkerLen:])
		tm.tailOverlapLen = maxMarkerLen
	} else {
		copy(tm.tailOverlap[:], tm.buf)
		tm.tailOverlapLen = len(tm.buf)
	}

	return runes
}

// FeedBytesChunk updates the matcher with a new byte slice within the CURRENT field.
// It carries overlap and incomplete UTF-8 bytes across chunks within this field,
// and returns the number of complete UTF-8 runes processed in this chunk.
func (tm *TextMatcher) FeedBytesChunk(chunk []byte) int {
	return tm.feed(chunk, "", false)
}

// FeedChunk updates the matcher with a new chunk of text within the CURRENT field.
// It carries overlap and incomplete UTF-8 bytes across chunks within this field,
// and returns the number of complete UTF-8 runes processed in this chunk.
func (tm *TextMatcher) FeedChunk(chunk string) int {
	return tm.feed(nil, chunk, true)
}

// flushPendingUTF8 processes any trailing incomplete UTF-8 bytes remaining in pendingUTF8
// (e.g. at end of stream or field) and returns the number of runes decoded.
func (tm *TextMatcher) flushPendingUTF8() int {
	if tm.pendingUTF8Len == 0 {
		return 0
	}
	raw := tm.pendingUTF8[:tm.pendingUTF8Len]
	tm.pendingUTF8Len = 0

	tm.buf = tm.buf[:0]
	if tm.tailOverlapLen > 0 {
		tm.buf = append(tm.buf, tm.tailOverlap[:tm.tailOverlapLen]...)
	}

	runes := 0
	for len(raw) > 0 {
		r, size := utf8.DecodeRune(raw)
		raw = raw[size:]
		runes++
		lr := foldRune(r)
		if lr < utf8.RuneSelf {
			tm.buf = append(tm.buf, byte(lr))
		} else {
			var runeBuf [utf8.UTFMax]byte
			n := utf8.EncodeRune(runeBuf[:], lr)
			tm.buf = append(tm.buf, runeBuf[:n]...)
		}
	}

	tm.markerSearches(tm.buf)

	if len(tm.buf) > maxMarkerLen {
		copy(tm.tailOverlap[:], tm.buf[len(tm.buf)-maxMarkerLen:])
		tm.tailOverlapLen = maxMarkerLen
	} else {
		copy(tm.tailOverlap[:], tm.buf)
		tm.tailOverlapLen = len(tm.buf)
	}

	return runes
}

// EndField ends the current text field. It flushes any pending UTF-8 bytes and
// feeds the canonical '\n' separator, matching base collectCallText where each
// nonempty field is joined with a newline. This ensures markers cannot match
// across distinct field boundaries.
func (tm *TextMatcher) EndField() int {
	runes := tm.flushPendingUTF8()

	tm.buf = tm.buf[:0]
	if tm.tailOverlapLen > 0 {
		tm.buf = append(tm.buf, tm.tailOverlap[:tm.tailOverlapLen]...)
	}
	tm.buf = append(tm.buf, '\n')

	tm.markerSearches(tm.buf)

	if len(tm.buf) > maxMarkerLen {
		copy(tm.tailOverlap[:], tm.buf[len(tm.buf)-maxMarkerLen:])
		tm.tailOverlapLen = maxMarkerLen
	} else {
		copy(tm.tailOverlap[:], tm.buf)
		tm.tailOverlapLen = len(tm.buf)
	}

	return runes
}

// FeedField feeds an entire field, immediately inserting the canonical field boundary.
func (tm *TextMatcher) FeedField(text string) int {
	if text == "" {
		return 0
	}
	runes := tm.FeedChunk(text)
	runes += tm.EndField()
	return runes
}

// Feed is an alias for FeedChunk for backward compatibility with chunk streaming.
func (tm *TextMatcher) Feed(chunk string) {
	_ = tm.FeedChunk(chunk)
}

// HasText reports whether the specified marker was encountered in fed text.
func (tm *TextMatcher) HasText(marker string) bool {
	if tm == nil {
		return false
	}
	lower := strings.ToLower(marker)
	if v, ok := tm.found[lower]; ok && v {
		return true
	}
	if tm.tailOverlapLen > 0 {
		return bytes.Contains(tm.tailOverlap[:tm.tailOverlapLen], []byte(lower))
	}
	return false
}

// Builder accumulates bounded semantic facts across incremental decoded fragments.
type Builder struct {
	op          aipapi.Operation
	toolCount   int
	maxItems    int // <= 0 means unbounded
	itemCount   int
	itemHashes  [][32]byte
	totalRunes  int
	textMatcher *TextMatcher
	err         error // sticky error
}

// NewBuilder creates a new facts Builder. maxFactItems bounds the number of retained
// ItemHashes.
//   - If maxFactItems > 0: strictly bounds retained item hashes. When exceeded, the
//     builder sets a sticky error (ErrFactBudgetExceeded) and Build returns empty facts
//     and the sticky error. The bound is checked BEFORE item-hash allocation.
//   - If maxFactItems <= 0: unbounded (retains all item hashes without limit), preserving
//     canonical exact semantics for arbitrary item counts.
func NewBuilder(op aipapi.Operation, maxFactItems int) *Builder {
	return &Builder{
		op:          op,
		maxItems:    maxFactItems,
		textMatcher: NewTextMatcher(),
	}
}

// NewBuilderWithByteBudget creates a Builder whose item hash budget is derived from
// a byte budget: maxFactItems = maxFactBytes / ItemHashSizeBytes.
// If maxFactBytes <= 0, the builder is unbounded.
func NewBuilderWithByteBudget(op aipapi.Operation, maxFactBytes int) *Builder {
	if maxFactBytes <= 0 {
		return NewBuilder(op, 0)
	}
	items := max(maxFactBytes/ItemHashSizeBytes, 1)
	return NewBuilder(op, items)
}

// AddToolCount increments the tool count for the request.
func (b *Builder) AddToolCount(n int) {
	if b.err != nil {
		return
	}
	b.toolCount += n
}

// FeedTextChunk feeds a chunk of text within the current field into the bounded text
// matcher and accumulates its UTF-8 rune count towards EstimatedTokens.
func (b *Builder) FeedTextChunk(chunk string) {
	if b.err != nil || chunk == "" {
		return
	}
	runes := b.textMatcher.FeedChunk(chunk)
	b.totalRunes += runes
}

// FeedTextChunkBytes feeds a chunk of byte text within the current field into the bounded text
// matcher and accumulates its UTF-8 rune count towards EstimatedTokens.
func (b *Builder) FeedTextChunkBytes(chunk []byte) {
	if b.err != nil || len(chunk) == 0 {
		return
	}
	runes := b.textMatcher.FeedBytesChunk(chunk)
	b.totalRunes += runes
}

// EndField ends the current text field, flushing any pending UTF-8 bytes and
// inserting the canonical '\n' field boundary.
func (b *Builder) EndField() {
	if b.err != nil {
		return
	}
	runes := b.textMatcher.EndField()
	b.totalRunes += runes
}

// FeedField feeds an entire field and ends it with a canonical field boundary.
func (b *Builder) FeedField(text string) {
	if b.err != nil || text == "" {
		return
	}
	for len(text) > 0 {
		n := min(len(text), 32*1024)
		b.FeedTextChunk(text[:n])
		text = text[n:]
	}
	b.EndField()
}

// AddItemHash appends a precomputed item hash. If the budget is exceeded,
// it sets and returns a sticky ErrFactBudgetExceeded BEFORE allocating or appending.
func (b *Builder) AddItemHash(h [32]byte) error {
	if b.err != nil {
		return b.err
	}
	if b.maxItems > 0 && len(b.itemHashes) >= b.maxItems {
		b.err = ErrFactBudgetExceeded
		return b.err
	}
	b.itemHashes = append(b.itemHashes, h)
	b.itemCount++
	return nil
}

// AddItem hashes a complete aipapi.Item and feeds its text fields into the
// text matcher and token counter with proper field boundaries. If the budget is
// exceeded, it sets and returns a sticky ErrFactBudgetExceeded BEFORE hashing
// or allocating.
func (b *Builder) AddItem(it aipapi.Item) error {
	if b.err != nil {
		return b.err
	}
	if b.maxItems > 0 && len(b.itemHashes) >= b.maxItems {
		b.err = ErrFactBudgetExceeded
		return b.err
	}
	h := sha256.New()
	if err := writeItemCanonical(h, it, b); err != nil {
		b.err = err
		return err
	}
	if err := b.AddItemHash([32]byte(h.Sum(nil))); err != nil {
		return err
	}
	if it.ToolCall != nil {
		b.toolCount++
	}
	return nil
}

// Build produces the final bounded RequestFacts. If the builder encountered an error
// (such as ErrFactBudgetExceeded), it returns an empty RequestFacts and the sticky error.
func (b *Builder) Build() (RequestFacts, error) {
	if b.err != nil {
		return RequestFacts{}, b.err
	}

	// Flush any trailing pending UTF-8 bytes.
	runes := b.textMatcher.flushPendingUTF8()
	b.totalRunes += runes

	facts := RequestFacts{
		Operation:       b.op,
		ToolCount:       b.toolCount,
		EstimatedTokens: b.totalRunes / 4,
		ItemCount:       b.itemCount,
		ItemHashes:      b.itemHashes,
	}

	nTail := min(len(b.itemHashes), HeuristicTailItems)
	for i := range nTail {
		facts.TailHashes[i] = b.itemHashes[len(b.itemHashes)-nTail+i]
	}
	facts.TailLen = nTail

	nPrefix := min(len(b.itemHashes), HeuristicPrefixItems)
	var prefix []byte
	for i := range nPrefix {
		prefix = append(prefix, b.itemHashes[i][:]...)
	}
	facts.PrefixHash = sha256.Sum256(prefix)
	facts.PrefixItems = nPrefix

	rule, matched := MatchStartRule(b.op, b.toolCount, b.textMatcher.HasText)
	facts.StartRuleMatched = matched
	facts.StartRuleID = rule.ID
	facts.StartRuleMode = rule.Mode
	facts.StartRuleEvidence = rule.Evidence

	return facts, nil
}

// ExtractFactsFromCall extracts exact bounded RequestFacts from a canonical Call.
// It preserves ALL WalkCallTexts sources with canonical '\n' field boundaries,
// and retains full exact semantics for arbitrary item counts without silent truncation.
func ExtractFactsFromCall(call aipapi.Call) RequestFacts {
	facts, _ := ReadFactsFromCall(call)
	return facts
}

// ReadFactsFromCall extracts canonical facts without materializing blob fields.
// If a source fails, no partial facts are returned.
func ReadFactsFromCall(call aipapi.Call) (RequestFacts, error) {
	b := NewBuilder(call.Invocation.Operation, 0)
	b.AddToolCount(len(call.Tools))
	for _, it := range aipapi.NormalizedItems(call) {
		if err := b.AddItem(it); err != nil {
			return RequestFacts{}, err
		}
	}
	return b.Build()
}

// EstimateTokens calculates characters/4 from all WalkCallTexts sources.
func EstimateTokens(call aipapi.Call) int {
	return ExtractFactsFromCall(call).EstimatedTokens
}
