package streamjson

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// ToolResultFormat records the existing adapter policy for raw tool results
// that the provider represents as JSON strings.
type ToolResultFormat uint8

const (
	ChatToolResult ToolResultFormat = iota
	ResponsesToolResult
	MessagesToolResult
	OpenResponsesToolResult
	// GeminiToolResult leaves structured tool-result payloads inline because
	// Gemini maps them into FunctionResponse objects rather than provider
	// strings. Tool-result text also stays inline for JSON-object parsing.
	GeminiToolResult
)

// Inline text slots into the fragment machinery instead of riding the
// SDK skeleton marshal when it is large enough to amortize the call
// clone slots cost. The thresholds were measured with
// BenchmarkEncodeColdCall (#2554) on this host: verbatim-certifiable
// text (encode is a plain copy, no measure-time encode) wins from
// 1 KiB; escapable text wins on allocations from 8 KiB (−60–67%) at
// roughly CPU parity once measure encodes into a reused cache instead
// of scanning twice. Below both, text stays in the skeleton.
const inlineVerbatimThreshold = 1 << 10

const inlineEscapableThreshold = 8 << 10

func escapeHTMLFor(format ToolResultFormat) bool {
	return format == MessagesToolResult || format == OpenResponsesToolResult || format == GeminiToolResult
}

func slottableInline(text string, escapeHTML bool) bool {
	return len(text) >= inlineEscapableThreshold ||
		(len(text) >= inlineVerbatimThreshold && verbatimPlain(text, escapeHTML))
}

// slottableInlineChecked is slottableInline for Project's slotting
// decisions: it also returns the verbatim certification, computed with
// the same single scan, so callers do not rescan the text to certify a
// slot they just decided to create. Certification runs here, at the
// last mile, where the format's escapeHTML mode is fixed and every
// upstream transform has already run; anything not fully plain keeps
// the scan path. hasFragments' ordered-part and tool-result checks use
// the cheap slottableInline gate, which skips certification for texts
// at or above the escapable threshold.
func slottableInlineChecked(text string, escapeHTML bool) (slottable, verbatim bool) {
	switch {
	case len(text) >= inlineEscapableThreshold:
		return true, verbatimPlain(text, escapeHTML)
	case len(text) >= inlineVerbatimThreshold:
		verbatim = verbatimPlain(text, escapeHTML)
		return verbatim, verbatim
	default:
		return false, false
	}
}

// Fragments binds a projection's transient string slots to immutable readers.
// A nonce prevents inline user text from being interpreted as a replacement.
// Slots exist only until HTTP serialization; their spelling is never sent.
type Fragments struct {
	slots      []fragment
	escapeHTML bool
}

type fragment struct {
	marker string
	// escapedMarker is the JSON-escaped inner spelling of marker (the
	// marshaled string without its quotes), precomputed once the marker
	// is final and immutable afterwards.
	escapedMarker []byte
	blob          *aipapi.ContentBlob
	// text holds an inline source when blob is nil. It aliases the caller's
	// string bytes, so slotting inline text copies nothing.
	text              string
	quoted            bool
	length            int64
	leading, trailing int64
	// verbatim certifies inline text that encodes to itself under
	// Fragments.escapeHTML, so measure and encode may copy it without
	// rescanning. Blob slots never set it: their provenance stays
	// behind the aipapi.ContentBlob handle.
	verbatim bool
}

// openSource returns the slot payload and its declared length. Blob slots
// open their spill reader; inline slots read from the aliased string.
func (f fragment) openSource() (io.ReadCloser, int64, error) {
	if f.blob != nil {
		r, err := f.blob.Open()
		return r, f.blob.Len(), err
	}
	return io.NopCloser(strings.NewReader(f.text)), int64(len(f.text)), nil
}

func (f Fragments) Present() bool { return len(f.slots) != 0 }

// allInline reports whether every slot payload is an in-memory string.
func (f Fragments) allInline() bool {
	for _, slot := range f.slots {
		if slot.blob != nil {
			return false
		}
	}
	return len(f.slots) != 0
}

// inlinePayloadLen sums slot lengths as a lower bound for presizing the
// encoded body buffer (escaped forms can only grow from trimmed lengths
// for non-verbatim slots and match them for verbatim slots).
func (f Fragments) inlinePayloadLen() int {
	n := 0
	for _, slot := range f.slots {
		n += int(slot.length)
	}
	return n
}

