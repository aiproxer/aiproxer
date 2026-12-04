package diag

import (
	"encoding/json"
	"io"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const hexDigits = "0123456789abcdef"

type identityJSON struct {
	out io.Writer
	buf [1024]byte
	n   int

	blobBuf *[4096]byte
}

func (w *identityJSON) flush() {
	_, _ = w.out.Write(w.buf[:w.n]) // out is the infallible SHA-256 writer.
	w.n = 0
}

func (w *identityJSON) byte(b byte) {
	if w.n == len(w.buf) {
		w.flush()
	}
	w.buf[w.n] = b
	w.n++
}

func (w *identityJSON) literal(s string) { writeJSONSpan(w, s) }

func writeJSONSpan[T ~string | ~[]byte](w *identityJSON, s T) {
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
	w.byte('"')
	writeJSONString(w, str)
	w.byte('"')
}

// Like the wire identity writer, escape straight into the bounded hash buffer.
// This encoder never allocates a copy of an escaped token.
func writeJSONString[T ~string | ~[]byte](w *identityJSON, s T) {
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b >= 0x20 && b < 0x80 && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&' {
			i++
			continue
		}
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
	if raw == nil {
		w.literal("null")
		return true
	}
	if !json.Valid(raw) {
		return false
	}
	var compact rawCompact
	compact.write(w, raw)
	return true
}

func (w *identityJSON) blob(b *aipapi.ContentBlob, raw, emit bool) bool {
	r, err := b.Open()
	if err != nil {
		return false
	}
	ok := w.readBlob(r, b.Len(), raw, emit)
	return r.Close() == nil && ok
}

func (w *identityJSON) readBlob(r io.Reader, length int64, raw, emit bool) bool {
	if w.blobBuf == nil {
		w.blobBuf = new([4096]byte)
	}
	buf := w.blobBuf[:]
	var scan *jsonshape.Scanner
	var compact rawCompact
	switch {
	case !emit:
	case !raw:
		w.byte('"')
	case length == 0:
		w.literal("null")
	default:
		scan = jsonshape.NewRawValueScanner()
	}
	var tail, emptyReads int
	for {
		n, err := r.Read(buf[tail:])
		if err != nil && err != io.EOF {
			return false
		}
		length -= int64(n)
		if length < 0 || (err == io.EOF && length != 0) {
			return false
		}
		if n == 0 && err == nil {
			emptyReads++
			if emptyReads == 100 {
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
		case !raw:
			writeJSONString(w, buf[:end])
		case scan != nil:
			if err := scan.Feed(buf[:end]); err != nil {
				return false
			}
			compact.write(w, buf[:end])
		}
		if err == io.EOF {
			break
		}
		tail = copy(buf, buf[end:tail+n])
	}
	if scan != nil {
		_, err := scan.Finish()
		return err == nil
	}
	if emit && !raw {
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
