package canonicaljson

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strconv"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const hexDigits = "0123456789abcdef"

type identityJSON struct {
	out   io.Writer
	buf   [1024]byte
	n     int
	total int64
	err   error

	blobBuf  *[32 << 10]byte
	metering bool
	validate bool

	leafCtx     context.Context
	leafLookup  MeteringLeafLookup
	leafOrdinal int
}

func (w *identityJSON) flush() {
	if w.validate {
		w.n = 0
		return
	}
	if w.err == nil {
		var n int
		n, w.err = w.out.Write(w.buf[:w.n])
		if w.err == nil && n != w.n {
			w.err = io.ErrShortWrite
		}
		w.total += int64(n)
	}
	w.n = 0
}

func (w *identityJSON) byte(b byte) {
	if w.validate {
		return
	}
	if w.n == len(w.buf) {
		w.flush()
	}
	w.buf[w.n] = b
	w.n++
}

func (w *identityJSON) literal(s string) { writeJSONSpan(w, s) }

func writeJSONSpan[T ~string | ~[]byte](w *identityJSON, s T) {
	if w.validate {
		return
	}
	for len(s) > len(w.buf)-w.n {
		n := len(w.buf) - w.n
		copy(w.buf[w.n:], s[:n])
		w.n += n
		w.flush()
		s = s[n:]
	}
	w.n += copy(w.buf[w.n:], s)
}

func (w *identityJSON) quoted(str string) {
	if w.validate {
		return
	}
	w.byte('"')
	writeJSONString(w, str)
	w.byte('"')
}

// Like the wire identity writer, escape straight into the bounded hash buffer.
// This encoder never allocates a copy of an escaped token.
func writeJSONString[T ~string | ~[]byte](w *identityJSON, s T) {
	if w.validate {
		return
	}
	start := 0
	for i := 0; i < len(s); {
		i += jsonshape.UnescapedASCIIPrefix(s[i:], true)
		if i == len(s) {
			break
		}
		b := s[i]
		if b < 0x80 {
			writeJSONSpan(w, s[start:i])
			w.escapeASCII(b)
			i++
			start = i
			continue
		}
		r, n := utf8.DecodeRuneInString(string(s[i:min(i+utf8.UTFMax, len(s))]))
		escape := ""
		switch {
		case r == utf8.RuneError && n == 1:
			escape = `\ufffd`
		case r == '\u2028':
			escape = `\u2028`
		case r == '\u2029':
			escape = `\u2029`
		}
		if escape != "" {
			writeJSONSpan(w, s[start:i])
			w.literal(escape)
			start = i + n
		}
		i += n
	}
	writeJSONSpan(w, s[start:])
}

func (w *identityJSON) escapeASCII(b byte) {
	switch b {
	case '"', '\\':
		w.byte('\\')
		w.byte(b)
	case '\b':
		w.literal(`\b`)
	case '\f':
		w.literal(`\f`)
	case '\n':
		w.literal(`\n`)
	case '\r':
		w.literal(`\r`)
	case '\t':
		w.literal(`\t`)
	default:
		w.literal(`\u00`)
		w.byte(hexDigits[b>>4])
		w.byte(hexDigits[b&15])
	}
}

type rawCompact struct {
	inString bool
	escaped  bool
}

// write preserves token spelling and member order; RawMessage is compacted,
// not decoded or re-marshaled (in particular, existing escapes stay verbatim).
func (c *rawCompact) write(w *identityJSON, raw []byte) {
	start := 0
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		switch {
		case b == '"' && !c.escaped:
			c.inString = !c.inString
		case !c.inString && (b == ' ' || b == '\t' || b == '\n' || b == '\r'):
			writeJSONSpan(w, raw[start:i])
			start = i + 1
		case b == '<' || b == '>' || b == '&':
			writeJSONSpan(w, raw[start:i])
			w.escapeASCII(b)
			start = i + 1
		case b == 0xe2 && i+2 < len(raw) && raw[i+1] == 0x80 && raw[i+2]&^1 == 0xa8:
			writeJSONSpan(w, raw[start:i])
			w.literal(`\u202`)
			w.byte(hexDigits[raw[i+2]&15])
			i += 2
			start = i + 1
		}
		c.escaped = c.inString && !c.escaped && b == '\\'
	}
	writeJSONSpan(w, raw[start:])
}

