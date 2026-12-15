package openresponses

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// StreamEvent represents an OpenResponses event on the wire (SSE/WebSocket).
//
// OutputIndex and ContentIndex are value-plus-presence fields: the Set
// flags carry the old pointer fields' nil-versus-zero distinction (a
// present 0 still marshals) without allocating per event. MarshalJSON
// renders them through a pointer shadow so the wire bytes, field order,
// and omitempty behavior are unchanged.
type StreamEvent struct {
	Type            string                `json:"type"`
	SequenceNumber  int                   `json:"sequence_number"`
	Response        *WireResponseResource `json:"response,omitempty"`
	OutputIndex     int                   `json:"output_index,omitempty"`
	OutputIndexSet  bool                  `json:"-"`
	ContentIndex    int                   `json:"content_index,omitempty"`
	ContentIndexSet bool                  `json:"-"`
	Item            *WireItem             `json:"item,omitempty"`
	Part            *WireContentPart      `json:"part,omitempty"`
	ItemID          string                `json:"item_id,omitempty"`
	CallID          string                `json:"call_id,omitempty"`
	Delta           string                `json:"delta,omitempty"`
	Text            string                `json:"text,omitempty"`
	Refusal         string                `json:"refusal,omitempty"`
	Summary         string                `json:"summary,omitempty"`
	Arguments       string                `json:"arguments,omitempty"`
	Signature       string                `json:"signature,omitempty"`
	Opaque          jsoncodec.RawMessage  `json:"opaque,omitempty"`
	Error           jsoncodec.RawMessage  `json:"error,omitempty"`
}

// streamEventWire is StreamEvent's wire shadow: identical field order and
// tags, with pointer indexes so a present zero marshals and an absent
// index is omitted, exactly as the pre-value fields behaved.
type streamEventWire struct {
	Type           string                `json:"type"`
	SequenceNumber int                   `json:"sequence_number"`
	Response       *WireResponseResource `json:"response,omitempty"`
	OutputIndex    *int                  `json:"output_index,omitempty"`
	ContentIndex   *int                  `json:"content_index,omitempty"`
	Item           *WireItem             `json:"item,omitempty"`
	Part           *WireContentPart      `json:"part,omitempty"`
	ItemID         string                `json:"item_id,omitempty"`
	CallID         string                `json:"call_id,omitempty"`
	Delta          string                `json:"delta,omitempty"`
	Text           string                `json:"text,omitempty"`
	Refusal        string                `json:"refusal,omitempty"`
	Summary        string                `json:"summary,omitempty"`
	Arguments      string                `json:"arguments,omitempty"`
	Signature      string                `json:"signature,omitempty"`
	Opaque         jsoncodec.RawMessage  `json:"opaque,omitempty"`
	Error          jsoncodec.RawMessage  `json:"error,omitempty"`
}

func (e StreamEvent) wire() streamEventWire {
	wire := streamEventWire{
		Type:           e.Type,
		SequenceNumber: e.SequenceNumber,
		Response:       e.Response,
		Item:           e.Item,
		Part:           e.Part,
		ItemID:         e.ItemID,
		CallID:         e.CallID,
		Delta:          e.Delta,
		Text:           e.Text,
		Refusal:        e.Refusal,
		Summary:        e.Summary,
		Arguments:      e.Arguments,
		Signature:      e.Signature,
		Opaque:         e.Opaque,
		Error:          e.Error,
	}
	if e.OutputIndexSet {
		wire.OutputIndex = &e.OutputIndex
	}
	if e.ContentIndexSet {
		wire.ContentIndex = &e.ContentIndex
	}
	return wire
}

// MarshalStreamEvent marshals a StreamEvent through its pointer shadow
// with the codec's native struct encoder. Production transports use it
// instead of MarshalJSON: a custom marshaler makes the codec fall back
// to the reflective encoder for the whole value, which measured ~3x
// slower on this type, while the shadow encodes on the fast path with
// identical bytes.
func MarshalStreamEvent(e StreamEvent) ([]byte, error) {
	return jsoncodec.Marshal(e.wire())
}

