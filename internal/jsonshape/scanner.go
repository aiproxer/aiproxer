package jsonshape

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// EventType represents the syntactic token event observed during scanning.
type EventType uint8

const (
	EventNone EventType = iota
	EventObjectStart
	EventObjectEnd
	EventArrayStart
	EventArrayEnd
	EventKey
	EventString
	EventNumber
	EventTrue
	EventFalse
	EventNull
)

// Span represents an exact raw byte range [Offset, Offset+Length) in the source stream.
type Span struct {
	Offset int64
	Length int64
}

// Validate rejects negative bounds and checked-int64 overflow.
func (s Span) Validate() error {
	if s.Offset < 0 {
		return fmt.Errorf("jsonshape: span offset must be >= 0, got %d", s.Offset)
	}
	if s.Length < 0 {
		return fmt.Errorf("jsonshape: span length must be >= 0, got %d", s.Length)
	}
	if _, err := s.End(); err != nil {
		return err
	}
	return nil
}

// End returns the exclusive end offset using checked int64 math.
func (s Span) End() (int64, error) {
	if s.Offset > math.MaxInt64-s.Length {
		return 0, fmt.Errorf("jsonshape: span end overflows int64 (offset %d length %d)", s.Offset, s.Length)
	}
	return s.Offset + s.Length, nil
}

// Event describes a syntactic token event in the JSON stream.
// Giant scalar string contents are never retained in Event.
type Event struct {
	Type     EventType
	Offset   int64
	Length   int64
	Span     Span
	Depth    int
	Key      string
	Path     []string
	TopLevel bool
	// KeyBytes holds the decoded member name for the EventKey report that
	// carries it. It aliases scanner scratch, so handlers must copy what they
	// need before returning. Key stays empty on this path.
	KeyBytes []byte
}

// IsTopLevelKey reports whether the event is an immediate member of the root object matching key.
func (e Event) IsTopLevelKey(key string) bool {
	return e.TopLevel && e.Key == key
}

// EventHandler receives stream events during scanning.
type EventHandler interface {
	OnEvent(e Event) error
}

// EventHandlerFunc is an adapter to allow ordinary functions as EventHandler.
type EventHandlerFunc func(e Event) error

func (f EventHandlerFunc) OnEvent(e Event) error {
	return f(e)
}

// TopLevelSpanTracker collects exact raw byte spans for selected top-level object values.
// It discriminates nested keys and values, recording only immediate root-object values.
type TopLevelSpanTracker struct {
	selected map[string]struct{}
	spans    map[string]Span
	counts   map[string]int
}

// NewTopLevelSpanTracker creates a tracker for the provided top-level keys.
func NewTopLevelSpanTracker(keys ...string) *TopLevelSpanTracker {
	selected := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		selected[k] = struct{}{}
	}
	return &TopLevelSpanTracker{
		selected: selected,
		spans:    make(map[string]Span),
		counts:   make(map[string]int),
	}
}

// OnEvent implements EventHandler.
func (t *TopLevelSpanTracker) OnEvent(e Event) error {
	if !e.TopLevel || e.Type == EventKey {
		return nil
	}
	if _, ok := t.selected[e.Key]; ok {
		switch e.Type {
		case EventString, EventNumber, EventTrue, EventFalse, EventNull, EventObjectEnd, EventArrayEnd:
			t.counts[e.Key]++
			t.spans[e.Key] = e.Span
		}
	}
	return nil
}

// Span returns the recorded raw byte span for the given top-level key.
func (t *TopLevelSpanTracker) Span(key string) (Span, bool) {
	s, ok := t.spans[key]
	return s, ok
}

// Spans returns a copy of all recorded top-level spans.
func (t *TopLevelSpanTracker) Spans() map[string]Span {
	res := make(map[string]Span, len(t.spans))
	maps.Copy(res, t.spans)
	return res
}

// Count returns the number of times a top-level value was recorded for the given key.
func (t *TopLevelSpanTracker) Count(key string) int {
	return t.counts[key]
}

// HasDuplicate reports whether more than one top-level value was encountered for the given key.
func (t *TopLevelSpanTracker) HasDuplicate(key string) bool {
	return t.counts[key] > 1
}

// Option configures a Scanner.
type Option func(*Scanner)

// WithEventHandler registers an event handler on the scanner.
func WithEventHandler(h EventHandler) Option {
	return func(s *Scanner) {
		s.handler = h
	}
}

// WithDepthLimit overrides the nesting limit, including any enclosing envelope.
func WithDepthLimit(limit int) Option {
	return func(s *Scanner) {
		s.limits.MaxDepth = limit
	}
}

// WithTrackedTopLevelSpans configures the scanner to record exact spans for selected top-level keys.
func WithTrackedTopLevelSpans(keys ...string) Option {
	return func(s *Scanner) {
		s.tracker = NewTopLevelSpanTracker(keys...)
	}
}

// WithFoldedTopLevelKey checks the decoded root member name for duplicates and
// case-folded aliases, without rejecting the JSON document.
func WithFoldedTopLevelKey(key string) Option {
	return func(s *Scanner) { s.foldedKey = key }
}

// StringContext describes the syntactic position of a string value being scanned.
type StringContext struct {
	Key      string
	Path     []string
	TopLevel bool
}

// StringWriterResolver resolves an optional io.Writer to receive unescaped string bytes
// as they are decoded during scanning. If the resolved writer implements io.Closer,
// it will be closed when the string ends or scanning terminates.
type StringWriterResolver func(ctx StringContext) (io.Writer, error)

// WithStringWriterResolver configures a resolver for streaming string values.
func WithStringWriterResolver(r StringWriterResolver) Option {
	return func(s *Scanner) {
		s.strWriterResolver = r
	}
}

type scanState uint8

const (
	stateExpectValue scanState = iota
	stateExpectObjectKeyOrEnd
	stateExpectObjectKey
	stateExpectColon
	stateExpectObjectValue
	stateExpectObjectCommaOrEnd
	stateExpectArrayValueOrEnd
	stateExpectArrayValue
	stateExpectArrayCommaOrEnd
	stateInString
	stateInNumber
	stateInLiteral
	stateRootDone
)