// Project keeps the established provider shape builders in charge of field
// order, defaults, and omission. Only payloads represented as strings get slots.
//
// Copy-on-write (#3135): the returned call's Instructions/Items headers are
// cloned, and each Parts/Content/ToolResult container is cloned only when a
// visit actually writes to it, so the caller's call is never written through
// the projection — including on the error path, where the projection is
// discarded. Untouched containers stay shared with the caller's call, blob
// handles included exactly as CloneCall shared them; treat shared containers
// of the result as read-only.
func Project(ctx context.Context, call aipapi.Call, format ToolResultFormat) (aipapi.Call, Fragments, error) {
	if !hasFragments(call, format) {
		return call, Fragments{}, nil
	}
	out := call
	out.Instructions = cloneHeader(call.Instructions)
	out.Items = cloneHeader(call.Items)
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	prefix := "__aip_" + hex.EncodeToString(nonce[:]) + "_"
	f := Fragments{escapeHTML: escapeHTMLFor(format)}
	var projectionErr error
	addSlot := func(slot fragment, blank bool) string {
		if slot.length == 0 {
			return ""
		}
		slot.marker = prefix + strconv.Itoa(len(f.slots)) + "__"
		if blank {
			// Projections that omit whitespace must still omit the slot. Use a
			// distinct whitespace spelling per slot so other projections can send it.
			var pattern strings.Builder
			for _, c := range slot.marker {
				for i := range 8 {
					if byte(c)&(1<<i) == 0 {
						pattern.WriteByte(' ')
					} else {
						pattern.WriteByte('\t')
					}
				}
			}
			slot.marker = pattern.String()
		}
		// Normal "__aip_" markers are matched by markerAt's single-pass
		// scan and never need their escaped spelling; only custom
		// (blank whitespace-pattern) markers are searched by their
		// escaped form in replacements().
		if !strings.HasPrefix(slot.marker, "__aip_") {
			slot.escapedMarker = escapedMarkerBytes(slot.marker)
		}
		f.slots = append(f.slots, slot)
		return slot.marker
	}
	var inspectScratch *bufio.Reader
	add := func(b *aipapi.ContentBlob, raw bool) string {
		if b == nil || b.Len() == 0 || projectionErr != nil {
			return ""
		}
		slot := fragment{blob: b, length: b.Len()}
		blank, err := slot.inspectScratch(ctx, raw, format, &inspectScratch)
		if err != nil {
			projectionErr = err
			return ""
		}
		return addSlot(slot, blank)
	}
	addInlineText := func(s string, verbatim bool) string {
		if projectionErr != nil {
			return s
		}
		slot := fragment{text: s, length: int64(len(s)), verbatim: verbatim}
		blank, err := blankString(ctx, s)
		if err != nil {
			projectionErr = err
			return s
		}
		return addSlot(slot, blank)
	}
	w := &cowWalk{out: &out}
	projectLegacy := func(p *aipapi.Part) {
		if p.TextBlob != nil {
			if p.Text != "" || (p.Kind != aipapi.PartText && p.Kind != aipapi.PartRefusal && p.Kind != aipapi.PartToolResult) {
				projectionErr = aipapi.ErrInvalidContentBlob
				return
			}
			if format != GeminiToolResult || p.Kind != aipapi.PartToolResult {
				token := add(p.TextBlob, false)
				p = w.legacyPart()
				p.Text, p.TextBlob = token, nil
			}
		}
		if slottable, verbatim := inlinePartText(p, format); slottable {
			token := addInlineText(p.Text, verbatim)
			p = w.legacyPart()
			p.Text = token
		}
		if p.ContentBlob != nil {
			if p.Content != nil || p.Kind != aipapi.PartToolResult {
				projectionErr = aipapi.ErrInvalidContentBlob
				return
			}
			if format == GeminiToolResult {
				// The adapter's tool_response mapping needs the raw JSON value.
				return
			}
			switch {
			case p.CustomTool && (format == ChatToolResult || format == ResponsesToolResult):
				if projectionErr != nil {
					return
				}
				content, err := projectCustomToolResult(ctx, p.ContentBlob, addSlot)
				p = w.legacyPart()
				p.Content, projectionErr = content, err
			case p.Text == "" || format == ChatToolResult || format == ResponsesToolResult:
				token := add(p.ContentBlob, true)
				p = w.legacyPart()
				if format == MessagesToolResult {
					p.Text = token
				} else {
					p.Content, _ = jsoncodec.Marshal(token)
				}
			}
			p = w.legacyPart()
			p.ContentBlob = nil
		}
	}
	projectField := func(p *aipapi.ContentPart, inResult bool, field int) (*aipapi.ContentPart, bool) {
		text, blob := contentPartField(p, field)
		if *blob == nil {
			if slottable, verbatim := slottableInlineChecked(*text, f.escapeHTML); slottable {
				token := addInlineText(*text, verbatim)
				p = w.orderedPart(inResult)
				text, _ = contentPartField(p, field)
				*text = token
			}
			return p, false
		}
		if *text != "" {
			projectionErr = aipapi.ErrInvalidContentBlob
			return p, true
		}
		token := add(*blob, false)
		p = w.orderedPart(inResult)
		text, blob = contentPartField(p, field)
		*text, *blob = token, nil
		return p, false
	}
	projectOrdered := func(p *aipapi.ContentPart, inResult bool) {
		for field := range 3 {
			var failed bool
			p, failed = projectField(p, inResult, field)
			if failed {
				return
			}
		}
	}
	projectResult := func(r *aipapi.ToolResultItem) {
		if r.OutputBlob != nil {
			if r.Output != "" {
				projectionErr = aipapi.ErrInvalidContentBlob
				return
			}
			if format != GeminiToolResult {
				token := add(r.OutputBlob, r.RawOutput)
				r = w.toolResult()
				r.Output, r.OutputBlob = token, nil
				r.RawOutput = false
			}
		}
		if r.CustomOutputBlob != nil {
			if r.CustomOutput != nil {
				projectionErr = aipapi.ErrInvalidContentBlob
				return
			}
			switch format {
			case GeminiToolResult:
			case ChatToolResult, ResponsesToolResult:
				content, err := projectCustomToolResult(ctx, r.CustomOutputBlob, addSlot)
				r = w.toolResult()
				r.CustomOutput, projectionErr = content, err
				r.CustomOutputBlob = nil
			default:
				content, _ := jsoncodec.Marshal(add(r.CustomOutputBlob, true))
				r = w.toolResult()
				r.CustomOutput = content
				r.CustomOutputBlob = nil
			}
		}
		if r.OutputBlob == nil && !r.RawOutput && format != GeminiToolResult {
			if slottable, verbatim := slottableInlineChecked(r.Output, f.escapeHTML); slottable {
				token := addInlineText(r.Output, verbatim)
				r = w.toolResult()
				r.Output = token
			}
		}
	}
	for i := range call.Instructions {
		w.ins, w.insCloned = i, false
		for j := range call.Instructions[i].Parts {
			w.part = j
			projectLegacy(&call.Instructions[i].Parts[j])
		}
	}
	for i := range call.Items {
		w.item, w.contentCloned, w.resultCloned, w.resultPartsCloned = i, false, false, false
		item := &call.Items[i]
		for j := range item.Content {
			w.part = j
			projectOrdered(&item.Content[j], false)
		}
		if item.ToolResult != nil {
			projectResult(item.ToolResult)
			for j := range item.ToolResult.Parts {
				w.part = j
				projectOrdered(&item.ToolResult.Parts[j], true)
			}
		}
	}
	if projectionErr != nil {
		return aipapi.Call{}, Fragments{}, projectionErr
	}
	return out, f, nil
}