// MarshalJSON renders StreamEvent manually in struct-tag field order so
// direct callers (json.Marshal, the codec) keep byte-identical output
// without reflection. Events whose strings are not valid UTF-8 or whose
// raw fields are not valid JSON take the shadow encoder instead, which
// owns replacement-char escaping and error reporting for those edges.
func (e StreamEvent) MarshalJSON() ([]byte, error) {
	if !utf8.ValidString(e.Type) || !utf8.ValidString(e.ItemID) || !utf8.ValidString(e.CallID) ||
		!utf8.ValidString(e.Delta) || !utf8.ValidString(e.Text) || !utf8.ValidString(e.Refusal) ||
		!utf8.ValidString(e.Summary) || !utf8.ValidString(e.Arguments) || !utf8.ValidString(e.Signature) ||
		(len(e.Opaque) > 0 && !jsoncodec.Valid(e.Opaque)) ||
		(len(e.Error) > 0 && !jsoncodec.Valid(e.Error)) {
		return jsoncodec.Marshal(e.wire())
	}
	size := 48 + len(e.Type) + len(e.ItemID) + len(e.CallID) + len(e.Delta) + len(e.Text) +
		len(e.Refusal) + len(e.Summary) + len(e.Arguments) + len(e.Signature) +
		len(e.Opaque) + len(e.Error)
	dst := make([]byte, 0, size)
	dst = append(dst, `{"type":`...)
	dst = jsoncodec.AppendJSONString(dst, e.Type)
	dst = append(dst, `,"sequence_number":`...)
	dst = strconv.AppendInt(dst, int64(e.SequenceNumber), 10)
	if e.Response != nil {
		b, err := jsoncodec.Marshal(e.Response)
		if err != nil {
			return nil, err
		}
		dst = append(dst, `,"response":`...)
		dst = append(dst, b...)
	}
	if e.OutputIndexSet {
		dst = append(dst, `,"output_index":`...)
		dst = strconv.AppendInt(dst, int64(e.OutputIndex), 10)
	}
	if e.ContentIndexSet {
		dst = append(dst, `,"content_index":`...)
		dst = strconv.AppendInt(dst, int64(e.ContentIndex), 10)
	}
	if e.Item != nil {
		b, err := jsoncodec.Marshal(e.Item)
		if err != nil {
			return nil, err
		}
		dst = append(dst, `,"item":`...)
		dst = append(dst, b...)
	}
	if e.Part != nil {
		b, err := jsoncodec.Marshal(e.Part)
		if err != nil {
			return nil, err
		}
		dst = append(dst, `,"part":`...)
		dst = append(dst, b...)
	}
	for _, f := range []struct {
		name string
		val  string
	}{
		{"item_id", e.ItemID},
		{"call_id", e.CallID},
		{"delta", e.Delta},
		{"text", e.Text},
		{"refusal", e.Refusal},
		{"summary", e.Summary},
		{"arguments", e.Arguments},
		{"signature", e.Signature},
	} {
		if f.val != "" {
			dst = append(dst, `,"`...)
			dst = append(dst, f.name...)
			dst = append(dst, `":`...)
			dst = jsoncodec.AppendJSONString(dst, f.val)
		}
	}
	if len(e.Opaque) > 0 {
		dst = append(dst, `,"opaque":`...)
		dst = appendCompactJSON(dst, e.Opaque)
	}
	if len(e.Error) > 0 {
		dst = append(dst, `,"error":`...)
		dst = appendCompactJSON(dst, e.Error)
	}
	dst = append(dst, '}')
	return dst, nil
}

// appendCompactJSON appends raw JSON with insignificant whitespace
// stripped, matching the codec's RawMessage encoding. Callers validate
// raw with jsoncodec.Valid first, so Compact cannot fail here; on the
// unexpected error it appends nothing rather than partial bytes.
func appendCompactJSON(dst []byte, raw []byte) []byte {
	var buf bytes.Buffer
	buf.Grow(len(raw))
	if err := json.Compact(&buf, raw); err != nil {
		return dst
	}
	return append(dst, buf.Bytes()...)
}