type numSubState uint8

const (
	numStateMinus numSubState = iota
	numStateZero
	numStateInt
	numStateDot
	numStateFrac
	numStateExp
	numStateExpSign
	numStateExpDigits
)

type scanFrame struct {
	object      bool
	count       int
	seen        map[string]struct{}
	startOffset int64
	currentKey  string
}

func newScanObjectFrame(startOffset int64, rejectDuplicates bool) scanFrame {
	f := scanFrame{
		object:      true,
		startOffset: startOffset,
	}
	if rejectDuplicates {
		f.seen = make(map[string]struct{})
	}
	return f
}

// Scanner performs incremental JSON safety scanning and token event emission.
type Scanner struct {
	ctx     context.Context
	limits  Limits
	handler EventHandler
	tracker *TopLevelSpanTracker

	foldedKey      string
	foldedKeyCount int
	foldedKeyAlias bool
	rootObject     bool
	finished       bool

	preflight            bool
	rawStrings           bool
	emitKeys             bool
	emitKeyBytes         bool
	emitTopLevelKeySpans bool

	state      scanState
	frames     []scanFrame
	rootValues int
	bytes      int64
	tokens     int
	maxDepth   int
	err        error

	tokStartOffset int64
	tokDepth       int

	// String state
	strDecodedBytes   int
	strIsKey          bool
	keepKey           bool
	keyBuf            []byte
	strInEscape       bool
	escapeBuf         [12]byte
	escapeLen         int
	strWriterResolver StringWriterResolver
	activeStrWriter   io.Writer
	activeStrCloser   io.Closer
	strWriteBuf       [utf8.UTFMax]byte

	// Number state
	numState numSubState
	numLen   int

	// Literal state
	literalExpected string
	literalIdx      int
	literalType     EventType

	// Pending UTF-8 across chunks
	pendingUTF8    [4]byte
	pendingUTF8Len int
}

