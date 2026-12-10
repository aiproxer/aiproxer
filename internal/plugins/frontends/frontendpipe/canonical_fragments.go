package frontendpipe

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// FragmentMode describes how a decoder may use a wire value. The canonical
// field, not the wire path, decides whether the value is stored as text or JSON.
type FragmentMode uint8

const (
	fragmentNone FragmentMode = iota
	SpillString
	SpillRaw
	// SpillJoinedString marks a text component concatenated verbatim by a decoder.
	SpillJoinedString
	// SpillDiscardableString is for strings that the decoder either carries
	// verbatim or ignores according to a discriminator. Opaque retention
	// requires an exact replay, not dropping the string.
	SpillDiscardableString
	fragmentKeepVerbatim
)

// SpillFields selects potential fragment spans by their protocol path. It must
// not select identifiers, references, schemas, or controls.
type SpillFields func(jsonshape.Event) FragmentMode

func (f SpillFields) selectFragment(e jsonshape.Event) FragmentMode {
	if f != nil {
		return f(e)
	}
	return fragmentNone
}

// FragmentPaths builds a path selector for text and raw canonical fields.
func FragmentPaths(text, raw [][]string, discardable ...[]string) SpillFields {
	return func(e jsonshape.Event) FragmentMode {
		for _, path := range discardable {
			if mode := fragmentAt(e, SpillDiscardableString, path...); mode != fragmentNone {
				return mode
			}
		}
		for _, path := range text {
			if mode := fragmentAt(e, SpillString, path...); mode != fragmentNone {
				return mode
			}
		}
		for _, path := range raw {
			if mode := fragmentAt(e, SpillRaw, path...); mode != fragmentNone {
				return mode
			}
		}
		return fragmentNone
	}
}

// JoinStrings selects string components that a decoder concatenates verbatim.
func (f SpillFields) JoinStrings(path ...string) SpillFields {
	return func(e jsonshape.Event) FragmentMode {
		if mode := fragmentAt(e, SpillJoinedString, path...); mode != fragmentNone {
			return mode
		}
		return f.selectFragment(e)
	}
}

// KeepVerbatimAbove preserves codec byte limits on a container whose original
// size could be hidden by replacing one or more of its children.
func (f SpillFields) KeepVerbatimAbove(limit int64, path ...string) SpillFields {
	return func(e jsonshape.Event) FragmentMode {
		if e.Length > limit && slices.Equal(e.Path, path) {
			return fragmentKeepVerbatim
		}
		return f.selectFragment(e)
	}
}

// Arrays do not contribute a path component.
func fragmentAt(e jsonshape.Event, mode FragmentMode, path ...string) FragmentMode {
	if !slices.Equal(e.Path, path) {
		return fragmentNone
	}
	switch mode {
	case SpillString, SpillDiscardableString, SpillJoinedString:
		if e.Type == jsonshape.EventString && e.Length <= aipapi.MaxPartJSONBytes {
			return mode
		}
	case SpillRaw:
		if e.Length <= aipapi.MaxPartJSONBytes && (e.Type == jsonshape.EventObjectEnd || e.Type == jsonshape.EventArrayEnd || e.Type == jsonshape.EventString) {
			return mode
		}
	}
	return fragmentNone
}

type fragmentSpan struct {
	jsonshape.Span
	kind FragmentMode
}

type fragmentPlan struct {
	span               fragmentSpan
	total, first, last int64
	token, wire        string
	used               int
	borrowed           aipapi.BlobSource
}