// UnmarshalJSON decodes StreamEvent through its pointer shadow, restoring
// the presence flags from pointer nil-ness.
func (e *StreamEvent) UnmarshalJSON(data []byte) error {
	var wire streamEventWire
	if err := jsoncodec.Unmarshal(data, &wire); err != nil {
		return err
	}
	*e = StreamEvent{
		Type:           wire.Type,
		SequenceNumber: wire.SequenceNumber,
		Response:       wire.Response,
		Item:           wire.Item,
		Part:           wire.Part,
		ItemID:         wire.ItemID,
		CallID:         wire.CallID,
		Delta:          wire.Delta,
		Text:           wire.Text,
		Refusal:        wire.Refusal,
		Summary:        wire.Summary,
		Arguments:      wire.Arguments,
		Signature:      wire.Signature,
		Opaque:         wire.Opaque,
		Error:          wire.Error,
	}
	if wire.OutputIndex != nil {
		e.OutputIndex = *wire.OutputIndex
		e.OutputIndexSet = true
	}
	if wire.ContentIndex != nil {
		e.ContentIndex = *wire.ContentIndex
		e.ContentIndexSet = true
	}
	return nil
}

// FormatSSEEvent formats a StreamEvent into SSE wire bytes:
// event: <Type>\n
// data: <JSON>\n\n
func FormatSSEEvent(evt StreamEvent) ([]byte, error) {
	if evt.Type == "" || strings.ContainsAny(evt.Type, "\r\n") {
		return nil, fmt.Errorf("%w: invalid or unsafe event type", ErrEncodeFailed)
	}

	dataBytes, err := evt.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("%w: failed to marshal stream event: %v", ErrEncodeFailed, err)
	}
	return frameSSEEvent(evt.Type, dataBytes), nil
}

// frameSSEEvent builds one SSE frame ("event: <type>\\ndata: <payload>\\n\\n")
// from already-marshaled payload bytes. SSE data is line-oriented: every
// physical payload line must carry its own data: prefix.
func frameSSEEvent(eventType string, dataBytes []byte) []byte {
	// The common case needs no rewrite: build the frame directly instead of
	// copying the payload through a string and fmt.Sprintf.
	const headerPrefix = "event: "
	const dataPrefix = "\ndata: "
	const terminator = "\n\n"
	if bytes.IndexByte(dataBytes, '\n') < 0 && bytes.IndexByte(dataBytes, '\r') < 0 {
		out := make([]byte, 0, len(headerPrefix)+len(eventType)+len(dataPrefix)+len(dataBytes)+len(terminator))
		out = append(out, headerPrefix...)
		out = append(out, eventType...)
		out = append(out, dataPrefix...)
		out = append(out, dataBytes...)
		out = append(out, terminator...)
		return out
	}
	normalized := bytes.ReplaceAll(dataBytes, []byte("\r\n"), []byte("\n"))
	normalized = bytes.ReplaceAll(normalized, []byte("\r"), []byte("\n"))
	lines := bytes.Split(normalized, []byte("\n"))
	out := make([]byte, 0, len(headerPrefix)+len(eventType)+len(dataPrefix)+len(dataBytes)+len(terminator)+(len(lines)-1)*len(dataPrefix))
	out = append(out, headerPrefix...)
	out = append(out, eventType...)
	for i, line := range lines {
		if i == 0 {
			out = append(out, dataPrefix...)
		} else {
			out = append(out, "\ndata: "...)
		}
		out = append(out, line...)
	}
	out = append(out, terminator...)
	return out
}

// FormattedDONE returns the literal terminal SSE payload:
// data: [DONE]\n\n
func FormattedDONE() []byte {
	return []byte("data: [DONE]\n\n")
}

// SSEWriter formats and streams OpenResponses events over an io.Writer.
type SSEWriter struct {
	writer          io.Writer
	terminalEmitted bool
	doneEmitted     bool
}

// NewSSEWriter constructs an SSEWriter wrapping w.
func NewSSEWriter(w io.Writer) *SSEWriter {
	return &SSEWriter{
		writer: w,
	}
}

const maxPooledSSEBufferCap = 4 << 20

type sseJSONBuf struct {
	buf *bytes.Buffer
	enc *jsoncodec.Encoder
}

var sseJSONPool = sync.Pool{
	New: func() any {
		buf := new(bytes.Buffer)
		return &sseJSONBuf{buf: buf, enc: jsoncodec.NewEncoder(buf)}
	},
}

var sseRawBufPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

func acquireSSEJSONBuf() *sseJSONBuf {
	v := sseJSONPool.Get()
	if s, ok := v.(*sseJSONBuf); ok && s != nil && s.buf != nil && s.enc != nil {
		s.buf.Reset()
		return s
	}
	buf := new(bytes.Buffer)
	return &sseJSONBuf{buf: buf, enc: jsoncodec.NewEncoder(buf)}
}