func (w *identityJSON) raw(raw []byte) bool {
	if w.validate && w.metering {
		return true
	}
	if w.metering && len(raw) == 0 {
		// An absent carrier is distinct from explicit JSON null.
		w.byte('~')
		return true
	}
	if raw == nil {
		w.literal("null")
		return true
	}
	if !json.Valid(raw) {
		if !w.metering {
			return false
		}
		// Some inline fields admit opaque bytes (e.g. encrypted reasoning
		// without its presence flag). Frame them outside JSON's value syntax
		// so widening still detects byte changes without aliasing valid JSON.
		w.byte('!')
		var size [24]byte
		writeJSONSpan(w, strconv.AppendInt(size[:0], int64(len(raw)), 10))
		w.byte(':')
		writeJSONSpan(w, raw)
		return true
	}
	var compact rawCompact
	compact.write(w, raw)
	return true
}

type rawIdentity struct {
	scan     *jsonshape.Scanner
	compact  rawCompact
	trailing bool
}

func (v *rawIdentity) write(w *identityJSON, raw []byte) bool {
	if err := v.scan.Feed(raw); err != nil {
		return false
	}
	v.compact.write(w, raw)
	return true
}

// Custom tool results allow TrimSpace padding, but their string or array
// value still has JSON grammar. Blob chunks arrive on UTF-8 rune boundaries.
func (v *rawIdentity) writeCustomOutput(w *identityJSON, raw []byte) bool {
	if v.trailing {
		return len(bytes.TrimSpace(raw)) == 0
	}
	if v.scan == nil {
		raw = bytes.TrimLeftFunc(raw, unicode.IsSpace)
		if len(raw) == 0 {
			return true
		}
		if raw[0] != '"' && raw[0] != '[' {
			return false
		}
		v.scan = jsonshape.NewRawValueScanner()
	}
	head := bytes.TrimRightFunc(raw, unicode.IsSpace)
	padding := raw[len(head):]
	if len(bytes.Trim(padding, " \t\r\n")) == 0 {
		return v.write(w, raw)
	}
	if !v.write(w, head) {
		return false
	}
	if v.compact.inString {
		return v.write(w, padding)
	}
	// Non-JSON space outside a string is legal only after the entire value.
	v.trailing = v.finish()
	return v.trailing
}

func (v *rawIdentity) finish() bool {
	if v.trailing {
		return true
	}
	if v.scan == nil {
		return false
	}
	_, err := v.scan.Finish()
	return err == nil
}

type identityBlobKind uint8

const (
	identityText identityBlobKind = iota
	identityRaw
	identityCustomOutput
)

// ErrItemJSON means an item's inline fields cannot be encoded as JSON.
var ErrItemJSON = errors.New("canonical item cannot be encoded as JSON")

// WriteItemJSON streams the compact encoding/json representation of an item,
// including any spill-backed fields. On error the writer may contain a prefix.
var identityJSONPool = sync.Pool{New: func() any { return new(identityJSON) }}

func acquireIdentityJSON(out io.Writer) *identityJSON {
	w, ok := identityJSONPool.Get().(*identityJSON)
	if !ok || w == nil {
		w = new(identityJSON)
	}
	blobBuf := w.blobBuf
	*w = identityJSON{out: out, blobBuf: blobBuf}
	return w
}

func releaseIdentityJSON(w *identityJSON) {
	blobBuf := w.blobBuf
	*w = identityJSON{}
	w.blobBuf = blobBuf
	identityJSONPool.Put(w)
}