// NewScanner constructs an incremental JSON scanner using explicit limits.
func NewScanner(ctx context.Context, limits Limits, opts ...Option) *Scanner {
	if ctx == nil {
		ctx = context.Background()
	}
	s := &Scanner{
		ctx:    ctx,
		limits: limits,
		state:  stateExpectValue,
		frames: make([]scanFrame, 0, 8),
		keyBuf: make([]byte, 0, 64),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// NewRawValueScanner validates a streamed json.RawMessage like encoding/json:
// quoted bytes need not be valid UTF-8, and by default only JSON's nesting limit applies.
func NewRawValueScanner(opts ...Option) *Scanner {
	s := NewScanner(context.Background(), Limits{
		MaxBytes: math.MaxInt64, MaxDepth: 10_000, MaxTokens: math.MaxInt,
		MaxArrayElems: math.MaxInt, MaxObjectKeys: math.MaxInt,
		MaxStringBytes: math.MaxInt, MaxKeyBytes: math.MaxInt, MaxNumberBytes: math.MaxInt,
	}, opts...)
	s.rawStrings = true
	return s
}

// WithKeyEvents emits EventKey for object member names even when the scanner
// needs no paths. Raw-value scanners report the member name decoded for escapes
// but not repaired for UTF-8, matching their verbatim quoted-value policy.
func WithKeyEvents() Option {
	return func(s *Scanner) {
		s.emitKeys = true
	}
}

// WithKeyBytes emits EventKey with the decoded member name in Event.KeyBytes
// instead of building an Event.Key string. Raw-value scanners use it to index
// member names in place, without one allocation per member.
func WithKeyBytes() Option {
	return func(s *Scanner) {
		s.emitKeyBytes = true
	}
}

// WithTopLevelKeySpans reports raw top-level member name spans without buffering
// decoded names. This lets raw-value scanners inspect selected object fields in place.
func WithTopLevelKeySpans() Option {
	return func(s *Scanner) {
		s.emitTopLevelKeySpans = true
	}
}

// SetEventHandler sets or updates the event handler.
func (s *Scanner) SetEventHandler(h EventHandler) {
	s.handler = h
}

// TopLevelSpan returns the recorded raw span for the selected top-level key.
func (s *Scanner) TopLevelSpan(key string) (Span, bool) {
	if s.tracker == nil {
		return Span{}, false
	}
	return s.tracker.Span(key)
}

// TopLevelKeyUnambiguous reports whether a completed object has at most one
// matching member, with exact decoded spelling. An absent member is unambiguous.
func (s *Scanner) TopLevelKeyUnambiguous() bool {
	return !s.rawStrings && s.foldedKey != "" && s.finished && s.err == nil && s.rootObject && s.foldedKeyCount <= 1 && !s.foldedKeyAlias
}

// TopLevelSpans returns all recorded top-level spans.
func (s *Scanner) TopLevelSpans() map[string]Span {
	if s.tracker == nil {
		return nil
	}
	return s.tracker.Spans()
}

func (s *Scanner) currentPath() []string {
	var path []string
	for i := range s.frames {
		if s.frames[i].currentKey != "" {
			path = append(path, s.frames[i].currentKey)
		}
	}
	return path
}

func (s *Scanner) valueContext() (key string, path []string, topLevel bool) {
	if !s.needsPath() {
		if s.tracksTopLevelKeys() && len(s.frames) == 1 && s.frames[0].object {
			return s.frames[0].currentKey, nil, true
		}
		return "", nil, false
	}
	if len(s.frames) == 0 {
		return "", nil, false
	}
	top := &s.frames[len(s.frames)-1]
	if top.object {
		key = top.currentKey
	}
	topLevel = len(s.frames) == 1 && top.object
	path = s.currentPath()
	return key, path, topLevel
}

func (s *Scanner) emitEvent(t EventType, offset, length int64, key string, path []string, topLevel bool) error {
	if s.handler == nil && s.tracker == nil {
		return nil
	}
	// A handler-less tracker only records top-level values; nested tokens need
	// no Event built for it.
	if s.handler == nil && !topLevel {
		return nil
	}
	var pathCopy []string
	if len(path) > 0 {
		pathCopy = slices.Clone(path)
	}
	e := Event{
		Type:     t,
		Offset:   offset,
		Length:   length,
		Span:     Span{Offset: offset, Length: length},
		Depth:    s.tokDepth,
		Key:      key,
		Path:     pathCopy,
		TopLevel: topLevel,
	}
	if s.tracker != nil {
		if err := s.tracker.OnEvent(e); err != nil {
			return err
		}
	}
	if s.handler != nil {
		return s.handler.OnEvent(e)
	}
	return nil
}

func (s *Scanner) emitKeyBytesEvent(offset, length int64, keyBytes []byte) error {
	if s.handler == nil && s.tracker == nil {
		return nil
	}
	e := Event{
		Type:     EventKey,
		Offset:   offset,
		Length:   length,
		Span:     Span{Offset: offset, Length: length},
		Depth:    s.tokDepth,
		KeyBytes: keyBytes,
	}
	if s.tracker != nil {
		if err := s.tracker.OnEvent(e); err != nil {
			return err
		}
	}
	if s.handler != nil {
		return s.handler.OnEvent(e)
	}
	return nil
}

func (s *Scanner) checkTokenLimit() error {
	s.tokens++
	if s.tokens > s.limits.MaxTokens {
		return &Error{Kind: KindTooManyTokens, Limit: s.limits.MaxTokens, Value: s.tokens}
	}
	return nil
}

func (s *Scanner) needsPath() bool {
	return !s.rawStrings && (!s.preflight || s.handler != nil || s.strWriterResolver != nil)
}

// tracksTopLevelKeys reports whether the scanner must decode immediate root
// member names without forcing path construction for nested values.
func (s *Scanner) tracksTopLevelKeys() bool {
	return (s.tracker != nil || s.foldedKey != "") && !s.rawStrings
}

// Buffered preflight counts a complete, grammatically valid token before its
// shape limits, as Decoder.Token did. Wire scanning can refuse earlier.
func (s *Scanner) acceptValueToken() error {
	if err := s.checkTokenLimit(); err != nil {
		return err
	}
	if !s.preflight {
		return nil
	}
	return s.countValue()
}

func (s *Scanner) countValue() error {
	if len(s.frames) == 0 {
		s.rootValues++
		if s.rootValues > 1 {
			return &Error{Kind: KindMalformed, Reason: MalformedMultipleValues, Msg: "multiple JSON values"}
		}
	} else if frame := &s.frames[len(s.frames)-1]; !frame.object {
		frame.count++
		if frame.count > s.limits.MaxArrayElems {
			return &Error{Kind: KindTooManyItems, Limit: s.limits.MaxArrayElems, Value: frame.count}
		}
	}
	return nil
}

func (s *Scanner) valueFinished() {
	if len(s.frames) == 0 {
		s.state = stateRootDone
	} else if s.frames[len(s.frames)-1].object {
		s.frames[len(s.frames)-1].currentKey = ""
		s.state = stateExpectObjectCommaOrEnd
	} else {
		s.state = stateExpectArrayCommaOrEnd
	}
}

// Feed processes an incremental chunk of JSON bytes.
func (s *Scanner) Feed(chunk []byte) error {
	s.finished = false
	if s.err != nil {
		return s.err
	}
	if err := s.ctx.Err(); err != nil {
		s.err = CanceledError(err)
		return s.err
	}

	s.bytes += int64(len(chunk))
	if s.bytes > s.limits.MaxBytes {
		s.err = &Error{Kind: KindTooLarge, Limit: int(s.limits.MaxBytes), Value: int(s.bytes)}
		return s.err
	}

	var data []byte
	if s.pendingUTF8Len > 0 {
		data = make([]byte, s.pendingUTF8Len+len(chunk))
		copy(data, s.pendingUTF8[:s.pendingUTF8Len])
		copy(data[s.pendingUTF8Len:], chunk)
		s.pendingUTF8Len = 0
	} else {
		data = chunk
	}

	i := 0
	n := len(data)
	for i < n {
		if !s.preflight && !s.rawStrings {
			if err := s.ctx.Err(); err != nil {
				s.err = CanceledError(err)
				return s.err
			}
		}

		b := data[i]

		// Handle string scanning
		if s.state == stateInString {
			if s.strInEscape {
				s.escapeBuf[s.escapeLen] = b
				s.escapeLen++
				i++

				if s.escapeLen == 1 {
					esc := s.escapeBuf[0]
					switch esc {
					case '"', '\\', '/':
						s.strDecodedBytes++
						if s.strIsKey {
							s.captureKeyBytes(esc)
						} else {
							if err := s.writeActiveByte(esc); err != nil {
								return s.err
							}
						}
						s.strInEscape = false
						s.escapeLen = 0
					case 'b':
						s.strDecodedBytes++
						if s.strIsKey {
							s.captureKeyBytes('\b')
						} else {
							if err := s.writeActiveByte('\b'); err != nil {
								return s.err
							}
						}
						s.strInEscape = false
						s.escapeLen = 0
					case 'f':
						s.strDecodedBytes++
						if s.strIsKey {
							s.captureKeyBytes('\f')
						} else {
							if err := s.writeActiveByte('\f'); err != nil {
								return s.err
							}
						}
						s.strInEscape = false
						s.escapeLen = 0
					case 'n':
						s.strDecodedBytes++
						if s.strIsKey {
							s.captureKeyBytes('\n')
						} else {
							if err := s.writeActiveByte('\n'); err != nil {
								return s.err
							}
						}
						s.strInEscape = false
						s.escapeLen = 0
					case 'r':
						s.strDecodedBytes++
						if s.strIsKey {
							s.captureKeyBytes('\r')
						} else {
							if err := s.writeActiveByte('\r'); err != nil {
								return s.err
							}
						}
						s.strInEscape = false
						s.escapeLen = 0
					case 't':
						s.strDecodedBytes++
						if s.strIsKey {
							s.captureKeyBytes('\t')
						} else {
							if err := s.writeActiveByte('\t'); err != nil {
								return s.err
							}
						}
						s.strInEscape = false
						s.escapeLen = 0
					case 'u':
						// wait for hex digits
					default:
						s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
						return s.err
					}
				} else if s.escapeBuf[0] == 'u' {
					switch s.escapeLen {
					case 5:
						r, ok := parseHex4(s.escapeBuf[1:5])
						if !ok {
							s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
							return s.err
						}
						if utf16.IsSurrogate(r) {
							if 0xD800 <= r && r <= 0xDBFF {
								// high surrogate: wait for \uYYYY
							} else {
								// isolated low surrogate
								s.strDecodedBytes += 3
								if s.strIsKey {
									s.captureKeyRune(utf8.RuneError)
								} else {
									if err := s.writeActiveRune(utf8.RuneError); err != nil {
										return s.err
									}
								}
								s.strInEscape = false
								s.escapeLen = 0
							}
						} else {
							rlen := utf8.RuneLen(r)
							s.strDecodedBytes += rlen
							if s.strIsKey {
								s.captureKeyRune(r)
							} else {
								if err := s.writeActiveRune(r); err != nil {
									return s.err
								}
							}
							s.strInEscape = false
							s.escapeLen = 0
						}
					case 6:
						if b != '\\' {
							// not followed by escape: previous was isolated high surrogate
							s.strDecodedBytes += 3
							if s.strIsKey {
								s.captureKeyRune(utf8.RuneError)
							} else {
								if err := s.writeActiveRune(utf8.RuneError); err != nil {
									return s.err
								}
							}
							s.strInEscape = false
							s.escapeLen = 0
							i-- // re-process b
						}
					case 7:
						if b != 'u' {
							s.strDecodedBytes += 3
							if s.strIsKey {
								s.captureKeyRune(utf8.RuneError)
							} else {
								if err := s.writeActiveRune(utf8.RuneError); err != nil {
									return s.err
								}
							}
							s.escapeBuf[0] = b
							s.escapeLen = 1
							s.strInEscape = true

							switch b {
							case '"', '\\', '/':
								s.strDecodedBytes++
								if s.strIsKey {
									s.captureKeyBytes(b)
								} else {
									if err := s.writeActiveByte(b); err != nil {
										return s.err
									}
								}
								s.strInEscape = false
								s.escapeLen = 0
							case 'b':
								s.strDecodedBytes++
								if s.strIsKey {
									s.captureKeyBytes('\b')
								} else {
									if err := s.writeActiveByte('\b'); err != nil {
										return s.err
									}
								}
								s.strInEscape = false
								s.escapeLen = 0
							case 'f':
								s.strDecodedBytes++
								if s.strIsKey {
									s.captureKeyBytes('\f')
								} else {
									if err := s.writeActiveByte('\f'); err != nil {
										return s.err
									}
								}
								s.strInEscape = false
								s.escapeLen = 0
							case 'n':
								s.strDecodedBytes++
								if s.strIsKey {
									s.captureKeyBytes('\n')
								} else {
									if err := s.writeActiveByte('\n'); err != nil {
										return s.err
									}
								}
								s.strInEscape = false
								s.escapeLen = 0
							case 'r':
								s.strDecodedBytes++
								if s.strIsKey {
									s.captureKeyBytes('\r')
								} else {
									if err := s.writeActiveByte('\r'); err != nil {
										return s.err
									}
								}
								s.strInEscape = false
								s.escapeLen = 0
							case 't':
								s.strDecodedBytes++
								if s.strIsKey {
									s.captureKeyBytes('\t')
								} else {
									if err := s.writeActiveByte('\t'); err != nil {
										return s.err
									}
								}
								s.strInEscape = false
								s.escapeLen = 0
							default:
								s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
								return s.err
							}
						}
					case 11:
						r1, _ := parseHex4(s.escapeBuf[1:5])
						r2, ok := parseHex4(s.escapeBuf[7:11])
						if !ok {
							s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
							return s.err
						}
						if 0xDC00 <= r2 && r2 <= 0xDFFF {
							combined := utf16.DecodeRune(r1, r2)
							s.strDecodedBytes += 4
							if s.strIsKey {
								s.captureKeyRune(combined)
							} else {
								if err := s.writeActiveRune(combined); err != nil {
									return s.err
								}
							}
							s.strInEscape = false
							s.escapeLen = 0
						} else {
							// r1 was isolated surrogate, evaluate r2 anew
							s.strDecodedBytes += 3
							if s.strIsKey {
								s.captureKeyRune(utf8.RuneError)
							} else {
								if err := s.writeActiveRune(utf8.RuneError); err != nil {
									return s.err
								}
							}
							s.escapeBuf[0] = 'u'
							copy(s.escapeBuf[1:5], s.escapeBuf[7:11])
							s.escapeLen = 5
							if utf16.IsSurrogate(r2) {
								if 0xD800 <= r2 && r2 <= 0xDBFF {
									// high surrogate again, wait
								} else {
									s.strDecodedBytes += 3
									if s.strIsKey {
										s.captureKeyRune(utf8.RuneError)
									} else {
										if err := s.writeActiveRune(utf8.RuneError); err != nil {
											return s.err
										}
									}
									s.strInEscape = false
									s.escapeLen = 0
								}
							} else {
								rlen := utf8.RuneLen(r2)
								s.strDecodedBytes += rlen
								if s.strIsKey {
									s.captureKeyRune(r2)
								} else {
									if err := s.writeActiveRune(r2); err != nil {
										return s.err
									}
								}
								s.strInEscape = false
								s.escapeLen = 0
							}
						}
					}
				}

				if err := s.checkPartialString(); err != nil {
					return err
				}
				continue
			}

			if b == '\\' {
				s.strInEscape = true
				s.escapeLen = 0
				i++
				continue
			}

			if b == '"' {
				i++
				if err := s.finishString(s.bytes - int64(n-i) - s.tokStartOffset); err != nil {
					s.err = err
					return err
				}
				continue
			}

			if b < 0x20 {
				s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
				return s.err
			}

			if b < 0x80 || s.rawStrings {
				start := i
				if s.rawStrings {
					for i < n && data[i] >= 0x20 && data[i] != '\\' && data[i] != '"' {
						i++
					}
				} else {
					// Short runs are common around escapes and multibyte runes.
					end := min(n, i+16)
					for i < end && data[i] >= 0x20 && data[i] < 0x80 && data[i] != '\\' && data[i] != '"' {
						i++
					}
					if i == end && i < n {
						i += UnescapedASCIIPrefix(data[i:], false)
					}
				}
				if err := s.scanStringBytes(data[start:i]); err != nil {
					return err
				}
				continue
			}

			// Multibyte UTF-8
			if !utf8.FullRune(data[i:]) {
				copy(s.pendingUTF8[:], data[i:])
				s.pendingUTF8Len = n - i
				return nil
			}
			r, sz := utf8.DecodeRune(data[i:])
			if r == utf8.RuneError && sz == 1 {
				s.err = &Error{Kind: KindInvalidUTF8, Msg: "invalid UTF-8"}
				return s.err
			}
			if err := s.scanStringBytes(data[i : i+sz]); err != nil {
				return err
			}
			i += sz
			continue
		}

		// Handle number scanning
		if s.state == stateInNumber {
			canContinue := false
			switch s.numState {
			case numStateMinus:
				if b == '0' {
					s.numState = numStateZero
					canContinue = true
				} else if '1' <= b && b <= '9' {
					s.numState = numStateInt
					canContinue = true
				}
			case numStateZero:
				if b == '.' {
					s.numState = numStateDot
					canContinue = true
				} else if b == 'e' || b == 'E' {
					s.numState = numStateExp
					canContinue = true
				} else if !s.preflight && '0' <= b && b <= '9' {
					s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
					return s.err
				}
			case numStateInt:
				if '0' <= b && b <= '9' {
					canContinue = true
				} else if b == '.' {
					s.numState = numStateDot
					canContinue = true
				} else if b == 'e' || b == 'E' {
					s.numState = numStateExp
					canContinue = true
				}
			case numStateDot:
				if '0' <= b && b <= '9' {
					s.numState = numStateFrac
					canContinue = true
				}
			case numStateFrac:
				if '0' <= b && b <= '9' {
					canContinue = true
				} else if b == 'e' || b == 'E' {
					s.numState = numStateExp
					canContinue = true
				}
			case numStateExp:
				if b == '+' || b == '-' {
					s.numState = numStateExpSign
					canContinue = true
				} else if '0' <= b && b <= '9' {
					s.numState = numStateExpDigits
					canContinue = true
				}
			case numStateExpSign:
				if '0' <= b && b <= '9' {
					s.numState = numStateExpDigits
					canContinue = true
				}
			case numStateExpDigits:
				if '0' <= b && b <= '9' {
					canContinue = true
				}
			}

			if canContinue {
				s.numLen++
				if !s.preflight && s.numLen > s.limits.MaxNumberBytes {
					s.err = &Error{Kind: KindNumberTooLong, Limit: s.limits.MaxNumberBytes, Value: s.numLen}
					return s.err
				}
				i++
				continue
			}

			// Number ended; verify valid end substate
			if s.numState == numStateMinus || s.numState == numStateDot || s.numState == numStateExp || s.numState == numStateExpSign {
				s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
				return s.err
			}

			if !s.preflight && !isDelimiterOrWhitespace(b) {
				s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
				return s.err
			}
			if err := s.finishScalar(EventNumber, s.numLen); err != nil {
				s.err = err
				return err
			}
			// Do not increment i; re-process delimiter/whitespace
			continue
		}

		// Handle literal scanning
		if s.state == stateInLiteral {
			if s.literalIdx < len(s.literalExpected) {
				if b == s.literalExpected[s.literalIdx] {
					s.literalIdx++
					i++
					continue
				}
				s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
				return s.err
			}

			// Matched full literal name
			if !s.preflight && !isDelimiterOrWhitespace(b) {
				s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
				return s.err
			}
			if err := s.finishScalar(s.literalType, len(s.literalExpected)); err != nil {
				s.err = err
				return err
			}
			// Do not increment i; re-process delimiter/whitespace
			continue
		}

		// Check for UTF-8 validity outside string
		if b >= 0x80 {
			if !utf8.FullRune(data[i:]) {
				copy(s.pendingUTF8[:], data[i:])
				s.pendingUTF8Len = n - i
				return nil
			}
			r, sz := utf8.DecodeRune(data[i:])
			if r == utf8.RuneError && sz == 1 {
				s.err = &Error{Kind: KindInvalidUTF8, Msg: "invalid UTF-8"}
				return s.err
			}
			s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
			return s.err
		}

		// Skip whitespace
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			i++
			continue
		}

		// Buffered preflight classifies unexpected delimiters as syntax errors.
		if !s.preflight {
			if err := s.checkClosing(b); err != nil {
				s.err = err
				return err
			}
		}

		// Handle states between tokens
		switch s.state {
		case stateExpectValue, stateExpectObjectValue, stateExpectArrayValueOrEnd, stateExpectArrayValue:
			if s.state == stateExpectArrayValueOrEnd && b == ']' {
				i++
				if err := s.checkTokenLimit(); err != nil {
					s.err = err
					return s.err
				}
				curOffset := s.bytes - int64(n-i)
				frame := s.frames[len(s.frames)-1]
				s.frames = s.frames[:len(s.frames)-1]
				length := curOffset - frame.startOffset
				key, path, topLevel := s.valueContext()
				if err := s.emitEvent(EventArrayEnd, frame.startOffset, length, key, path, topLevel); err != nil {
					s.err = err
					return s.err
				}
				s.valueFinished()
				continue
			}

			if !s.preflight {
				if err := s.countValue(); err != nil {
					s.err = err
					return err
				}
			}

			if err := s.startValue(b, int64(n-i)); err != nil {
				return err
			}
			i++

		case stateExpectObjectKeyOrEnd:
			if b == '}' {
				i++
				if err := s.checkTokenLimit(); err != nil {
					s.err = err
					return s.err
				}
				curOffset := s.bytes - int64(n-i)
				frame := s.frames[len(s.frames)-1]
				s.frames = s.frames[:len(s.frames)-1]
				length := curOffset - frame.startOffset
				key, path, topLevel := s.valueContext()
				if err := s.emitEvent(EventObjectEnd, frame.startOffset, length, key, path, topLevel); err != nil {
					s.err = err
					return s.err
				}
				s.valueFinished()
				continue
			}
			if b == '"' {
				s.startString(true, int64(n-i))
				i++
				continue
			}
			s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
			return s.err

		case stateExpectObjectKey:
			if b == '"' {
				s.startString(true, int64(n-i))
				i++
				continue
			}
			s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
			return s.err

		case stateExpectColon:
			if b == ':' {
				s.state = stateExpectObjectValue
				i++
				continue
			}
			s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
			return s.err

		case stateExpectObjectCommaOrEnd:
			if b == ',' {
				s.state = stateExpectObjectKey
				i++
				continue
			}
			if b == '}' {
				i++
				if err := s.checkTokenLimit(); err != nil {
					s.err = err
					return s.err
				}
				curOffset := s.bytes - int64(n-i)
				frame := s.frames[len(s.frames)-1]
				s.frames = s.frames[:len(s.frames)-1]
				length := curOffset - frame.startOffset
				key, path, topLevel := s.valueContext()
				if err := s.emitEvent(EventObjectEnd, frame.startOffset, length, key, path, topLevel); err != nil {
					s.err = err
					return s.err
				}
				s.valueFinished()
				continue
			}
			s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
			return s.err

		case stateExpectArrayCommaOrEnd:
			if b == ',' {
				s.state = stateExpectArrayValue
				i++
				continue
			}
			if b == ']' {
				i++
				if err := s.checkTokenLimit(); err != nil {
					s.err = err
					return s.err
				}
				curOffset := s.bytes - int64(n-i)
				frame := s.frames[len(s.frames)-1]
				s.frames = s.frames[:len(s.frames)-1]
				length := curOffset - frame.startOffset
				key, path, topLevel := s.valueContext()
				if err := s.emitEvent(EventArrayEnd, frame.startOffset, length, key, path, topLevel); err != nil {
					s.err = err
					return s.err
				}
				s.valueFinished()
				continue
			}
			s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
			return s.err

		case stateRootDone:
			if s.preflight {
				s.state = stateExpectValue
				continue
			}
			if b == '{' || b == '[' || b == '"' || b == '-' || ('0' <= b && b <= '9') {
				s.err = &Error{Kind: KindMalformed, Reason: MalformedMultipleValues, Msg: "multiple JSON values"}
				return s.err
			}
			if b == 't' || b == 'f' || b == 'n' {
				if hasLiteralPrefix(data[i:]) {
					s.err = &Error{Kind: KindMalformed, Reason: MalformedMultipleValues, Msg: "multiple JSON values"}
				} else {
					s.err = &Error{Kind: KindMalformed, Reason: MalformedTrailingData, Msg: "trailing data after JSON value"}
				}
				return s.err
			}
			s.err = &Error{Kind: KindMalformed, Reason: MalformedTrailingData, Msg: "trailing data after JSON value"}
			return s.err
		}
	}

	return nil
}

func (s *Scanner) checkClosing(b byte) error {
	switch b {
	case '}':
		if len(s.frames) > 0 && s.frames[len(s.frames)-1].object {
			return nil
		}
	case ']':
		if len(s.frames) > 0 && !s.frames[len(s.frames)-1].object {
			return nil
		}
	default:
		return nil
	}
	return &Error{Kind: KindMalformed, Reason: MalformedUnexpectedClosing, Msg: "unexpected closing delimiter"}
}

func (s *Scanner) startValue(b byte, remainingBytes int64) error {
	s.tokStartOffset = s.bytes - remainingBytes
	s.tokDepth = len(s.frames) + 1

	switch b {
	case '{', '[':
		if err := s.startContainer(b); err != nil {
			s.err = err
			return err
		}
	case '"':
		s.startString(false, remainingBytes)
	case '-':
		s.numLen = 1
		s.numState = numStateMinus
		s.state = stateInNumber
	case '0':
		s.numLen = 1
		s.numState = numStateZero
		s.state = stateInNumber
	case '1', '2', '3', '4', '5', '6', '7', '8', '9':
		s.numLen = 1
		s.numState = numStateInt
		s.state = stateInNumber
	case 't':
		s.literalExpected = "true"
		s.literalIdx = 1
		s.literalType = EventTrue
		s.state = stateInLiteral
	case 'f':
		s.literalExpected = "false"
		s.literalIdx = 1
		s.literalType = EventFalse
		s.state = stateInLiteral
	case 'n':
		s.literalExpected = "null"
		s.literalIdx = 1
		s.literalType = EventNull
		s.state = stateInLiteral
	default:
		s.err = &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
		return s.err
	}
	return nil
}

func (s *Scanner) startContainer(b byte) error {
	depthErr := checkDepth(len(s.frames)+1, s.limits.MaxDepth)
	if !s.preflight && depthErr != nil {
		return depthErr
	}
	if err := s.acceptValueToken(); err != nil {
		return err
	}
	if depthErr != nil {
		return depthErr
	}

	key, path, topLevel := s.valueContext()
	typ, next := EventArrayStart, stateExpectArrayValueOrEnd
	if b == '{' {
		typ, next = EventObjectStart, stateExpectObjectKeyOrEnd
		s.rootObject = s.rootObject || len(s.frames) == 0
	}
	if err := s.emitEvent(typ, s.tokStartOffset, 1, key, path, topLevel); err != nil {
		return err
	}
	frame := scanFrame{startOffset: s.tokStartOffset}
	if b == '{' {
		frame = newScanObjectFrame(s.tokStartOffset, s.limits.RejectDuplicateNames)
	}
	s.frames = append(s.frames, frame)
	s.maxDepth = max(s.maxDepth, len(s.frames))
	s.state = next
	return nil
}

func (s *Scanner) finishScalar(typ EventType, length int) error {
	if err := s.acceptValueToken(); err != nil {
		return err
	}
	if typ == EventNumber && length > s.limits.MaxNumberBytes {
		return &Error{Kind: KindNumberTooLong, Limit: s.limits.MaxNumberBytes, Value: length}
	}
	return s.emitValueEnd(typ, int64(length))
}

func (s *Scanner) emitValueEnd(typ EventType, length int64) error {
	key, path, topLevel := s.valueContext()
	if err := s.emitEvent(typ, s.tokStartOffset, length, key, path, topLevel); err != nil {
		return err
	}
	s.valueFinished()
	return nil
}

func (s *Scanner) finishString(length int64) error {
	if s.strIsKey {
		return s.finishKey(length)
	}
	if err := s.acceptValueToken(); err != nil {
		return err
	}
	if s.activeStrCloser != nil {
		if err := s.activeStrCloser.Close(); err != nil {
			return err
		}
	}
	s.activeStrWriter = nil
	s.activeStrCloser = nil
	if err := s.stringLimit(); err != nil {
		return err
	}
	return s.emitValueEnd(EventString, length)
}

func (s *Scanner) finishKey(length int64) error {
	if err := s.checkTokenLimit(); err != nil {
		return err
	}
	frame := &s.frames[len(s.frames)-1]
	// An oversized key can't duplicate any previously admitted key.
	if frame.seen != nil && s.strDecodedBytes <= s.limits.MaxKeyBytes {
		key := string(s.keyBuf)
		if _, duplicate := frame.seen[key]; duplicate {
			return &Error{Kind: KindDuplicateName, Msg: "duplicate object member name"}
		}
		frame.seen[key] = struct{}{}
	}
	frame.count++
	if frame.count > s.limits.MaxObjectKeys {
		return &Error{Kind: KindTooManyItems, Limit: s.limits.MaxObjectKeys, Value: frame.count}
	}
	if err := s.stringLimit(); err != nil {
		return err
	}
	switch {
	case s.needsPath():
		key := string(s.keyBuf)
		topLevel := len(s.frames) == 1 && s.frames[0].object
		if err := s.emitEvent(EventKey, s.tokStartOffset, length, key, append(s.currentPath(), key), topLevel); err != nil {
			return err
		}
		frame.currentKey = key
	case s.emitKeyBytes:
		if err := s.emitKeyBytesEvent(s.tokStartOffset, length, s.keyBuf); err != nil {
			return err
		}
	case s.emitKeys:
		if err := s.emitEvent(EventKey, s.tokStartOffset, length, string(s.keyBuf), nil, false); err != nil {
			return err
		}
	case s.emitTopLevelKeySpans && len(s.frames) == 1:
		if err := s.emitEvent(EventKey, s.tokStartOffset, length, "", nil, true); err != nil {
			return err
		}
	}
	if s.foldedKey != "" && len(s.frames) == 1 && strings.EqualFold(string(s.keyBuf), s.foldedKey) {
		s.foldedKeyCount++
		s.foldedKeyAlias = s.foldedKeyAlias || string(s.keyBuf) != s.foldedKey
	}
	// A top-level-only tracker needs the root member name beside the value it
	// reports; nested member names stay undecoded.
	if !s.needsPath() && s.tracksTopLevelKeys() && len(s.frames) == 1 {
		frame.currentKey = string(s.keyBuf)
	}
	s.state = stateExpectColon
	return nil
}

func (s *Scanner) scanStringBytes(p []byte) error {
	s.strDecodedBytes += len(p)
	if s.strIsKey {
		s.captureKeyBytes(p...)
	} else if err := s.writeActiveStr(p); err != nil {
		return err
	}
	return s.checkPartialString()
}

func (s *Scanner) checkPartialString() error {
	if !s.preflight {
		s.err = s.stringLimit()
	}
	return s.err
}

func (s *Scanner) stringLimit() error {
	kind, limit := KindStringTooLong, s.limits.MaxStringBytes
	if s.strIsKey {
		kind, limit = KindKeyTooLong, s.limits.MaxKeyBytes
	}
	if s.strDecodedBytes > limit {
		return &Error{Kind: kind, Limit: limit, Value: s.strDecodedBytes}
	}
	return nil
}

func (s *Scanner) captureKeyBytes(p ...byte) {
	if s.keepKey && s.strDecodedBytes <= s.limits.MaxKeyBytes {
		s.keyBuf = append(s.keyBuf, p...)
	}
}

func (s *Scanner) captureKeyRune(r rune) {
	if s.keepKey && s.strDecodedBytes <= s.limits.MaxKeyBytes {
		s.keyBuf = utf8.AppendRune(s.keyBuf, r)
	}
}

func (s *Scanner) startString(isKey bool, remainingBytes int64) {
	s.tokStartOffset = s.bytes - remainingBytes
	s.tokDepth = len(s.frames)
	if !isKey {
		s.tokDepth = len(s.frames) + 1
	}
	s.strIsKey = isKey
	// Root member names are all a top-level-only tracker needs; nested names
	// are decoded only when path events, key reports, or duplicate rejection
	// require them.
	s.keepKey = isKey && (s.limits.RejectDuplicateNames || s.needsPath() || s.emitKeys || s.emitKeyBytes ||
		s.tracksTopLevelKeys() && len(s.frames) == 1)
	s.strDecodedBytes = 0
	s.strInEscape = false
	s.escapeLen = 0
	s.keyBuf = s.keyBuf[:0]
	s.state = stateInString
	if !isKey && s.strWriterResolver != nil {
		key, path, topLevel := s.valueContext()
		var pathCopy []string
		if len(path) > 0 {
			pathCopy = slices.Clone(path)
		}
		w, err := s.strWriterResolver(StringContext{
			Key:      key,
			Path:     pathCopy,
			TopLevel: topLevel,
		})
		if err != nil {
			s.err = err
			return
		}
		s.activeStrWriter = w
		if c, ok := w.(io.Closer); ok {
			s.activeStrCloser = c
		} else {
			s.activeStrCloser = nil
		}
	}
}

func (s *Scanner) writeActiveStr(p []byte) error {
	if s.activeStrWriter != nil {
		if _, err := s.activeStrWriter.Write(p); err != nil {
			s.err = err
			return err
		}
	}
	return nil
}

func (s *Scanner) writeActiveByte(b byte) error {
	if s.activeStrWriter == nil {
		return nil
	}
	s.strWriteBuf[0] = b
	return s.writeActiveStr(s.strWriteBuf[:1])
}

func (s *Scanner) writeActiveRune(r rune) error {
	if s.activeStrWriter == nil {
		return nil
	}
	n := utf8.EncodeRune(s.strWriteBuf[:], r)
	return s.writeActiveStr(s.strWriteBuf[:n])
}

// Finish signals end-of-stream and validates that the JSON document is complete.
func (s *Scanner) Finish() (Result, error) {
	if s.activeStrCloser != nil {
		_ = s.activeStrCloser.Close()
		s.activeStrWriter = nil
		s.activeStrCloser = nil
	}
	if err := s.ctx.Err(); err != nil {
		s.err = CanceledError(err)
		return Result{}, s.err
	}
	if s.err != nil {
		return Result{}, s.err
	}

	if s.pendingUTF8Len > 0 {
		s.err = &Error{Kind: KindInvalidUTF8, Msg: "invalid UTF-8"}
		return Result{}, s.err
	}

	switch s.state {
	case stateInNumber:
		switch s.numState {
		case numStateMinus, numStateDot, numStateExp, numStateExpSign:
			s.err = s.incompleteTokenError()
			return Result{}, s.err
		}
		if err := s.finishScalar(EventNumber, s.numLen); err != nil {
			s.err = err
			return Result{}, err
		}
	case stateInLiteral:
		if s.literalIdx < len(s.literalExpected) {
			s.err = s.incompleteTokenError()
			return Result{}, s.err
		}
		if err := s.finishScalar(s.literalType, len(s.literalExpected)); err != nil {
			s.err = err
			return Result{}, err
		}
	}

	if s.state == stateInString {
		s.err = s.incompleteTokenError()
		return Result{}, s.err
	}

	if s.rootValues == 0 {
		s.err = &Error{Kind: KindMalformed, Reason: MalformedEmpty, Msg: "empty JSON body"}
		return Result{}, s.err
	}

	if len(s.frames) > 0 {
		s.err = &Error{Kind: KindMalformed, Reason: MalformedIncomplete, Msg: "incomplete JSON body"}
		return Result{}, s.err
	}

	if s.state != stateRootDone {
		s.err = &Error{Kind: KindMalformed, Reason: MalformedIncomplete, Msg: "incomplete JSON body"}
		return Result{}, s.err
	}

	s.finished = true
	return s.Result(), nil
}

func (s *Scanner) incompleteTokenError() error {
	if s.preflight {
		return &Error{Kind: KindMalformed, Reason: MalformedSyntax, Msg: "malformed JSON"}
	}
	return &Error{Kind: KindMalformed, Reason: MalformedIncomplete, Msg: "incomplete JSON body"}
}

// End is an alias for Finish.
func (s *Scanner) End() (Result, error) {
	return s.Finish()
}

// Result returns the current validation facts.
func (s *Scanner) Result() Result {
	return Result{
		Bytes:    int(s.bytes),
		Tokens:   s.tokens,
		MaxDepth: s.maxDepth,
	}
}

func parseHex4(b []byte) (rune, bool) {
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

func isDelimiterOrWhitespace(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', ',', ']', '}':
		return true
	default:
		return false
	}
}

