package aipapi

import (
	"bufio"
	"io"
	"strings"
	"unicode"
)

// validJSON checks a raw value using encoding/json's grammar and nesting
// limit. Custom tool payloads additionally trim Unicode space at the edges
// and allow only the given first bytes.
func (b *ContentBlob) validJSON(allowedStarts string) (bool, error) {
	r, err := b.Open()
	if err != nil {
		return false, err
	}
	limited := &io.LimitedReader{R: r, N: b.Len()}
	p := blobJSONParser{input: bufio.NewReader(limited)}
	p.space(allowedStarts != "")
	valid := allowedStarts == "" || strings.IndexByte(allowedStarts, p.peek()) >= 0
	if valid && p.value(0) {
		p.space(allowedStarts != "")
		valid = p.peek() == 0 && p.eof
	} else {
		valid = false
	}

	// Count the whole declared value even if syntax failed early. Verify EOF
	// separately so a source that supplies extra bytes never gets accepted.
	_, drainErr := io.Copy(io.Discard, p.input)
	if p.readErr != nil || drainErr != nil || limited.N != 0 {
		_ = r.Close()
		return false, ErrContentBlobRead
	}
	var extra [1]byte
	_, endErr := io.ReadFull(r, extra[:])
	closeErr := r.Close()
	if endErr != io.EOF || closeErr != nil {
		return false, ErrContentBlobRead
	}
	return valid, nil
}

type blobJSONParser struct {
	input   *bufio.Reader
	readErr error
	eof     bool
}

func (p *blobJSONParser) recordError(err error) {
	if err == io.EOF {
		p.eof = true
	} else if err != nil {
		p.readErr = err
	}
}

func (p *blobJSONParser) peek() byte {
	data, err := p.input.Peek(1)
	if err != nil {
		p.recordError(err)
		return 0
	}
	return data[0]
}

func (p *blobJSONParser) read() byte {
	c, err := p.input.ReadByte()
	p.recordError(err)
	return c
}

func (p *blobJSONParser) eat(c byte) bool {
	if p.peek() != c {
		return false
	}
	p.read()
	return true
}

func (p *blobJSONParser) space(trimUnicode bool) {
	for {
		switch c := p.peek(); c {
		case ' ', '\t', '\r', '\n':
			p.read()
		default:
			if !trimUnicode || (c < 0x80 && c != '\v' && c != '\f') {
				return
			}
			r, _, err := p.input.ReadRune()
			p.recordError(err)
			if err != nil {
				return
			}
			if !unicode.IsSpace(r) {
				_ = p.input.UnreadRune()
				return
			}
		}
	}
}

func (p *blobJSONParser) value(depth int) bool {
	p.space(false)
	switch p.peek() {
	case '{':
		return p.container(depth, '}', true)
	case '[':
		return p.container(depth, ']', false)
	case '"':
		return p.quoted()
	case 't':
		return p.literal("true")
	case 'f':
		return p.literal("false")
	case 'n':
		return p.literal("null")
	default:
		return p.number()
	}
}

func (p *blobJSONParser) container(depth int, end byte, object bool) bool {
	const maxRawJSONDepth = 10_000
	if depth == maxRawJSONDepth {
		return false
	}
	p.read()
	p.space(false)
	if p.eat(end) {
		return true
	}
	for {
		if object {
			if !p.quoted() {
				return false
			}
			p.space(false)
			if !p.eat(':') {
				return false
			}
		}
		if !p.value(depth + 1) {
			return false
		}
		p.space(false)
		if p.eat(end) {
			return true
		}
		if !p.eat(',') {
			return false
		}
		p.space(false)
	}
}

func (p *blobJSONParser) quoted() bool {
	if !p.eat('"') {
		return false
	}
	for {
		// Fill the buffer on demand, then scan ordinary string bytes in place.
		// encoding/json accepts non-UTF-8 bytes here, but rejects unescaped controls.
		if p.peek() == 0 {
			return false
		}
		chunk, _ := p.input.Peek(p.input.Buffered())
		n := 0
		for n < len(chunk) {
			c := chunk[n]
			if c < 0x20 || c == '"' || c == '\\' {
				break
			}
			n++
		}
		_, _ = p.input.Discard(n)
		if n == len(chunk) {
			continue
		}
		switch p.read() {
		case '"':
			return true
		case '\\':
			if !p.escape() {
				return false
			}
		default:
			return false
		}
	}
}

func (p *blobJSONParser) escape() bool {
	switch p.read() {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		return true
	case 'u':
		for range 4 {
			c := p.read()
			if !jsonDigit(c) && (c|0x20 < 'a' || c|0x20 > 'f') {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (p *blobJSONParser) literal(s string) bool {
	for i := range len(s) {
		if p.read() != s[i] {
			return false
		}
	}
	return true
}

func (p *blobJSONParser) number() bool {
	p.eat('-')
	if !p.eat('0') && !p.digits() {
		return false
	}
	if p.eat('.') && !p.digits() {
		return false
	}
	if p.eat('e') || p.eat('E') {
		if !p.eat('+') {
			p.eat('-')
		}
		return p.digits()
	}
	return true
}

func (p *blobJSONParser) digits() bool {
	if !jsonDigit(p.peek()) {
		return false
	}
	for {
		p.read()
		if !jsonDigit(p.peek()) {
			return true
		}
	}
}

func jsonDigit(c byte) bool { return '0' <= c && c <= '9' }