// cloneHeader copies a slice's elements into a fresh backing array,
// preserving nil (and empty-but-non-nil) exactly.
func cloneHeader[T any](s []T) []T {
	if s == nil {
		return nil
	}
	out := make([]T, len(s))
	copy(out, s)
	return out
}

// cowWalk tracks which container Project's visits are inside so the first
// actual write to a container clones it (into the projected call) and later
// writes reuse the clone. Reads always go through the caller's original
// containers; writes go through the accessors here.
type cowWalk struct {
	out                                                       *aipapi.Call
	ins, item, part                                           int
	insCloned, contentCloned, resultCloned, resultPartsCloned bool
}

func (w *cowWalk) legacyPart() *aipapi.Part {
	if !w.insCloned {
		w.out.Instructions[w.ins].Parts = cloneHeader(w.out.Instructions[w.ins].Parts)
		w.insCloned = true
	}
	return &w.out.Instructions[w.ins].Parts[w.part]
}

func (w *cowWalk) contentPart() *aipapi.ContentPart {
	if !w.contentCloned {
		w.out.Items[w.item].Content = cloneHeader(w.out.Items[w.item].Content)
		w.contentCloned = true
	}
	return &w.out.Items[w.item].Content[w.part]
}

func (w *cowWalk) toolResult() *aipapi.ToolResultItem {
	item := &w.out.Items[w.item]
	if !w.resultCloned {
		tr := *item.ToolResult
		item.ToolResult = &tr
		w.resultCloned = true
	}
	return item.ToolResult
}

func (w *cowWalk) orderedPart(inResult bool) *aipapi.ContentPart {
	if !inResult {
		return w.contentPart()
	}
	w.toolResult()
	if !w.resultPartsCloned {
		tr := w.out.Items[w.item].ToolResult
		tr.Parts = cloneHeader(tr.Parts)
		w.resultPartsCloned = true
	}
	return &w.out.Items[w.item].ToolResult.Parts[w.part]
}

// contentPartField selects one slottable text/blob field pair of p:
// 0 text, 1 refusal, 2 file data.
func contentPartField(p *aipapi.ContentPart, field int) (*string, **aipapi.ContentBlob) {
	switch field {
	case 1:
		return &p.Refusal, &p.RefusalBlob
	case 2:
		return &p.FileData, &p.FileDataBlob
	default:
		return &p.Text, &p.TextBlob
	}
}

func projectCustomToolResult(ctx context.Context, blob *aipapi.ContentBlob, addSlot func(fragment, bool) string) (jsoncodec.RawMessage, error) {
	slot := fragment{blob: blob, length: blob.Len()}
	// Both OpenAI custom-tool adapters accept whitespace around a JSON string.
	if _, err := slot.inspect(ctx, true, ChatToolResult); err != nil {
		return nil, err
	}
	if slot.quoted {
		return jsoncodec.Marshal(addSlot(slot, false))
	}
	// The provider builders select and validate their structured output from
	// the raw value. A string slot would bypass those rules.
	return blobread.Read(blob, aipapi.MaxPartJSONBytes)
}

// ProjectJoinedInstructions projects a call whose Instructions are joined with
// aipapi.JoinInstructionText, rather than emitted as separate provider blocks.
func ProjectJoinedInstructions(ctx context.Context, call aipapi.Call, format ToolResultFormat) (aipapi.Call, Fragments, error) {
	projected, fragments, err := Project(ctx, call, format)
	if err != nil {
		return aipapi.Call{}, Fragments{}, err
	}
	if err := fragments.TrimJoinedInstructionsForCall(ctx, projected); err != nil {
		return aipapi.Call{}, Fragments{}, err
	}
	return projected, fragments, nil
}

// TrimJoinedInstructions applies the outer trim of JoinInstructionText to any
// slots at the join's edges. Interior slots must still replay their full text.
func (f *Fragments) TrimJoinedInstructions(ctx context.Context, instructions []aipapi.Message) error {
	if !f.Present() {
		return nil
	}
	var first, last string
	for _, msg := range instructions {
		for _, p := range msg.Parts {
			if p.Kind == aipapi.PartText && strings.TrimSpace(p.Text) != "" {
				if first == "" {
					first = p.Text
				}
				last = p.Text
			}
		}
	}
	return f.trimJoinedSlots(ctx, first, last)
}