func hasLiteralPrefix(data []byte) bool {
	for _, lit := range []string{"true", "false", "null"} {
		if bytes.HasPrefix(data, []byte(lit)) {
			if len(data) == len(lit) || isDelimiterOrWhitespace(data[len(lit)]) {
				return true
			}
		}
	}
	return false
}

func checkDepth(depth, limit int) error {
	if depth > limit {
		return &Error{Kind: KindTooDeep, Limit: limit, Value: depth}
	}
	return nil
}

// NewPreflightScanner applies buffered HTTP counting rules to a stream.
func NewPreflightScanner(ctx context.Context, limits Limits, opts ...Option) *Scanner {
	s := NewScanner(ctx, limits, opts...)
	s.preflight = true
	return s
}

// ScanBuffered applies streamed scanning while preserving buffered error precedence.
func (s *Scanner) ScanBuffered(data []byte, chunkSize int, alignUTF8 bool) (Result, error) {
	s.finished = false
	result := Result{Bytes: len(data)}
	if err := s.ctx.Err(); err != nil {
		return result, CanceledError(err)
	}
	if int64(len(data)) > s.limits.MaxBytes {
		return result, &Error{Kind: KindTooLarge, Limit: int(s.limits.MaxBytes), Value: len(data)}
	}
	if !utf8.Valid(data) {
		return result, &Error{Kind: KindInvalidUTF8, Msg: "invalid UTF-8"}
	}
	var err error
	for len(data) > 0 {
		n := min(len(data), chunkSize)
		if alignUTF8 {
			for n < len(data) && !utf8.RuneStart(data[n]) {
				n++
			}
		}
		if err = s.Feed(data[:n]); err != nil {
			break
		}
		data = data[n:]
	}
	if err == nil {
		_, err = s.Finish()
	}
	result.Tokens = s.tokens
	result.MaxDepth = s.maxDepth
	return result, err
}