func WriteItemJSON(out io.Writer, item aipapi.Item) (int64, error) {
	w := acquireIdentityJSON(out)
	defer releaseIdentityJSON(w)
	ok := false
	if itemTypedEligible(item) {
		ok = writeItemTyped(w, item)
	} else {
		ok = writeItemIdentity(w, reflect.ValueOf(item))
	}
	if !ok && w.err == nil {
		return 0, ErrItemJSON
	}
	w.flush()
	return w.total, w.err
}

// WriteMessageJSON streams the compact encoding/json representation of a legacy
// message, including any spill-backed fields. On error the writer may contain a prefix.
func WriteMessageJSON(out io.Writer, message aipapi.Message) (int64, error) {
	w := acquireIdentityJSON(out)
	defer releaseIdentityJSON(w)
	ok := false
	if messageTypedEligible(message) {
		ok = writeMessageTyped(w, message)
	} else {
		ok = writeMessageIdentity(w, reflect.ValueOf(message))
	}
	if !ok && w.err == nil {
		return 0, errors.New("canonical message cannot be encoded as JSON")
	}
	w.flush()
	return w.total, w.err
}

// WriteBlobString writes the exact blob bytes as a JSON string.
func WriteBlobString(out io.Writer, blob *aipapi.ContentBlob) error {
	w := identityJSON{out: out}
	if !w.blob(blob, identityText, true) && w.err == nil {
		return aipapi.ErrContentBlobRead
	}
	w.flush()
	return w.err
}

// WriteNormalizedBlobString writes a JSON string with CRLF and CR normalized to LF.
// The entire blob is checked even if empty; a failed read may leave a prefix.
func WriteNormalizedBlobString(out io.Writer, blob *aipapi.ContentBlob) error {
	w := identityJSON{out: out}
	w.byte('"')
	var previousCR bool
	write := func(p []byte) {
		if previousCR && len(p) > 0 {
			if p[0] == '\n' {
				p = p[1:]
			}
			previousCR = false
		}
		for len(p) > 0 {
			i := bytes.IndexByte(p, '\r')
			if i < 0 {
				writeJSONString(&w, p)
				break
			}
			writeJSONString(&w, p[:i])
			w.literal(`\n`)
			p = p[i+1:]
			previousCR = len(p) == 0
			if len(p) > 0 && p[0] == '\n' {
				p = p[1:]
			}
		}
	}
	var buffer [32<<10 + utf8.UTFMax]byte
	var n int
	err := blobread.Walk(blob, func(p []byte) error {
		for len(p) > 0 {
			copied := copy(buffer[n:], p)
			p = p[copied:]
			chunk := buffer[:n+copied]
			end := completeUTF8Prefix(chunk)
			write(chunk[:end])
			n = copy(buffer[:], chunk[end:])
		}
		return nil
	})
	if err != nil {
		return err
	}
	write(buffer[:n])
	w.byte('"')
	w.flush()
	return w.err
}

func (w *identityJSON) meteringTextLeaf(size int64, sum [32]byte) {
	if w.validate {
		return
	}
	var digits [32]byte
	var digest [64]byte
	w.byte('[')
	writeJSONSpan(w, strconv.AppendInt(digits[:0], size, 10))
	w.literal(`,"`)
	hex.Encode(digest[:], sum[:])
	writeJSONSpan(w, digest[:])
	w.literal(`"]`)
}

func (w *identityJSON) blob(b *aipapi.ContentBlob, kind identityBlobKind, emit bool) bool {
	if w.metering && kind == identityText {
		sum, err := blobread.Digest(b)
		if err != nil {
			w.err = err
			return false
		}
		if emit {
			length := b.Len()
			if w.leafLookup != nil && !w.validate {
				frame := meteringTextLeafFrame(true, "", length, sum)
				if gotLen, gotSum, ok := w.leafLookup.MeteringLeaf(w.leafCtx, w.leafOrdinal, frame); ok && gotLen == length {
					sum = gotSum
				}
				w.recordMeteringLeaf(frame, length, sum)
				w.leafOrdinal++
			}
			w.meteringTextLeaf(length, sum)
		}
		return true
	}
	r, err := b.Open()
	if err != nil {
		w.err = err
		return false
	}
	if kind == identityCustomOutput && !w.metering {
		kind = identityRaw
	}
	ok := w.readBlob(r, b.Len(), kind, emit)
	if err := r.Close(); err != nil {
		w.err = err
		return false
	}
	return ok
}