// TrimJoinedInstructionsForCall is TrimJoinedInstructions for a whole call:
// legacy instruction parts plus, for item-authority calls, the text parts
// of items the checked legacy projection routes to Instructions (envelope
// instruction origin, or leading system/developer message items). Adapters
// that join their per-call legacy view apply the same outer trim either way.
func (f *Fragments) TrimJoinedInstructionsForCall(ctx context.Context, call aipapi.Call) error {
	if !f.Present() {
		return nil
	}
	var first, last string
	note := func(text string) {
		if first == "" {
			first = text
		}
		last = text
	}
	for _, msg := range call.Instructions {
		for _, p := range msg.Parts {
			if p.Kind == aipapi.PartText && strings.TrimSpace(p.Text) != "" {
				note(p.Text)
			}
		}
	}
	if call.HasItemAuthority() {
		inLeading := len(call.Instructions) == 0
		for _, item := range call.Items {
			originInstructions := false
			if envelope := item.MessageEnvelope; envelope != nil {
				originInstructions = envelope.Origin == aipapi.MessageOriginInstructions
			} else if inLeading && item.Kind == aipapi.ItemKindMessage && (item.Role == aipapi.RoleSystem || item.Role == aipapi.RoleDeveloper) {
				originInstructions = true
			}
			if !originInstructions {
				inLeading = false
				continue
			}
			for _, cp := range item.Content {
				if cp.Kind == aipapi.ContentPartText && strings.TrimSpace(cp.Text) != "" {
					note(cp.Text)
				}
			}
		}
	}
	return f.trimJoinedSlots(ctx, first, last)
}

func (f *Fragments) trimJoinedSlots(ctx context.Context, first, last string) error {
	if first == "" {
		return nil
	}
	for i := range f.slots {
		slot := &f.slots[i]
		left, right := slot.marker == first, slot.marker == last
		if left || right {
			if err := slot.trim(ctx, left, right); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *fragment) trim(ctx context.Context, left, right bool) (err error) {
	r, total, err := f.openSource()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	br := bufio.NewReader(io.LimitReader(r, total))
	var pos, first, last int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		c, size, err := br.ReadRune()
		if err == io.EOF {
			if last == 0 || pos != total {
				return aipapi.ErrContentBlobRead
			}
			break
		}
		if err != nil {
			return err
		}
		if !unicode.IsSpace(c) {
			if last == 0 {
				first = pos
			}
			last = pos + int64(size)
			if !right {
				break
			}
		}
		pos += int64(size)
	}
	if left {
		f.leading = first
	}
	if right {
		f.trailing = total - last
	}
	f.length = total - f.leading - f.trailing
	return nil
}

// inlinePartText reports whether a legacy part's inline Text mirrors the
// TextBlob fields Project slots for blobs: text, refusal, and tool-result
// parts, except Gemini tool results whose text the adapter parses as a JSON
// object for FunctionResponse. Raw Content never slots inline here; the
// blob path's raw handling (quoted-string decode, structured validation)
// has no plain-text equivalent and stays scoped out.
func inlinePartText(p *aipapi.Part, format ToolResultFormat) (slottable, verbatim bool) {
	if p.TextBlob != nil {
		return false, false
	}
	slottable, verbatim = slottableInlineChecked(p.Text, escapeHTMLFor(format))
	if !slottable {
		return false, false
	}
	switch p.Kind {
	case aipapi.PartText, aipapi.PartRefusal:
		return true, verbatim
	case aipapi.PartToolResult:
		return format != GeminiToolResult, verbatim
	}
	return false, false
}

func hasFragments(call aipapi.Call, format ToolResultFormat) bool {
	found := false
	visitParts(call, func(p *aipapi.Part) {
		slottable, _ := inlinePartText(p, format)
		found = found || p.TextBlob != nil || p.ContentBlob != nil || slottable
	},
		func(p *aipapi.ContentPart) {
			escapeHTML := escapeHTMLFor(format)
			found = found || p.TextBlob != nil || p.RefusalBlob != nil || p.FileDataBlob != nil ||
				slottableInline(p.Text, escapeHTML) || slottableInline(p.Refusal, escapeHTML) || slottableInline(p.FileData, escapeHTML)
		},
		func(r *aipapi.ToolResultItem) {
			found = found || r.OutputBlob != nil || r.CustomOutputBlob != nil ||
				(r.OutputBlob == nil && !r.RawOutput && format != GeminiToolResult && slottableInline(r.Output, escapeHTMLFor(format)))
		})
	return found
}

func visitParts(call aipapi.Call, legacy func(*aipapi.Part), ordered func(*aipapi.ContentPart), result func(*aipapi.ToolResultItem)) {
	for i := range call.Instructions {
		for j := range call.Instructions[i].Parts {
			legacy(&call.Instructions[i].Parts[j])
		}
	}
	for i := range call.Items {
		item := &call.Items[i]
		for j := range item.Content {
			ordered(&item.Content[j])
		}
		if item.ToolResult != nil {
			result(item.ToolResult)
			for j := range item.ToolResult.Parts {
				ordered(&item.ToolResult.Parts[j])
			}
		}
	}
}

func (f Fragments) TextLen(text string) int64 {
	n := int64(len(text))
	for _, slot := range f.slots {
		n += int64(strings.Count(text, slot.marker)) * (slot.length - int64(len(slot.marker)))
	}
	return n
}

type replacement struct {
	start, end int
	slot       int
}

var markerPrefix = []byte("__aip_")

// markerAt reports whether a normal slot marker starts at start in the
// skeleton. Normal markers are "__aip_" + 32 hex nonce chars + "_" +
// decimal slot index + "__"; those bytes are never JSON-escaped, so the
// skeleton spelling equals the marker. The full marker is verified
// against the addressed slot, so crafted lookalikes with a wrong nonce
// never match.
func (f Fragments) markerAt(skeleton []byte, start int) (slot, end int, ok bool) {
	rest := skeleton[start:]
	const nonceLen = 32
	if len(rest) < len(markerPrefix)+nonceLen+1+3 {
		return 0, 0, false
	}
	if rest[len(markerPrefix)+nonceLen] != '_' {
		return 0, 0, false
	}
	i := len(markerPrefix) + nonceLen + 1
	idx := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		idx = idx*10 + int(rest[i]-'0')
		if idx >= len(f.slots) {
			return 0, 0, false
		}
		i++
	}
	if i+1 >= len(rest) || rest[i] != '_' || rest[i+1] != '_' || idx >= len(f.slots) {
		return 0, 0, false
	}
	marker := f.slots[idx].marker
	if len(rest) < len(marker) {
		return 0, 0, false
	}
	for j := 0; j < len(marker); j++ {
		if rest[j] != marker[j] {
			return 0, 0, false
		}
	}
	return idx, start + len(marker), true
}