func putSSEJSONBuf(s *sseJSONBuf) {
	if s == nil || s.buf == nil {
		return
	}
	s.buf.Reset()
	if s.buf.Cap() > maxPooledSSEBufferCap {
		return
	}
	sseJSONPool.Put(s)
}

func acquireSSERawBuffer() *bytes.Buffer {
	v := sseRawBufPool.Get()
	if buf, ok := v.(*bytes.Buffer); ok && buf != nil {
		buf.Reset()
		return buf
	}
	return new(bytes.Buffer)
}

func putSSERawBuffer(buf *bytes.Buffer) {
	if buf == nil {
		return
	}
	buf.Reset()
	if buf.Cap() > maxPooledSSEBufferCap {
		return
	}
	sseRawBufPool.Put(buf)
}

// WriteEvent formats and writes a single StreamEvent. It encodes into a
// pooled buffer and writes the frame directly, avoiding the marshal-then-
// copy allocation pair of FormatSSEEvent. The emitted bytes are identical
// to FormatSSEEvent: the encoder keeps its default HTML escaping, matching
// jsoncodec.Marshal.
func (s *SSEWriter) WriteEvent(evt StreamEvent) error {
	if s.doneEmitted || s.terminalEmitted {
		return &SequenceError{
			Code:     "output_after_terminal",
			Event:    evt.Type,
			Sequence: evt.SequenceNumber,
			Message:  "cannot write event after terminal event or DONE",
			Err:      ErrOutputAfterTerminal,
		}
	}
	if evt.Type == "" || strings.ContainsAny(evt.Type, "\r\n") {
		return fmt.Errorf("%w: invalid or unsafe event type", ErrEncodeFailed)
	}

	// Steady-state text deltas are the hot SSE path: render the frame
	// directly instead of reflecting the whole StreamEvent through the
	// JSON encoder per delta. The fast path engages only when every field
	// outside the delta envelope is at its omitempty zero, so the bytes
	// are identical to FormatSSEEvent; anything else takes the encoder.
	raw := acquireSSERawBuffer()
	deltaFrame, ok := appendTextDeltaSSEFrame(raw.Bytes(), evt)
	if !ok {
		putSSERawBuffer(raw)
	} else {
		defer putSSERawBuffer(raw)
		// appendTextDeltaSSEFrame appends to raw's bytes, but a grown
		// result lives in a fresh backing array raw cannot retain.
		// Copying the frame into raw grows raw's own backing to the
		// frame size, so pooled reuse stays allocation-free in steady
		// state; the copy is one small memcpy per delta.
		raw.Write(deltaFrame)
		if _, err := s.writer.Write(raw.Bytes()); err != nil {
			return err
		}
		if f, ok := s.writer.(http.Flusher); ok {
			f.Flush()
		}
		return nil
	}

	pooled := acquireSSEJSONBuf()
	// Only an encoder that encoded successfully returns to the pool: an
	// encoder (or a future jsoncodec backend) that latches an encode error
	// must never poison later, unrelated writers.
	encodeOK := false
	defer func() {
		if encodeOK {
			putSSEJSONBuf(pooled)
		}
	}()
	buf := pooled.buf
	buf.WriteString("event: ")
	buf.WriteString(evt.Type)
	buf.WriteString("\ndata: ")
	payloadStart := buf.Len()
	if err := pooled.enc.Encode(evt.wire()); err != nil {
		return fmt.Errorf("%w: failed to marshal stream event: %v", ErrEncodeFailed, err)
	}
	encodeOK = true
	payloadEnd := buf.Len()
	if payloadEnd > payloadStart && buf.Bytes()[payloadEnd-1] == '\n' {
		payloadEnd--
	}
	payload := buf.Bytes()[payloadStart:payloadEnd]
	var frame []byte
	if bytes.ContainsAny(payload, "\r\n") {
		raw := acquireSSERawBuffer()
		defer putSSERawBuffer(raw)
		raw.Write(buf.Bytes()[:payloadStart])
		for i := 0; i < len(payload); i++ {
			switch payload[i] {
			case '\r':
				if i+1 < len(payload) && payload[i+1] == '\n' {
					i++
				}
				raw.WriteString("\ndata: ")
			case '\n':
				raw.WriteString("\ndata: ")
			default:
				raw.WriteByte(payload[i])
			}
		}
		raw.WriteString("\n\n")
		frame = raw.Bytes()
	} else {
		buf.Truncate(payloadEnd)
		buf.WriteString("\n\n")
		frame = buf.Bytes()
	}

	if _, err := s.writer.Write(frame); err != nil {
		return err
	}
	if f, ok := s.writer.(http.Flusher); ok {
		f.Flush()
	}

	if isTerminalEventType(evt.Type) {
		s.terminalEmitted = true
	}
	return nil
}