func (c *canonicalCapture) compact(ctx context.Context, session *spill.Session, backing *retainedBody) ([]byte, []*fragmentPlan, error) {
	if len(c.candidates) == 0 {
		return nil, nil, nil
	}
	// Keep only outer replacement spans when the candidate regions overlap.
	slices.SortFunc(c.candidates, func(a, b fragmentSpan) int {
		if a.Offset < b.Offset {
			return -1
		}
		if a.Offset > b.Offset {
			return 1
		}
		return 0
	})
	plans := make([]*fragmentPlan, 0, len(c.candidates))
	prefix := "aipfragment_" + rand.Text() + "_"
	var pos int64
	size := c.size
	for _, span := range c.candidates {
		if span.Offset < pos {
			continue
		}
		p := &fragmentPlan{span: span, token: prefix + strconv.Itoa(len(plans))}
		switch span.kind {
		case SpillString, SpillDiscardableString, SpillJoinedString:
			stats := &stringSpanStats{}
			var err error
			p.borrowed, err = session.BorrowCaptureRange(ctx, span.Offset+1, span.Length-2, stats.inspectVerbatim)
			if err != nil && !errors.Is(err, errNotVerbatim) {
				return nil, nil, err
			}
			if p.borrowed == nil {
				*stats = stringSpanStats{}
				r := newStringSpanReader(ctx, c.section(ctx, span.Offset, span.Length), span.Length, false)
				if _, err := io.Copy(stats, r); err != nil {
					return nil, nil, err
				}
			}
			if (span.kind != SpillJoinedString && stats.size < session.ThresholdBytes()) || (stats.last == 0 && span.kind == SpillString) {
				continue
			}
			if span.kind != SpillString {
				stats.first, stats.last = 0, stats.size
			}
			p.total, p.first, p.last = stats.size, stats.first, stats.last
			val := p.token
			if stats.first != 0 {
				val = " " + val
			}
			if stats.last != stats.size {
				val += " "
			}
			if span.kind == SpillJoinedString {
				p.token += "_"
				val = p.token
			}
			p.wire = strconv.Quote(val)
		case SpillRaw:
			var first [1]byte
			if _, err := io.ReadFull(c.section(ctx, span.Offset, 1), first[:]); err != nil {
				return nil, nil, err
			}
			// Preserve the original value category.
			switch first[0] {
			case '{':
				p.wire = `{"` + p.token + `":0}`
			case '[':
				p.wire = `["` + p.token + `"]`
			case '"':
				p.wire = strconv.Quote(p.token)
			default:
				continue
			}
		}
		plans = append(plans, p)
		size += int64(len(p.wire)) - span.Length
		pos = span.Offset + span.Length
	}
	if len(plans) == 0 {
		return nil, nil, nil
	}
	if size > int64(^uint(0)>>1) {
		return nil, nil, spill.ErrSpillRead
	}
	release, err := backing.reserve(ctx, size)
	if err != nil {
		return nil, nil, err
	}
	backing.release = release
	out := make([]byte, int(size))
	remaining := out
	pos = 0
	for _, p := range plans {
		gap := p.span.Offset - pos
		if _, err := io.ReadFull(c.section(ctx, pos, gap), remaining[:gap]); err != nil {
			return nil, nil, err
		}
		remaining = remaining[gap:]
		remaining = remaining[copy(remaining, p.wire):]
		pos = p.span.Offset + p.span.Length
	}
	if _, err := io.ReadFull(c.section(ctx, pos, c.size-pos), remaining); err != nil {
		return nil, nil, err
	}
	return out, plans, nil
}

type stringSpanStats struct{ size, first, last int64 }

var errNotVerbatim = errors.New("frontendpipe: string requires decoding")

func (s *stringSpanStats) inspectVerbatim(p []byte) error {
	if jsonshape.UnescapedASCIIPrefix(p, false) != len(p) {
		return errNotVerbatim
	}
	_, _ = s.Write(p)
	return nil
}

func (s *stringSpanStats) Write(p []byte) (int, error) {
	// Reader writes complete decoded UTF-8 fragments. ASCII runs need no
	// per-rune work between the first and last non-space byte.
	leading := bytes.TrimLeftFunc(p, unicode.IsSpace)
	if len(leading) > 0 {
		if s.last == 0 {
			s.first = s.size + int64(len(p)-len(leading))
		}
		trailing := bytes.TrimRightFunc(leading, unicode.IsSpace)
		s.last = s.size + int64(len(p)-len(leading)+len(trailing))
	}
	s.size += int64(len(p))
	return len(p), nil
}

// stringSpanReader reuses the scanner's JSON escape and surrogate semantics.
// The resolver writes at most one scan chunk before control returns to Read.
type stringSpanReader struct {
	src     io.Reader
	scan    *jsonshape.Scanner
	buf     bytes.Buffer
	scratch [8 << 10]byte
	quoted  bool
	err     error
}