func escapedMarkerBytes(marker string) []byte {
	q, err := jsoncodec.Marshal(marker)
	if err != nil || len(q) < 2 {
		return nil
	}
	return q[1 : len(q)-1]
}

func (f Fragments) replacements(skeleton []byte) []replacement {
	if len(f.slots) == 0 {
		return nil
	}
	var spans []replacement
	// Single pass over the skeleton for normal markers: searching the
	// whole skeleton once per slot (or scanning every slot at each
	// marker occurrence) is quadratic in slot count. markerAt decodes
	// the slot index directly from the marker spelling.
	for pos := 0; pos < len(skeleton); {
		delta := bytes.Index(skeleton[pos:], markerPrefix)
		if delta < 0 {
			break
		}
		start := pos + delta
		if slot, end, ok := f.markerAt(skeleton, start); ok {
			spans = append(spans, replacement{start, end, slot})
			pos = end
		} else {
			pos = start + len(markerPrefix)
		}
	}
	// Other markers (blank whitespace patterns and test markers) never
	// contain the normal prefix spelling; they arise only for
	// whitespace-only payloads in trimming projections, so the
	// per-slot search stays off the common path.
	appended := false
	for i, slot := range f.slots {
		if slot.marker == "" || strings.HasPrefix(slot.marker, "__aip_") {
			continue
		}
		marker := slot.escapedMarker
		if marker == nil {
			marker = escapedMarkerBytes(slot.marker)
		}
		if marker == nil {
			continue
		}
		before := len(spans)
		spans = appendOccurrences(spans, skeleton, marker, i)
		if len(spans) > before {
			appended = true
		}
	}
	if appended && len(spans) >= 2 {
		slices.SortFunc(spans, func(a, b replacement) int { return a.start - b.start })
	}
	return spans
}

func appendOccurrences(spans []replacement, skeleton, marker []byte, slot int) []replacement {
	for cursor := 0; cursor < len(skeleton); {
		delta := bytes.Index(skeleton[cursor:], marker)
		if delta < 0 {
			break
		}
		start := cursor + delta
		cursor = start + len(marker)
		spans = append(spans, replacement{start, cursor, slot})
	}
	return spans
}

func (f Fragments) encoder(skeleton []byte) func(context.Context, io.Writer) error {
	return f.encodeReplacements(skeleton, f.replacements(skeleton))
}

func (f Fragments) encodeReplacements(skeleton []byte, spans []replacement) func(context.Context, io.Writer) error {
	return f.encodeReplacementsCached(skeleton, spans, nil)
}

func (f Fragments) encodeReplacementsCached(skeleton []byte, spans []replacement, cached [][]byte) func(context.Context, io.Writer) error {
	if len(spans) == 0 {
		return nil
	}
	escapeHTML := f.escapeHTML
	return func(ctx context.Context, dst io.Writer) error {
		w := acquireFragmentWriter(dst)
		var buf *[]byte
		var reader *bufio.Reader
		defer func() {
			releaseFragmentBuf(buf)
			releaseFragmentReader(reader)
			releaseFragmentWriter(w)
		}()
		cursor := 0
		for _, span := range spans {
			if span.start < cursor {
				return aipapi.ErrInvalidContentBlob
			}
			if _, err := w.Write(skeleton[cursor:span.start]); err != nil {
				return err
			}
			if cached != nil && span.slot < len(cached) && cached[span.slot] != nil {
				if _, err := w.Write(cached[span.slot]); err != nil {
					return err
				}
			} else if text, ok := f.slots[span.slot].verbatimText(); ok {
				if err := writeVerbatimText(ctx, w, text); err != nil {
					return err
				}
			} else if text, ok := f.slots[span.slot].inlineText(); ok {
				if buf == nil {
					buf = acquireFragmentBuf()
				}
				if err := f.slots[span.slot].encodeInlineText(ctx, w, text, escapeHTML, buf); err != nil {
					return err
				}
			} else {
				if reader == nil {
					reader = acquireFragmentReader()
				}
				if err := f.slots[span.slot].encodeBlob(ctx, w, escapeHTML, reader); err != nil {
					return err
				}
			}
			cursor = span.end
		}
		if _, err := w.Write(skeleton[cursor:]); err != nil {
			return err
		}
		return w.Flush()
	}
}

func (f *fragment) inspect(ctx context.Context, raw bool, format ToolResultFormat) (blank bool, err error) {
	var scratch *bufio.Reader
	return f.inspectScratch(ctx, raw, format, &scratch)
}

func (f *fragment) inspectScratch(ctx context.Context, raw bool, format ToolResultFormat, scratch **bufio.Reader) (blank bool, err error) {
	r, err := f.blob.Open()
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	if *scratch == nil {
		*scratch = bufio.NewReader(r)
	} else {
		(*scratch).Reset(r)
	}
	return f.inspectReader(ctx, *scratch, raw, format)
}

