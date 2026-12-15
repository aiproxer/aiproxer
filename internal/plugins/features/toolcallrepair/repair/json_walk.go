package repair

import (
	"context"
	"math"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/plugins/features/toolcallrepair/repair/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

type jsonWalkMode uint8

const (
	jsonWalkPreflight jsonWalkMode = iota
	jsonWalkPlain
	jsonWalkOrdered
)

// walkJSON enforces a jsonshape.Limits profile while walking JSON in one pass.
// jsonWalkPreflight collects Result statistics without materializing values;
// jsonWalkPlain builds map[string]any/[]any (the jsonschema compiler's input);
// jsonWalkOrdered builds the key-ordered tree repair operates on. Failures
// mirror the original token-preflight check ordering: token count before
// parent counts and depth, complete-scalar syntax before token count, parent
// count before string/number length, duplicate before object-key count and key
// length.
func walkJSON(ctx context.Context, data []byte, limits jsonshape.Limits, mode jsonWalkMode) (any, jsonshape.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	result := jsonshape.Result{Bytes: len(data)}
	if err := ctx.Err(); err != nil {
		return nil, result, jsonWalkCanceledError(err)
	}
	if int64(len(data)) > limits.MaxBytes {
		return nil, result, &jsonshape.Error{Kind: jsonshape.KindTooLarge, Limit: int(limits.MaxBytes), Value: len(data)}
	}
	if !utf8.Valid(data) {
		return nil, result, &jsonshape.Error{Kind: jsonshape.KindInvalidUTF8, Msg: "invalid UTF-8"}
	}
	if jsonWhitespaceOnly(data) {
		return nil, result, jsonWalkMalformed(jsonshape.MalformedEmpty, "empty JSON body")
	}
	p := &jsonWalker{
		data:   data,
		limits: limits,
		mode:   mode,
		stack:  make([]jsonFrame, 0, 8),
	}
	err := p.run(ctx)
	result.Tokens = p.tokens
	result.MaxDepth = p.maxDepth
	return p.root, result, err
}

func jsonWalkMalformed(reason jsonshape.MalformedReason, msg string) *jsonshape.Error {
	return &jsonshape.Error{Kind: jsonshape.KindMalformed, Reason: reason, Msg: msg}
}

func jsonSyntaxError() *jsonshape.Error {
	return jsonWalkMalformed(jsonshape.MalformedSyntax, "malformed JSON")
}

func jsonWalkCanceledError(err error) *jsonshape.Error {
	if err == nil {
		err = context.Canceled
	}
	return jsonshape.CanceledError(err)
}

func jsonWhitespaceOnly(data []byte) bool {
	for _, b := range data {
		if !isJSONWhitespace(b) {
			return false
		}
	}
	return true
}

type jsonFrameState uint8

const (
	jsonObjKeyOrEnd jsonFrameState = iota
	jsonObjKey
	jsonObjColon
	jsonObjValue
	jsonObjCommaOrEnd
	jsonArrValueOrEnd
	jsonArrValue
	jsonArrCommaOrEnd
)

type jsonFrame struct {
	object     bool
	state      jsonFrameState
	count      int
	pendingKey string
	keyIsNew   bool
	ordered    orderedObject
	plain      map[string]any
	seen       map[string]struct{}
	arr        []any
}

type jsonWalker struct {
	data     []byte
	limits   jsonshape.Limits
	mode     jsonWalkMode
	pos      int
	tokens   int
	maxDepth int
	root     any
	rootDone bool
	stack    []jsonFrame
}

func (p *jsonWalker) run(ctx context.Context) error {
	for {
		p.skipWS()
		if err := ctx.Err(); err != nil {
			return jsonWalkCanceledError(err)
		}
		if p.pos >= len(p.data) {
			if len(p.stack) > 0 {
				return jsonWalkMalformed(jsonshape.MalformedIncomplete, "incomplete JSON body")
			}
			if !p.rootDone {
				return jsonWalkMalformed(jsonshape.MalformedEmpty, "empty JSON body")
			}
			return nil
		}
		b := p.data[p.pos]
		if len(p.stack) == 0 {
			if p.rootDone {
				return p.trailing(b)
			}
			if err := p.startValue(b); err != nil {
				return err
			}
			continue
		}
		top := &p.stack[len(p.stack)-1]
		switch top.state {
		case jsonObjKeyOrEnd:
			switch b {
			case '}':
				if err := p.closeContainer(); err != nil {
					return err
				}
			case '"':
				if err := p.key(); err != nil {
					return err
				}
			default:
				return jsonSyntaxError()
			}
		case jsonObjKey:
			if b != '"' {
				return jsonSyntaxError()
			}
			if err := p.key(); err != nil {
				return err
			}
		case jsonObjColon:
			if b != ':' {
				return jsonSyntaxError()
			}
			p.pos++
			top.state = jsonObjValue
		case jsonObjValue:
			if err := p.startValue(b); err != nil {
				return err
			}
		case jsonArrValueOrEnd:
			if b == ']' {
				if err := p.closeContainer(); err != nil {
					return err
				}
			} else if err := p.startValue(b); err != nil {
				return err
			}
		case jsonArrValue:
			if err := p.startValue(b); err != nil {
				return err
			}
		case jsonObjCommaOrEnd:
			switch b {
			case ',':
				p.pos++
				top.state = jsonObjKey
			case '}':
				if err := p.closeContainer(); err != nil {
					return err
				}
			default:
				return jsonSyntaxError()
			}
		case jsonArrCommaOrEnd:
			switch b {
			case ',':
				p.pos++
				top.state = jsonArrValue
			case ']':
				if err := p.closeContainer(); err != nil {
					return err
				}
			default:
				return jsonSyntaxError()
			}
		}
	}
}

func (p *jsonWalker) skipWS() {
	for p.pos < len(p.data) && isJSONWhitespace(p.data[p.pos]) {
		p.pos++
	}
}

func (p *jsonWalker) countToken() error {
	p.tokens++
	if p.tokens > p.limits.MaxTokens {
		return &jsonshape.Error{Kind: jsonshape.KindTooManyTokens, Limit: p.limits.MaxTokens, Value: p.tokens}
	}
	return nil
}

// countValueStart applies the parent-array element limit at the same moment
// the token preflight does: at a container start token, and at scalar
// completion. Object parents were already counted at the key token.
func (p *jsonWalker) countValueStart() error {
	if len(p.stack) == 0 {
		return nil
	}
	top := &p.stack[len(p.stack)-1]
	if top.object {
		return nil
	}
	top.count++
	if top.count > p.limits.MaxArrayElems {
		return &jsonshape.Error{Kind: jsonshape.KindTooManyItems, Limit: p.limits.MaxArrayElems, Value: top.count}
	}
	return nil
}

func (p *jsonWalker) startValue(b byte) error {
	switch {
	case b == '{' || b == '[':
		if err := p.countToken(); err != nil {
			return err
		}
		if err := p.countValueStart(); err != nil {
			return err
		}
		depth := len(p.stack) + 1
		if depth > p.limits.MaxDepth {
			return &jsonshape.Error{Kind: jsonshape.KindTooDeep, Limit: p.limits.MaxDepth, Value: depth}
		}
		p.pos++
		if b == '{' {
			frame := jsonFrame{object: true, state: jsonObjKeyOrEnd}
			switch p.mode {
			case jsonWalkOrdered:
				frame.ordered = orderedObject{values: make(map[string]any)}
			case jsonWalkPlain:
				frame.plain = make(map[string]any)
			case jsonWalkPreflight:
				if p.limits.RejectDuplicateNames {
					frame.seen = make(map[string]struct{})
				}
			}
			p.stack = append(p.stack, frame)
		} else {
			p.stack = append(p.stack, jsonFrame{state: jsonArrValueOrEnd})
		}
		p.maxDepth = max(p.maxDepth, depth)
		return nil
	case b == '"':
		s, next, ok := scanJSONString(p.data, p.pos)
		if !ok {
			return jsonSyntaxError()
		}
		if err := p.countToken(); err != nil {
			return err
		}
		if err := p.countValueStart(); err != nil {
			return err
		}
		if len(s) > p.limits.MaxStringBytes {
			return &jsonshape.Error{Kind: jsonshape.KindStringTooLong, Limit: p.limits.MaxStringBytes, Value: len(s)}
		}
		p.pos = next
		p.deliver(s)
		return nil
	case b == 't' || b == 'f' || b == 'n':
		next, v, ok := scanJSONLiteral(p.data, p.pos)
		if !ok {
			return jsonSyntaxError()
		}
		if err := p.countToken(); err != nil {
			return err
		}
		if err := p.countValueStart(); err != nil {
			return err
		}
		p.pos = next
		p.deliver(v)
		return nil
	case b == '-' || ('0' <= b && b <= '9'):
		next, ok := scanJSONNumber(p.data, p.pos)
		if !ok {
			return jsonSyntaxError()
		}
		if err := p.countToken(); err != nil {
			return err
		}
		if err := p.countValueStart(); err != nil {
			return err
		}
		if next-p.pos > p.limits.MaxNumberBytes {
			return &jsonshape.Error{Kind: jsonshape.KindNumberTooLong, Limit: p.limits.MaxNumberBytes, Value: next - p.pos}
		}
		var v any
		if p.mode != jsonWalkPreflight {
			v = jsoncodec.Number(string(p.data[p.pos:next]))
		}
		p.pos = next
		p.deliver(v)
		return nil
	default:
		return jsonSyntaxError()
	}
}

func (p *jsonWalker) key() error {
	s, next, ok := scanJSONString(p.data, p.pos)
	if !ok {
		return jsonSyntaxError()
	}
	if err := p.countToken(); err != nil {
		return err
	}
	top := &p.stack[len(p.stack)-1]
	dup := false
	switch p.mode {
	case jsonWalkOrdered:
		_, dup = top.ordered.values[s]
	case jsonWalkPlain:
		_, dup = top.plain[s]
	case jsonWalkPreflight:
		if top.seen != nil {
			_, dup = top.seen[s]
		}
	}
	if dup && p.limits.RejectDuplicateNames {
		return &jsonshape.Error{Kind: jsonshape.KindDuplicateName, Msg: "duplicate object member name"}
	}
	top.count++
	if top.count > p.limits.MaxObjectKeys {
		return &jsonshape.Error{Kind: jsonshape.KindTooManyItems, Limit: p.limits.MaxObjectKeys, Value: top.count}
	}
	if len(s) > p.limits.MaxKeyBytes {
		return &jsonshape.Error{Kind: jsonshape.KindKeyTooLong, Limit: p.limits.MaxKeyBytes, Value: len(s)}
	}
	top.keyIsNew = !dup
	switch p.mode {
	case jsonWalkOrdered:
		if top.keyIsNew {
			top.ordered.values[s] = nil
		}
	case jsonWalkPlain:
		if top.keyIsNew {
			top.plain[s] = nil
		}
	case jsonWalkPreflight:
		if top.seen != nil {
			top.seen[s] = struct{}{}
		}
	}
	top.pendingKey = s
	top.state = jsonObjColon
	p.pos = next
	return nil
}

func (p *jsonWalker) closeContainer() error {
	if err := p.countToken(); err != nil {
		return err
	}
	p.pos++
	frame := p.stack[len(p.stack)-1]
	p.stack = p.stack[:len(p.stack)-1]
	switch p.mode {
	case jsonWalkOrdered:
		if frame.object {
			p.deliver(frame.ordered)
			return nil
		}
		p.deliver(nonNilArray(frame.arr))
		return nil
	case jsonWalkPlain:
		if frame.object {
			p.deliver(frame.plain)
			return nil
		}
		p.deliver(nonNilArray(frame.arr))
		return nil
	default:
		p.deliver(nil)
		return nil
	}
}

func nonNilArray(arr []any) []any {
	if arr == nil {
		return []any{}
	}
	return arr
}

func (p *jsonWalker) deliver(v any) {
	if len(p.stack) == 0 {
		if p.mode != jsonWalkPreflight {
			p.root = v
		}
		p.rootDone = true
		return
	}
	top := &p.stack[len(p.stack)-1]
	if top.object {
		switch p.mode {
		case jsonWalkOrdered:
			if top.keyIsNew {
				top.ordered.keys = append(top.ordered.keys, top.pendingKey)
			}
			top.ordered.values[top.pendingKey] = v
		case jsonWalkPlain:
			top.plain[top.pendingKey] = v
		}
		top.state = jsonObjCommaOrEnd
		return
	}
	if p.mode != jsonWalkPreflight {
		top.arr = append(top.arr, v)
	}
	top.state = jsonArrCommaOrEnd
}

// trailing consumes one trailing token the way the token preflight counts it
// (token limit first, complete-token syntax before counting), then reports
// multiple root values, matching PreflightWithContext for a second root.
func (p *jsonWalker) trailing(b byte) error {
	switch {
	case b == '{' || b == '[':
		if err := p.countToken(); err != nil {
			return err
		}
	case b == '"':
		if _, _, ok := scanJSONString(p.data, p.pos); !ok {
			return jsonSyntaxError()
		}
		if err := p.countToken(); err != nil {
			return err
		}
	case b == 't' || b == 'f' || b == 'n':
		if _, _, ok := scanJSONLiteral(p.data, p.pos); !ok {
			return jsonSyntaxError()
		}
		if err := p.countToken(); err != nil {
			return err
		}
	case b == '-' || ('0' <= b && b <= '9'):
		if _, ok := scanJSONNumber(p.data, p.pos); !ok {
			return jsonSyntaxError()
		}
		if err := p.countToken(); err != nil {
			return err
		}
	default:
		return jsonSyntaxError()
	}
	return jsonWalkMalformed(jsonshape.MalformedMultipleValues, "multiple JSON values")
}

// scanJSONString validates and decodes the string at data[i] (a quote),
// returning the decoded text and the index just past the closing quote.
// Decoding matches encoding/json: lone surrogates become U+FFFD.
func scanJSONString(data []byte, i int) (string, int, bool) {
	j := i + 1
	hasEscape := false
	for j < len(data) {
		c := data[j]
		if c == '"' {
			if !hasEscape {
				return string(data[i+1 : j]), j + 1, true
			}
			s, ok := decodeJSONString(data[i+1 : j])
			if !ok {
				return "", 0, false
			}
			return s, j + 1, true
		}
		if c < 0x20 {
			return "", 0, false
		}
		if c == '\\' {
			hasEscape = true
			if j+1 >= len(data) {
				return "", 0, false
			}
			switch data[j+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				j += 2
			case 'u':
				if j+5 >= len(data) {
					return "", 0, false
				}
				for k := j + 2; k <= j+5; k++ {
					if !isHex(data[k]) {
						return "", 0, false
					}
				}
				j += 6
			default:
				return "", 0, false
			}
			continue
		}
		j++
	}
	return "", 0, false
}

func decodeJSONString(raw []byte) (string, bool) {
	var buf strings.Builder
	buf.Grow(len(raw))
	runStart := 0
	for i := 0; i < len(raw); {
		c := raw[i]
		if c != '\\' {
			i++
			continue
		}
		if i+1 >= len(raw) {
			return "", false
		}
		if i > runStart {
			buf.Write(raw[runStart:i])
		}
		switch raw[i+1] {
		case '"', '\\', '/':
			buf.WriteByte(raw[i+1])
			i += 2
		case 'b':
			buf.WriteByte('\b')
			i += 2
		case 'f':
			buf.WriteByte('\f')
			i += 2
		case 'n':
			buf.WriteByte('\n')
			i += 2
		case 'r':
			buf.WriteByte('\r')
			i += 2
		case 't':
			buf.WriteByte('\t')
			i += 2
		case 'u':
			if i+5 >= len(raw) {
				return "", false
			}
			r, ok := parseJSONHex4(raw[i+2 : i+6])
			if !ok {
				return "", false
			}
			i += 6
			if 0xD800 <= r && r <= 0xDBFF {
				if i+5 < len(raw) && raw[i] == '\\' && raw[i+1] == 'u' {
					if r2, ok2 := parseJSONHex4(raw[i+2 : i+6]); ok2 && 0xDC00 <= r2 && r2 <= 0xDFFF {
						buf.WriteRune(utf16.DecodeRune(r, r2))
						i += 6
						runStart = i
						continue
					}
				}
				buf.WriteRune(utf8.RuneError)
				runStart = i
				continue
			}
			if 0xDC00 <= r && r <= 0xDFFF {
				buf.WriteRune(utf8.RuneError)
				runStart = i
				continue
			}
			buf.WriteRune(r)
		default:
			return "", false
		}
		runStart = i
	}
	if runStart < len(raw) {
		buf.Write(raw[runStart:])
	}
	return buf.String(), true
}

func parseJSONHex4(b []byte) (rune, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var r rune
	for _, c := range b[:4] {
		var d rune
		switch {
		case '0' <= c && c <= '9':
			d = rune(c - '0')
		case 'a' <= c && c <= 'f':
			d = rune(c - 'a' + 10)
		case 'A' <= c && c <= 'F':
			d = rune(c - 'A' + 10)
		default:
			return 0, false
		}
		r = (r << 4) | d
	}
	return r, true
}

type jsonNumState uint8

const (
	jsonNumMinus jsonNumState = iota
	jsonNumZero
	jsonNumInt
	jsonNumDot
	jsonNumFrac
	jsonNumExp
	jsonNumExpSign
	jsonNumExpDigits
)

// scanJSONNumber returns the end of the number token at data[i], following
// the encoding/json scanner's token boundaries (a digit after a leading zero
// ends the token). Incomplete numbers report false.
func scanJSONNumber(data []byte, i int) (int, bool) {
	var state jsonNumState
	switch data[i] {
	case '-':
		state = jsonNumMinus
	case '0':
		state = jsonNumZero
	default:
		state = jsonNumInt
	}
	j := i + 1
	for j < len(data) {
		b := data[j]
		can := false
		switch state {
		case jsonNumMinus:
			if b == '0' {
				state, can = jsonNumZero, true
			} else if '1' <= b && b <= '9' {
				state, can = jsonNumInt, true
			}
		case jsonNumZero:
			switch b {
			case '.':
				state, can = jsonNumDot, true
			case 'e', 'E':
				state, can = jsonNumExp, true
			}
		case jsonNumInt:
			if '0' <= b && b <= '9' {
				can = true
			} else if b == '.' {
				state, can = jsonNumDot, true
			} else if b == 'e' || b == 'E' {
				state, can = jsonNumExp, true
			}
		case jsonNumDot:
			if '0' <= b && b <= '9' {
				state, can = jsonNumFrac, true
			}
		case jsonNumFrac:
			if '0' <= b && b <= '9' {
				can = true
			} else if b == 'e' || b == 'E' {
				state, can = jsonNumExp, true
			}
		case jsonNumExp:
			if b == '+' || b == '-' {
				state, can = jsonNumExpSign, true
			} else if '0' <= b && b <= '9' {
				state, can = jsonNumExpDigits, true
			}
		case jsonNumExpSign:
			if '0' <= b && b <= '9' {
				state, can = jsonNumExpDigits, true
			}
		case jsonNumExpDigits:
			if '0' <= b && b <= '9' {
				can = true
			}
		}
		if !can {
			break
		}
		j++
	}
	switch state {
	case jsonNumMinus, jsonNumDot, jsonNumExp, jsonNumExpSign:
		return 0, false
	}
	return j, true
}

func scanJSONLiteral(data []byte, i int) (int, any, bool) {
	switch data[i] {
	case 't':
		if hasJSONLiteral(data[i:], "true") {
			return i + 4, true, true
		}
	case 'f':
		if hasJSONLiteral(data[i:], "false") {
			return i + 5, false, true
		}
	case 'n':
		if hasJSONLiteral(data[i:], "null") {
			return i + 4, nil, true
		}
	}
	return 0, nil, false
}

func hasJSONLiteral(data []byte, lit string) bool {
	if len(data) < len(lit) {
		return false
	}
	for k := range len(lit) {
		if data[k] != lit[k] {
			return false
		}
	}
	return true
}

// trustedJSONLimits disables shape limits for JSON already validated or built
// in memory (schema fills re-materialized through the ordered tree).
var trustedJSONLimits = jsonshape.Limits{
	MaxBytes:             int64(math.MaxInt),
	MaxDepth:             math.MaxInt,
	MaxTokens:            math.MaxInt,
	MaxArrayElems:        math.MaxInt,
	MaxObjectKeys:        math.MaxInt,
	MaxStringBytes:       math.MaxInt,
	MaxKeyBytes:          math.MaxInt,
	MaxNumberBytes:       math.MaxInt,
	RejectDuplicateNames: true,
}

// parseOrderedJSON materializes trusted in-memory JSON as the ordered tree.
// Untrusted bytes must go through preflightParseArgsJSON or decodeSchemaJSON.
func parseOrderedJSON(data []byte) (any, error) {
	v, _, err := walkJSON(context.Background(), data, trustedJSONLimits, jsonWalkOrdered)
	if err != nil {
		return nil, err
	}
	return v, nil
}