func newStringSpanReader(ctx context.Context, src io.Reader, length int64, quoted bool) *stringSpanReader {
	r := &stringSpanReader{src: src, quoted: quoted}
	if quoted {
		r.buf.WriteByte('"')
	}
	r.scan = jsonshape.NewScanner(ctx, jsonshape.Limits{MaxBytes: length}, jsonshape.WithStringWriterResolver(func(jsonshape.StringContext) (io.Writer, error) { return r, nil }))
	return r
}

func (r *stringSpanReader) Write(p []byte) (int, error) {
	if !r.quoted {
		return r.buf.Write(p)
	}
	// encoding/json's standard escaping, including the default HTML policy.
	encoded, err := jsoncodec.Marshal(string(p))
	if err != nil {
		return 0, err
	}
	r.buf.Write(encoded[1 : len(encoded)-1])
	return len(p), nil
}

func (r *stringSpanReader) fill() {
	n, err := r.src.Read(r.scratch[:])
	if n != 0 {
		r.err = r.scan.Feed(r.scratch[:n])
	}
	if r.err != nil {
		return
	}
	if err == io.EOF {
		if _, finishErr := r.scan.Finish(); finishErr != nil {
			r.err = finishErr
			return
		}
		if r.quoted {
			r.buf.WriteByte('"')
		}
	}
	r.err = err
}

func (r *stringSpanReader) Read(p []byte) (int, error) {
	for r.buf.Len() == 0 && r.err == nil {
		r.fill()
	}
	if r.buf.Len() == 0 {
		return 0, r.err
	}
	return r.buf.Read(p)
}

func (r *stringSpanReader) WriteTo(w io.Writer) (int64, error) {
	var total int64
	for {
		n, err := r.buf.WriteTo(w)
		total += n
		if err != nil {
			return total, err
		}
		if r.err == io.EOF {
			return total, nil
		}
		if r.err != nil {
			return total, r.err
		}
		r.fill()
	}
}

// captureTextRange is valid only when the scanner proved the original string
// contains unescaped ASCII and the decoder selected the corresponding text.
func (p *fragmentPlan) captureTextRange(representation string, slot fragmentSlot) (int64, int64, bool) {
	if p.borrowed == nil || slot.raw != nil || slot.exactJSON {
		return 0, 0, false
	}
	if representation == p.token {
		return p.span.Offset + 1 + p.first, p.last - p.first, true
	}
	if representation == p.wire[1:len(p.wire)-1] {
		return p.span.Offset + 1, p.total, true
	}
	return 0, 0, false
}

func (p *fragmentPlan) reader(ctx context.Context, c *canonicalCapture, representation string, slot fragmentSlot) (io.Reader, int64, error) {
	open := func() io.Reader { return c.section(ctx, p.span.Offset, p.span.Length) }
	if p.span.kind == SpillRaw || slot.exactJSON {
		if representation != p.wire {
			return nil, 0, nil
		}
		return open(), p.span.Length, nil
	}
	if slot.raw != nil {
		if representation != p.wire {
			return nil, 0, nil
		}
		makeReader := func() *stringSpanReader { return newStringSpanReader(ctx, open(), p.span.Length, true) }
		n, err := io.Copy(io.Discard, makeReader())
		return makeReader(), n, err
	}
	r := newStringSpanReader(ctx, open(), p.span.Length, false)
	switch {
	case representation == p.token:
		if _, err := io.CopyN(io.Discard, r, p.first); err != nil {
			return nil, 0, err
		}
		n := p.last - p.first
		return io.LimitReader(r, n), n, nil
	case representation == p.wire[1:len(p.wire)-1]:
		return r, p.total, nil
	default:
		return nil, 0, nil
	}
}

type fragmentSlot struct {
	text      *string
	raw       *jsoncodec.RawMessage
	blob      **aipapi.ContentBlob
	exactJSON bool
}

func (s fragmentSlot) set(data []byte, blob *aipapi.ContentBlob) {
	*s.blob = blob
	if s.raw != nil {
		*s.raw = data
	} else {
		*s.text = string(data)
	}
}

func (s fragmentSlot) size() int {
	if s.raw != nil {
		return len(*s.raw)
	}
	return len(*s.text)
}

func (s fragmentSlot) reader() io.Reader {
	if s.raw != nil {
		return bytes.NewReader(*s.raw)
	}
	return strings.NewReader(*s.text)
}