func blankString(ctx context.Context, s string) (bool, error) {
	n := 0
	for _, c := range s {
		n++
		if n%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		if !unicode.IsSpace(c) {
			return false, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return true, nil
}

func (f *fragment) inspectReader(ctx context.Context, br *bufio.Reader, raw bool, format ToolResultFormat) (bool, error) {
	if raw {
		return false, f.inspectRaw(ctx, br, format)
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		c, _, err := br.ReadRune()
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if !unicode.IsSpace(c) {
			return false, nil
		}
	}
}

func (f *fragment) inspectRaw(ctx context.Context, r *bufio.Reader, format ToolResultFormat) error {
	if format != ResponsesToolResult {
		if err := skipJSONSpace(ctx, r); err != nil {
			return err
		}
	}
	first, err := r.Peek(1)
	if err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	if first[0] == 'n' && (format == ChatToolResult || format == OpenResponsesToolResult) {
		if literal, _ := r.Peek(4); string(literal) == "null" {
			_, _ = r.Discard(4)
			if err := skipJSONSpace(ctx, r); err != nil {
				return err
			}
			if _, err := r.Peek(1); err == io.EOF {
				f.length = 0
			} else if err != nil {
				return err
			}
		}
	}
	if first[0] != '"' {
		return nil
	}
	_, _ = r.ReadByte()
	var length int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		c, err := readStringRune(r)
		switch err {
		case errMalformedString:
			return nil // as with json.Unmarshal, preserve malformed raw text as-is
		case io.EOF:
			if err := skipJSONSpace(ctx, r); err != nil {
				return err
			}
			if _, err := r.Peek(1); err == io.EOF {
				f.quoted, f.length = true, length
			} else if err != nil {
				return err
			}
			return nil
		case nil:
			length += int64(utf8.RuneLen(c))
		default:
			return err
		}
	}
}

func skipJSONSpace(ctx context.Context, r *bufio.Reader) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, err := r.Peek(1)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		switch b[0] {
		case ' ', '\t', '\r', '\n':
			_, _ = r.Discard(1)
		default:
			return nil
		}
	}
}

// inlineText returns the inline payload between its trim edges, with
// the same length-invariant recheck as verbatimText.
func (f fragment) inlineText() (string, bool) {
	if f.blob != nil || f.quoted {
		return "", false
	}
	end := int64(len(f.text)) - f.trailing
	if f.leading < 0 || f.trailing < 0 || end < f.leading || end > int64(len(f.text)) || end-f.leading != f.length {
		return "", false
	}
	return f.text[f.leading:end], true
}

// Blob slots encode through a pooled reader; inline slots through a
// pooled escape buffer. The two resources are disjoint — no slot uses
// both — so they pool separately: borrowing one must never pin, reset,
// or clear the other.
var fragmentReaderPool sync.Pool

// acquireFragmentReader returns a reader with no source attached; the
// caller Resets it to the blob source before reading.
func acquireFragmentReader() *bufio.Reader {
	if br, ok := fragmentReaderPool.Get().(*bufio.Reader); ok && br != nil {
		return br
	}
	return bufio.NewReaderSize(nil, 32<<10)
}

func releaseFragmentReader(br *bufio.Reader) {
	if br == nil {
		return
	}
	// Reset to nil rather than an empty reader so a use-after-release
	// panics instead of silently truncating content.
	br.Reset(nil)
	fragmentReaderPool.Put(br)
}

const maxPooledScratchBufCap = 256 << 10

var fragmentBufPool sync.Pool

func acquireFragmentBuf() *[]byte {
	if p, ok := fragmentBufPool.Get().(*[]byte); ok && p != nil {
		return p
	}
	buf := []byte{}
	return &buf
}

// resetFragmentBuf empties buf for the next borrower, zeroing the full
// capacity so no bytes from a previous encode survive into it. An
// oversized buffer is reported unpooled so the caller sheds it instead
// of retaining it.
func resetFragmentBuf(buf []byte) ([]byte, bool) {
	if cap(buf) > maxPooledScratchBufCap {
		return nil, false
	}
	buf = buf[:cap(buf)]
	clear(buf)
	return buf[:0], true
}

func releaseFragmentBuf(p *[]byte) {
	if p == nil {
		return
	}
	buf, pooled := resetFragmentBuf(*p)
	if !pooled {
		return
	}
	*p = buf
	fragmentBufPool.Put(p)
}

var fragmentWriterPool sync.Pool

// acquireFragmentWriter returns a pool-owned writer attached to dst.
// The miss path allocates with a nil destination rather than
// NewWriterSize(dst, ...), which returns dst itself when dst is a
// *bufio.Writer at least as large; release would then Reset(nil) and
// pool a writer the caller still owns.
func acquireFragmentWriter(dst io.Writer) *bufio.Writer {
	w, ok := fragmentWriterPool.Get().(*bufio.Writer)
	if !ok || w == nil {
		w = bufio.NewWriterSize(nil, 32<<10)
	}
	w.Reset(dst)
	return w
}

func releaseFragmentWriter(w *bufio.Writer) {
	if w == nil {
		return
	}
	w.Reset(nil)
	fragmentWriterPool.Put(w)
}

// encodeInlineText writes text encoded as JSON string content (without
// the surrounding quotes). It is the single inline encode path: bounded
// chunks keep the scratch buffer small on large texts, with chunk
// boundaries on rune starts so a multibyte rune is never split across
// encodes. appendEncodedInline is the only escape implementation;
// measure counts its output length instead of encoding analytically.
func (f fragment) encodeInlineText(ctx context.Context, w *bufio.Writer, text string, escapeHTML bool, buf *[]byte) error {
	const chunkSize = 64 << 10
	for len(text) > 0 {
		chunk := text
		if len(chunk) > chunkSize {
			// Back off at most three bytes to a rune start. A valid
			// rune is at most four bytes, so this never splits one;
			// longer invalid byte runs always decode byte-wise
			// (RuneError per byte) on either side of the cut.
			cut := chunkSize
			for n := 0; n < 3 && !utf8.RuneStart(text[cut]); n++ {
				cut--
			}
			chunk = text[:cut]
		}
		dst, err := f.appendEncodedInline(ctx, (*buf)[:0], chunk, escapeHTML)
		*buf = dst
		if err != nil {
			return err
		}
		if _, err := w.Write(dst); err != nil {
			return err
		}
		text = text[len(chunk):]
	}
	return nil
}