// appendTextDeltaSSEFrame renders a response.output_text.delta frame
// without the struct encoder. It returns ok=false (leaving dst untouched)
// for any event carrying a field outside the delta envelope
// (type/sequence_number/output_index/content_index/item_id/delta), or
// with invalid UTF-8 in item_id/delta, where AppendJSONString's contract
// can diverge from the encoder backend; the caller then takes the
// general encode path. Field order and omitempty behavior mirror the
// StreamEvent tags exactly, and AppendJSONString matches Marshal's
// HTML-escaping string form, so the emitted bytes are identical to
// FormatSSEEvent. The payload can never contain a raw CR/LF (strings go
// through AppendJSONString, the rest is literals and digits), so no
// multiline re-framing is needed.
func appendTextDeltaSSEFrame(dst []byte, evt StreamEvent) ([]byte, bool) {
	if evt.Type != "response.output_text.delta" || evt.Response != nil || evt.Item != nil || evt.Part != nil ||
		evt.CallID != "" || evt.Text != "" || evt.Refusal != "" || evt.Summary != "" ||
		evt.Arguments != "" || evt.Signature != "" || len(evt.Opaque) != 0 || len(evt.Error) != 0 ||
		!utf8.ValidString(evt.ItemID) || !utf8.ValidString(evt.Delta) {
		return dst, false
	}
	dst = append(dst, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":"...)
	dst = strconv.AppendInt(dst, int64(evt.SequenceNumber), 10)
	if evt.OutputIndexSet {
		dst = append(dst, ",\"output_index\":"...)
		dst = strconv.AppendInt(dst, int64(evt.OutputIndex), 10)
	}
	if evt.ContentIndexSet {
		dst = append(dst, ",\"content_index\":"...)
		dst = strconv.AppendInt(dst, int64(evt.ContentIndex), 10)
	}
	if evt.ItemID != "" {
		dst = append(dst, ",\"item_id\":"...)
		dst = jsoncodec.AppendJSONString(dst, evt.ItemID)
	}
	if evt.Delta != "" {
		dst = append(dst, ",\"delta\":"...)
		dst = jsoncodec.AppendJSONString(dst, evt.Delta)
	}
	dst = append(dst, "}\n\n"...)
	return dst, true
}

// WriteDONE writes the terminal data: [DONE]\n\n chunk.
func (s *SSEWriter) WriteDONE() error {
	if s.doneEmitted {
		return &SequenceError{
			Code:    "duplicate_terminal",
			Message: "DONE already emitted",
			Err:     ErrDuplicateTerminal,
		}
	}

	if !s.terminalEmitted {
		return &SequenceError{
			Code:    "done_before_terminal",
			Message: "cannot write DONE before terminal response event",
			Err:     ErrSequenceViolation,
		}
	}

	if _, err := s.writer.Write(FormattedDONE()); err != nil {
		return err
	}
	if f, ok := s.writer.(http.Flusher); ok {
		f.Flush()
	}
	s.doneEmitted = true
	return nil
}

func isTerminalEventType(t string) bool {
	switch t {
	case "response.completed", "response.failed", "response.incomplete":
		return true
	default:
		return false
	}
}

// StreamErrorToRawMessage converts a aipapi.StreamError into raw JSON bytes for event.error payloads.
func StreamErrorToRawMessage(err *aipapi.StreamError) jsoncodec.RawMessage {
	if err == nil {
		return jsoncodec.RawMessage("null")
	}
	m := map[string]string{
		"code":    err.Code,
		"message": sanitizeErrorMessage(err.Message),
	}
	b, _ := jsoncodec.Marshal(m)
	return b
}