// visitFragments visits the canonical fields that may carry wire fragments.
// References are deliberately absent, including data URLs that canonicalization
// represents as references.
func visitFragments(call *aipapi.Call, visit func(fragmentSlot) error) error {
	return aipapi.WalkBlobSlots(call, func(value aipapi.BlobSlotValue) error {
		if !value.Allowed {
			return nil
		}
		return visit(fragmentSlot{text: value.Text, raw: value.Raw, blob: value.Blob, exactJSON: value.ExactJSON})
	})
}

type joinedFragmentReader struct {
	open   func() io.Reader
	reader io.Reader
}

func (r *joinedFragmentReader) Read(p []byte) (int, error) {
	if r.reader == nil {
		if r.open == nil {
			return 0, io.EOF
		}
		r.reader = r.open()
	}
	n, err := r.reader.Read(p)
	if err == io.EOF {
		r.reader = nil
		r.open = nil
	}
	return n, err
}

// joinedTokens recognizes the request's random prefix and its numeric suffix.
func joinedTokens(text, prefix string) func(func(int, int) bool) {
	return func(yield func(int, int) bool) {
		for from := 0; from < len(text); {
			at := strings.Index(text[from:], prefix)
			if at < 0 {
				return
			}
			start := from + at
			from = start + len(prefix)
			end := from
			for end < len(text) && text[end] >= '0' && text[end] <= '9' {
				end++
			}
			if end > from && end < len(text) && text[end] == '_' {
				from = end + 1
				if !yield(start, from) {
					return
				}
			}
		}
	}
}