// appendEncodedInline appends text encoded as JSON string content
// (without the surrounding quotes) to dst.
func (f fragment) appendEncodedInline(ctx context.Context, dst []byte, text string, escapeHTML bool) ([]byte, error) {
	start := 0
	nextCheck := 8192
	for i := 0; i < len(text); {
		if i >= nextCheck {
			if err := ctx.Err(); err != nil {
				return dst, err
			}
			nextCheck = i + 8192
		}
		c := text[i]
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(text[i:])
			if r == utf8.RuneError && size == 1 {
				dst = append(dst, text[start:i]...)
				dst = append(dst, `\ufffd`...)
				i++
			} else if r == '\u2028' || r == '\u2029' {
				dst = append(dst, text[start:i]...)
				token, n := escapeToken(r)
				dst = append(dst, token[:n]...)
				i += size
			} else {
				i += size
				continue
			}
			start = i
			continue
		}
		if c >= 0x20 && c != '"' && c != '\\' && (!escapeHTML || (c != '<' && c != '>' && c != '&')) {
			i++
			continue
		}
		dst = append(dst, text[start:i]...)
		token, n := escapeToken(rune(c))
		dst = append(dst, token[:n]...)
		i++
		start = i
	}
	return append(dst, text[start:]...), nil
}

// escapeToken returns the JSON escape spelling for a rune that cannot
// be copied verbatim into a JSON string: the short escapes, U+2028 and
// U+2029, and \u00xx for other escapable ASCII (controls and, under
// HTML escaping, <, > and &). The \b and \f short spellings match
// escapeRune's established output.
func escapeToken(r rune) (token [6]byte, n int) {
	switch r {
	case '\n':
		return [6]byte{'\\', 'n'}, 2
	case '\r':
		return [6]byte{'\\', 'r'}, 2
	case '\t':
		return [6]byte{'\\', 't'}, 2
	case '\b':
		return [6]byte{'\\', 'b'}, 2
	case '\f':
		return [6]byte{'\\', 'f'}, 2
	case '"':
		return [6]byte{'\\', '"'}, 2
	case '\\':
		return [6]byte{'\\', '\\'}, 2
	case '\u2028':
		return [6]byte{'\\', 'u', '2', '0', '2', '8'}, 6
	case '\u2029':
		return [6]byte{'\\', 'u', '2', '0', '2', '9'}, 6
	default:
		const digits = "0123456789abcdef"
		return [6]byte{'\\', 'u', '0', '0', digits[r>>4], digits[r&15]}, 6
	}
}

// verbatimText returns the certified inline payload between its trim
// edges. The length invariant is rechecked here so a stale trim can
// never turn certification into a short or long write.
func (f fragment) verbatimText() (string, bool) {
	if f.blob != nil || f.quoted || !f.verbatim {
		return "", false
	}
	end := int64(len(f.text)) - f.trailing
	if f.leading < 0 || f.trailing < 0 || end < f.leading || end > int64(len(f.text)) || end-f.leading != f.length {
		return "", false
	}
	return f.text[f.leading:end], true
}

func (f fragment) encode(ctx context.Context, w *bufio.Writer, escapeHTML bool) (err error) {
	if text, ok := f.verbatimText(); ok {
		return writeVerbatimText(ctx, w, text)
	}
	if text, ok := f.inlineText(); ok {
		buf := acquireFragmentBuf()
		defer releaseFragmentBuf(buf)
		return f.encodeInlineText(ctx, w, text, escapeHTML, buf)
	}
	reader := acquireFragmentReader()
	defer releaseFragmentReader(reader)
	return f.encodeBlob(ctx, w, escapeHTML, reader)
}