func (w *identityJSON) readBlob(r io.Reader, length int64, kind identityBlobKind, emit bool) bool {
	if w.blobBuf == nil {
		w.blobBuf = new([32 << 10]byte)
	}
	buf := w.blobBuf[:]
	var raw rawIdentity
	switch {
	case !emit:
	case kind == identityText:
		w.byte('"')
	case length == 0:
		w.literal("null")
		emit = false
	case kind == identityRaw:
		raw.scan = jsonshape.NewRawValueScanner()
	}
	var tail, emptyReads int
	for {
		n, err := r.Read(buf[tail:])
		if err != nil && err != io.EOF {
			w.err = aipapi.ErrContentBlobRead
			return false
		}
		length -= int64(n)
		if length < 0 || (err == io.EOF && length != 0) {
			w.err = aipapi.ErrContentBlobRead
			return false
		}
		if n == 0 && err == nil {
			emptyReads++
			if emptyReads == 100 {
				w.err = aipapi.ErrContentBlobRead
				return false
			}
			continue
		}
		emptyReads = 0
		end := tail + n
		if err != io.EOF {
			end = completeUTF8Prefix(buf[:end])
		}
		switch {
		case !emit:
		case kind == identityText:
			writeJSONString(w, buf[:end])
		case kind == identityCustomOutput:
			if !raw.writeCustomOutput(w, buf[:end]) {
				return false
			}
		default:
			if !raw.write(w, buf[:end]) {
				return false
			}
		}
		if err == io.EOF {
			break
		}
		tail = copy(buf, buf[end:tail+n])
	}
	if emit {
		if kind != identityText {
			return raw.finish()
		}
		w.byte('"')
	}
	return true
}

// Keep an incomplete UTF-8 suffix for escaping when the next chunk arrives.
func completeUTF8Prefix(p []byte) int {
	for i := len(p) - 1; i >= max(0, len(p)-utf8.UTFMax+1); i-- {
		if utf8.RuneStart(p[i]) {
			if !utf8.FullRune(p[i:]) {
				return i
			}
			break
		}
	}
	return len(p)
}

// SumCall hashes the canonical encoding, optionally preserving opaque metering carriers.
func SumCall(call *aipapi.Call, metering bool) ([32]byte, bool) {
	return SumCallWithMeteringLeaves(context.Background(), call, metering, nil)
}

// SumCallWithMeteringLeaves is SumCall with an optional metering text-leaf
// lookup. A nil lookup is the ordinary cold computation. The lookup is
// consulted only for metering text leaves when metering is true; the
// validate-only path (ValidateMeteringCall) never carries a lookup, so
// pure validation performs no memo work.
func SumCallWithMeteringLeaves(ctx context.Context, call *aipapi.Call, metering bool, lookup MeteringLeafLookup) ([32]byte, bool) {
	h := sha256.New()
	if metering {
		_, _ = h.Write([]byte("aip.ordered-metering.v2\x00"))
	}
	w := identityJSON{out: h, metering: metering, leafCtx: ctx, leafLookup: lookup}
	if !writeCallIdentity(&w, reflect.ValueOf(call).Elem()) {
		return [32]byte{}, false
	}
	w.flush()
	var sum [32]byte
	h.Sum(sum[:0])
	return sum, true
}

// ValidateMeteringCall reports exactly whether SumCall(call, true) can
// canonicalize the call: the same shape grammar, blob reads, and close checks,
// with no digest, escaping, or preimage writes.
func ValidateMeteringCall(call *aipapi.Call) bool {
	w := identityJSON{metering: true, validate: true}
	return writeCallIdentity(&w, reflect.ValueOf(call).Elem())
}