func restoreFragments(ctx context.Context, session *spill.Session, c *canonicalCapture, call *aipapi.Call, plans []*fragmentPlan) (bool, error) {
	if call == nil {
		return false, nil
	}
	bindings := make(map[string]*fragmentPlan, 3*len(plans))
	var joinedPrefix string
	for _, p := range plans {
		if p.span.kind == SpillJoinedString && joinedPrefix == "" {
			joinedPrefix = p.token[:strings.LastIndex(strings.TrimSuffix(p.token, "_"), "_")+1]
		}
		bindings[p.wire] = p
		if p.span.kind != SpillRaw {
			bindings[p.token] = p
			bindings[p.wire[1:len(p.wire)-1]] = p
		}
	}
	var apply []func()
	err := visitFragments(call, func(slot fragmentSlot) error {
		var reader io.Reader
		var n int64
		var matched []*fragmentPlan
		var representation string
		if slot.raw != nil {
			if slot.size() > 128 {
				return nil
			}
			representation = string(*slot.raw)
		} else {
			representation = *slot.text
		}
		if p := bindings[representation]; p != nil {
			if off, size, ok := p.captureTextRange(representation, slot); ok && size >= session.ThresholdBytes() {
				if size > aipapi.MaxPartTextBytes {
					return errSpillFallback
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				source := p.borrowed
				if off != p.span.Offset+1 || size != p.total {
					var err error
					source, err = session.BorrowCaptureRange(ctx, off, size, nil)
					if err != nil {
						return err
					}
				}
				if source != nil {
					blob, err := aipapi.NewContentBlob(source)
					if err != nil {
						return err
					}
					apply = append(apply, func() { slot.set(nil, blob) })
					p.used++
					return nil
				}
			}
			var err error
			reader, n, err = p.reader(ctx, c, representation, slot)
			if err != nil || reader == nil {
				return err
			}
			matched = append(matched, p)
		} else if joinedPrefix != "" && slot.text != nil {
			var sources []io.Reader
			offset := 0
			for start, end := range joinedTokens(representation, joinedPrefix) {
				p := bindings[representation[start:end]]
				if p == nil || p.span.kind != SpillJoinedString {
					continue
				}
				sources = append(sources, strings.NewReader(representation[offset:start]),
					&joinedFragmentReader{open: func() io.Reader {
						src := c.section(ctx, p.span.Offset, p.span.Length)
						return newStringSpanReader(ctx, src, p.span.Length, false)
					}})
				n += int64(start-offset) + p.total
				offset = end
				matched = append(matched, p)
			}
			if len(matched) == 0 {
				return nil
			}
			sources = append(sources, strings.NewReader(representation[offset:]))
			n += int64(len(representation) - offset)
			reader = io.MultiReader(sources...)
		} else {
			return nil
		}
		if slot.text != nil && n > aipapi.MaxPartTextBytes {
			return errSpillFallback
		}
		if n < session.ThresholdBytes() {
			data, err := io.ReadAll(reader)
			if err != nil {
				return err
			}
			apply = append(apply, func() { slot.set(data, nil) })
		} else {
			source, err := session.Store(reader, n)
			if err != nil {
				return err
			}
			if source == nil {
				return errSpillFallback
			}
			blob, err := aipapi.NewContentBlob(source)
			if err != nil {
				return err
			}
			apply = append(apply, func() { slot.set(nil, blob) })
		}
		for _, p := range matched {
			p.used++
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	var checked []byte
	for _, p := range plans {
		if p.used == 1 {
			continue
		}
		if p.used != 0 || p.span.kind != SpillDiscardableString && p.span.kind != SpillJoinedString {
			return false, nil
		}
		if checked == nil {
			var err error
			checked, err = jsoncodec.Marshal(call)
			if err != nil {
				return false, nil
			}
		}
		if bytes.Contains(checked, []byte(p.token)) {
			return false, nil
		}
	}
	for _, update := range apply {
		update()
	}
	return call.ValidateForAssembly() == nil, nil
}

func spillDecoded(ctx context.Context, session *spill.Session, call *aipapi.Call) error {
	if call == nil {
		return nil
	}
	var apply []func()
	err := visitFragments(call, func(slot fragmentSlot) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if *slot.blob != nil || int64(slot.size()) < session.ThresholdBytes() {
			return nil
		}
		source, err := session.Store(slot.reader(), int64(slot.size()))
		if err != nil {
			return err
		}
		if source == nil {
			return errSpillFallback
		}
		value, err := aipapi.NewContentBlob(source)
		if err != nil {
			return err
		}
		apply = append(apply, func() { slot.set(nil, value) })
		return nil
	})
	if err == nil {
		for _, update := range apply {
			update()
		}
	}
	return err
}

var errSpillFallback = errors.New("frontendpipe: keep request inline")

func decodeCompact(ctx context.Context, session *spill.Session, c *canonicalCapture, backing *retainedBody, decode func([]byte) (*Decoded, error)) (*Decoded, error) {
	defer backing.close()
	body, plans, err := c.compact(ctx, session, backing)
	if err != nil || len(plans) == 0 {
		return nil, err
	}
	decoded, err := decode(body)
	if err != nil || decoded == nil || decoded.Call == nil {
		return nil, nil // The exact codec owns errors for the original wire body.
	}
	_, hasCacheAnchors, err := decoded.Call.OrderedCacheBreakpoints()
	if err != nil || hasCacheAnchors && aipapi.ResolveOrderedCacheBreakpoints(*decoded.Call) != nil {
		return nil, nil
	}
	if ok, err := restoreFragments(ctx, session, c, decoded.Call, plans); !ok || err != nil {
		return nil, err
	}
	if hasCacheAnchors && aipapi.RestoreOrderedCacheBreakpointDigests(decoded.Call) != nil {
		return nil, nil
	}
	return decoded, spillDecoded(ctx, session, decoded.Call)
}

func decodeCaptured(ctx context.Context, session *spill.Session, c *canonicalCapture, retained *retainedBody, noTap, compact bool, decode func([]byte) (*Decoded, error)) (*Decoded, []byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	fallback := c.inlineFallback
	if noTap && compact && !c.keepVerbatim && !fallback && len(c.blocks) != 0 {
		backing := retainedBody{limiter: retained.limiter}
		decoded, err := decodeCompact(ctx, session, c, &backing, decode)
		switch {
		case errors.Is(err, errSpillFallback):
			fallback = true
		case err != nil:
			return nil, nil, err
		case decoded != nil:
			c.tail = nil
			retained.close()
			return decoded, nil, nil
		}
	}
	// Exact replay owns a separate reservation until it has copied the live tail.
	body, err := c.bytes(ctx, retained)
	if err != nil {
		return nil, nil, err
	}
	decoded, err := decode(body)
	if err == nil && decoded != nil && !fallback {
		if err = spillDecoded(ctx, session, decoded.Call); errors.Is(err, errSpillFallback) {
			err = nil
		}
	}
	if noTap && err == nil {
		body = nil
	}
	return decoded, body, err
}