// writeVerbatimText copies certified-plain inline text to w in bounded
// chunks so cancellation stays responsive on multi-MiB slots. The
// inline source is the string itself: it cannot fail or change length
// between measure and send.
func writeVerbatimText(ctx context.Context, w *bufio.Writer, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for len(text) > 0 {
		chunk := text
		if len(chunk) > 256<<10 {
			chunk = chunk[:256<<10]
		}
		if _, err := w.WriteString(chunk); err != nil {
			return err
		}
		text = text[len(chunk):]
		if len(text) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

// encodeBlob writes a source-backed (blob or quoted) fragment through
// the caller-owned pooled reader, which must be non-nil. Callers
// dispatch verbatim and inline fragments before reaching it.
func (f fragment) encodeBlob(ctx context.Context, w *bufio.Writer, escapeHTML bool, br *bufio.Reader) (err error) {
	r, total, err := f.openSource()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	limited := &io.LimitedReader{R: r, N: total + 1}
	br.Reset(limited)
	// Use logical EOFs at the trimmed edges, but still read and validate the
	// entire source, including the bytes that will not reach the provider.
	if f.leading != 0 {
		limited.N = f.leading
		if err := discardFragmentEdge(ctx, br, f.leading); err != nil {
			return err
		}
		limited.N = total + 1 - f.leading
		br.Reset(limited)
	}
	if f.trailing != 0 {
		limited.N = f.length
	}
	if f.quoted {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			c, err := br.ReadByte()
			if err != nil {
				return aipapi.ErrContentBlobRead
			}
			if c == '"' {
				break
			}
		}
	}
	for i := 0; ; i++ {
		if i%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		var c rune
		var size int
		var err error
		if f.quoted {
			c, err = readStringRune(br)
		} else {
			if _, err = br.Peek(1); err == nil {
				p, _ := br.Peek(br.Buffered())
				n := plainPrefix(p, escapeHTML)
				if n != 0 {
					if _, err := w.Write(p[:n]); err != nil {
						return err
					}
					_, _ = br.Discard(n)
					continue
				}
				c, size, err = br.ReadRune()
			}
		}
		if errors.Is(err, io.EOF) {
			if f.quoted {
				if err := skipJSONSpace(ctx, br); err != nil {
					return err
				}
				if _, err := br.Peek(1); err != io.EOF {
					return aipapi.ErrContentBlobRead
				}
			}
			if f.trailing != 0 {
				if limited.N != 0 {
					return aipapi.ErrContentBlobRead
				}
				limited.N = f.trailing + 1
				br.Reset(limited)
				if err := discardFragmentEdge(ctx, br, f.trailing); err != nil {
					return err
				}
			}
			if limited.N != 1 {
				return aipapi.ErrContentBlobRead
			}
			return nil
		}
		if err != nil {
			return err
		}
		if c == utf8.RuneError && size == 1 {
			_, err = w.WriteString(`\ufffd`)
		} else {
			err = escapeRune(w, c, escapeHTML)
		}
		if err != nil {
			return err
		}
	}
}

func discardFragmentEdge(ctx context.Context, r *bufio.Reader, n int64) error {
	for n > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		count := min(n, int64(r.Size()))
		if _, err := r.Discard(int(count)); err != nil {
			return aipapi.ErrContentBlobRead
		}
		n -= count
	}
	if _, err := r.Peek(1); err != io.EOF {
		return aipapi.ErrContentBlobRead
	}
	return nil
}

// verbatimPlain reports whether every rune of s encodes to itself under
// escapeHTML: the same condition as plainPrefix covering the whole
// string. Pure ASCII is settled by one SWAR prefix. Text whose first
// non-plain byte is ASCII escapable is rejected on the spot; multibyte
// text additionally needs valid UTF-8 (invalid bytes encode as U+FFFD)
// and no U+2028/U+2029, the only multibyte runes escapeRune rewrites.
func verbatimPlain(s string, escapeHTML bool) bool {
	n := jsonshape.UnescapedASCIIPrefix(s, escapeHTML)
	if n == len(s) {
		return true
	}
	if s[n] < utf8.RuneSelf {
		return false
	}
	if jsonshape.NonEscapablePrefix(s, escapeHTML) != len(s) || !utf8.ValidString(s) {
		return false
	}
	return !strings.Contains(s, "\u2028") && !strings.Contains(s, "\u2029")
}

func plainPrefix(p []byte, escapeHTML bool) int {
	for i := 0; i < len(p); {
		i += jsonshape.UnescapedASCIIPrefix(p[i:], escapeHTML)
		if i == len(p) {
			break
		}
		if p[i] < utf8.RuneSelf {
			return i
		}
		r, n := utf8.DecodeRune(p[i:])
		if (r == utf8.RuneError && n == 1) || r == '\u2028' || r == '\u2029' {
			return i
		}
		i += n
	}
	return len(p)
}

func escapeRune(w *bufio.Writer, c rune, escapeHTML bool) error {
	switch c {
	case '\n', '\r', '\t', '\b', '\f', '"', '\\', '\u2028', '\u2029':
		token, n := escapeToken(c)
		_, err := w.Write(token[:n])
		return err
	default:
		if c >= ' ' && (!escapeHTML || (c != '<' && c != '>' && c != '&')) {
			_, err := w.WriteRune(c)
			return err
		}
		token, n := escapeToken(c)
		_, err := w.Write(token[:n])
		return err
	}
}

var errMalformedString = errors.New("malformed JSON tool result string")

// readStringRune decodes one rune of a JSON string without allocating the
// complete decoded value. The closing quote is its logical EOF.
func readStringRune(r *bufio.Reader) (rune, error) {
	c, _, err := r.ReadRune()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return 0, errMalformedString
		}
		return 0, err
	}
	switch c {
	case '"':
		return 0, io.EOF
	case '\\':
		esc, err := r.ReadByte()
		if err != nil {
			if err == io.EOF {
				return 0, errMalformedString
			}
			return 0, err
		}
		switch esc {
		case '"', '\\', '/':
			return rune(esc), nil
		case 'b':
			return '\b', nil
		case 'f':
			return '\f', nil
		case 'n':
			return '\n', nil
		case 'r':
			return '\r', nil
		case 't':
			return '\t', nil
		case 'u':
			var digits [4]byte
			if _, err := io.ReadFull(r, digits[:]); err != nil {
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					return 0, errMalformedString
				}
				return 0, err
			}
			u, err := strconv.ParseUint(string(digits[:]), 16, 16)
			if err != nil {
				return 0, errMalformedString
			}
			c := rune(u)
			if !utf16.IsSurrogate(c) {
				return c, nil
			}
			if prefix, _ := r.Peek(6); len(prefix) == 6 && prefix[0] == '\\' && prefix[1] == 'u' {
				v, err := strconv.ParseUint(string(prefix[2:]), 16, 16)
				if err == nil {
					if decoded := utf16.DecodeRune(c, rune(v)); decoded != utf8.RuneError {
						_, _ = r.Discard(6)
						return decoded, nil
					}
				}
			}
			return utf8.RuneError, nil
		}
	default:
		if c >= ' ' {
			return c, nil
		}
	}
	return 0, errMalformedString
}
