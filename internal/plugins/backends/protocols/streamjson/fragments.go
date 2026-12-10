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

// inlineSlotThreshold is the per-part inline text size at or above which a
// plain-text field is slotted into the fragment machinery instead of riding
// the SDK skeleton marshal. Below it, Project remains a true no-op: slotting
// costs a call clone plus measure and send scans over fixed 32 KiB buffers,
// which lose against a single marshal scan for short strings.
// BenchmarkInlineTextEncode (this host, encoding/json marshal as the
// pessimistic proxy for SDK string marshaling) measured the slotted path
// losing at 32 KiB (276 vs 468 MB/s) and 64 KiB (342 vs 412 MB/s) and
// winning at 128 KiB (535 vs 459 MB/s), 1 MiB (627 vs 439 MB/s), and
// 4 MiB (696 vs 428 MB/s); 128 KiB is the first measured winning size.
const inlineSlotThreshold = 128 << 10

// Fragments binds a projection's transient string slots to immutable readers.
// A nonce prevents inline user text from being interpreted as a replacement.
// Slots exist only until HTTP serialization; their spelling is never sent.
type Fragments struct {
	slots      []fragment
	escapeHTML bool
}

type fragment struct {
	marker string
	blob   *aipapi.ContentBlob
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

// Project keeps the established provider shape builders in charge of field
// order, defaults, and omission. Only payloads represented as strings get slots.
func Project(ctx context.Context, call aipapi.Call, format ToolResultFormat) (aipapi.Call, Fragments, error) {
	if !hasFragments(call, format) {
		return call, Fragments{}, nil
	}
	call = aipapi.CloneCall(call)
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	prefix := "__aip_" + hex.EncodeToString(nonce[:]) + "_"
	f := Fragments{escapeHTML: format == MessagesToolResult || format == OpenResponsesToolResult || format == GeminiToolResult}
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
		f.slots = append(f.slots, slot)
		return slot.marker
	}
	add := func(b *aipapi.ContentBlob, raw bool) string {
		if b == nil || b.Len() == 0 || projectionErr != nil {
			return ""
		}
		slot := fragment{blob: b, length: b.Len()}
		blank, err := slot.inspect(ctx, raw, format)
		if err != nil {
			projectionErr = err
			return ""
		}
		return addSlot(slot, blank)
	}
	addInlineText := func(s string) string {
		if projectionErr != nil {
			return s
		}
		// Certification is computed here, at the last mile, where the
		// format's escapeHTML mode is fixed and every upstream transform
		// has already run. Anything not fully plain keeps the scan path.
		slot := fragment{text: s, length: int64(len(s)), verbatim: verbatimPlain(s, f.escapeHTML)}
		blank, err := slot.inspectReader(ctx, bufio.NewReader(strings.NewReader(s)), false, format)
		if err != nil {
			projectionErr = err
			return s
		}
		return addSlot(slot, blank)
	}
	visitParts(call, func(p *aipapi.Part) {
		if p.TextBlob != nil {
			if p.Text != "" || (p.Kind != aipapi.PartText && p.Kind != aipapi.PartRefusal && p.Kind != aipapi.PartToolResult) {
				projectionErr = aipapi.ErrInvalidContentBlob
				return
			}
			if format != GeminiToolResult || p.Kind != aipapi.PartToolResult {
				p.Text, p.TextBlob = add(p.TextBlob, false), nil
			}
		}
		if p.TextBlob == nil && inlinePartText(p, format) {
			p.Text = addInlineText(p.Text)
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
				p.Content, projectionErr = projectCustomToolResult(ctx, p.ContentBlob, addSlot)
			case p.Text == "" || format == ChatToolResult || format == ResponsesToolResult:
				token := add(p.ContentBlob, true)
				if format == MessagesToolResult {
					p.Text = token
				} else {
					p.Content, _ = jsoncodec.Marshal(token)
				}
			}
			p.ContentBlob = nil
		}
	}, func(p *aipapi.ContentPart) {
		for _, field := range []struct {
			text *string
			blob **aipapi.ContentBlob
		}{{&p.Text, &p.TextBlob}, {&p.Refusal, &p.RefusalBlob}, {&p.FileData, &p.FileDataBlob}} {
			if *field.blob == nil {
				if len(*field.text) >= inlineSlotThreshold {
					*field.text = addInlineText(*field.text)
				}
				continue
			}
			if *field.text != "" {
				projectionErr = aipapi.ErrInvalidContentBlob
				return
			}
			*field.text, *field.blob = add(*field.blob, false), nil
		}
	}, func(r *aipapi.ToolResultItem) {
		if r.OutputBlob != nil {
			if r.Output != "" {
				projectionErr = aipapi.ErrInvalidContentBlob
				return
			}
			r.Output, r.OutputBlob = add(r.OutputBlob, r.RawOutput), nil
			r.RawOutput = false
		}
		if r.CustomOutputBlob != nil {
			if r.CustomOutput != nil {
				projectionErr = aipapi.ErrInvalidContentBlob
				return
			}
			r.CustomOutput, _ = jsoncodec.Marshal(add(r.CustomOutputBlob, true))
			r.CustomOutputBlob = nil
		}
		if r.OutputBlob == nil && !r.RawOutput && format != GeminiToolResult && len(r.Output) >= inlineSlotThreshold {
			r.Output = addInlineText(r.Output)
		}
	})
	if projectionErr != nil {
		return aipapi.Call{}, Fragments{}, projectionErr
	}
	return call, f, nil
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
	if err := fragments.TrimJoinedInstructions(ctx, projected.Instructions); err != nil {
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
func inlinePartText(p *aipapi.Part, format ToolResultFormat) bool {
	if p.TextBlob != nil || len(p.Text) < inlineSlotThreshold {
		return false
	}
	switch p.Kind {
	case aipapi.PartText, aipapi.PartRefusal:
		return true
	case aipapi.PartToolResult:
		return format != GeminiToolResult
	}
	return false
}

func hasFragments(call aipapi.Call, format ToolResultFormat) bool {
	found := false
	visitParts(call, func(p *aipapi.Part) {
		found = found || p.TextBlob != nil || p.ContentBlob != nil || inlinePartText(p, format)
	},
		func(p *aipapi.ContentPart) {
			found = found || p.TextBlob != nil || p.RefusalBlob != nil || p.FileDataBlob != nil ||
				len(p.Text) >= inlineSlotThreshold || len(p.Refusal) >= inlineSlotThreshold || len(p.FileData) >= inlineSlotThreshold
		},
		func(r *aipapi.ToolResultItem) {
			found = found || r.OutputBlob != nil || r.CustomOutputBlob != nil ||
				(r.OutputBlob == nil && !r.RawOutput && format != GeminiToolResult && len(r.Output) >= inlineSlotThreshold)
		})
	return found
}

func visitParts(call aipapi.Call, legacy func(*aipapi.Part), ordered func(*aipapi.ContentPart), result func(*aipapi.ToolResultItem)) {
	for _, messages := range [][]aipapi.Message{call.Instructions, call.Messages} {
		for i := range messages {
			for j := range messages[i].Parts {
				legacy(&messages[i].Parts[j])
			}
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

func (f Fragments) replacements(skeleton []byte) []replacement {
	var spans []replacement
	for i, slot := range f.slots {
		q, _ := jsoncodec.Marshal(slot.marker)
		marker := string(q[1 : len(q)-1])
		for cursor := 0; cursor < len(skeleton); {
			delta := bytes.Index(skeleton[cursor:], []byte(marker))
			if delta < 0 {
				break
			}
			start := cursor + delta
			cursor = start + len(marker)
			spans = append(spans, replacement{start, cursor, i})
		}
	}
	slices.SortFunc(spans, func(a, b replacement) int { return a.start - b.start })
	return spans
}

func (f Fragments) encoder(skeleton []byte) func(context.Context, io.Writer) error {
	return f.encodeReplacements(skeleton, f.replacements(skeleton))
}

func (f Fragments) encodeReplacements(skeleton []byte, spans []replacement) func(context.Context, io.Writer) error {
	if len(spans) == 0 {
		return nil
	}
	escapeHTML := f.escapeHTML
	return func(ctx context.Context, dst io.Writer) error {
		w := bufio.NewWriterSize(dst, 32<<10)
		cursor := 0
		for _, span := range spans {
			if span.start < cursor {
				return aipapi.ErrInvalidContentBlob
			}
			if _, err := w.Write(skeleton[cursor:span.start]); err != nil {
				return err
			}
			if err := f.slots[span.slot].encode(ctx, w, escapeHTML); err != nil {
				return err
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
	r, err := f.blob.Open()
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	return f.inspectReader(ctx, bufio.NewReader(r), raw, format)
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
		if err := ctx.Err(); err != nil {
			return err
		}
		// The inline source is the string itself: it cannot fail or
		// change length between measure and send. Copy it in bounded
		// chunks so cancellation stays responsive on multi-MiB slots.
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
	r, total, err := f.openSource()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	limited := &io.LimitedReader{R: r, N: total + 1}
	br := bufio.NewReaderSize(limited, 32<<10)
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
	var escape string
	switch c {
	case '\n':
		escape = `\n`
	case '\r':
		escape = `\r`
	case '\t':
		escape = `\t`
	case '\b':
		escape = `\b`
	case '\f':
		escape = `\f`
	case '"':
		escape = `\"`
	case '\\':
		escape = `\\`
	case '\u2028':
		escape = `\u2028`
	case '\u2029':
		escape = `\u2029`
	default:
		if c >= ' ' && (!escapeHTML || (c != '<' && c != '>' && c != '&')) {
			_, err := w.WriteRune(c)
			return err
		}
		const digits = "0123456789abcdef"
		b := [6]byte{'\\', 'u', '0', '0', digits[c>>4], digits[c&15]}
		_, err := w.Write(b[:])
		return err
	}
	_, err := w.WriteString(escape)
	return err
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
