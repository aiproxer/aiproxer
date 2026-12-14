package openairesponses

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"sync"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/openai/openai-go/v3/packages/ssestream"
)

// leanResponsesSSESource mirrors openai-go ssestream framing for Responses
// over a raw SSE body: events dispatch on blank lines, multi-line data joins
// with newlines, [DONE] ends cleanly, partial events at EOF are dropped,
// terminal errors stay sticky, and the body closes on termination. The
// scanner starts at bufio's 4KiB initial buffer and grows only to the same
// 32MiB token cap ssestream uses, so oversized events error instead of
// truncating. Payload decoding (lean fast paths with SDK union fallback)
// lives in responsesStream.decodeFrame.
type leanResponsesSSESource struct {
	rc        io.ReadCloser
	scn       *bufio.Scanner
	err       error
	done      bool
	closeOnce sync.Once
	closeErr  error
}

func newLeanResponsesSSESource(body io.ReadCloser, initErr error) *leanResponsesSSESource {
	s := &leanResponsesSSESource{rc: body, err: initErr}
	if body != nil {
		s.scn = bufio.NewScanner(body)
		s.scn.Buffer(nil, bufio.MaxScanTokenSize<<9)
	}
	return s
}

func (s *leanResponsesSSESource) finish(err error) {
	s.done = true
	s.err = err
	_ = s.close()
}

// next returns the next dispatched SSE frame. ok=false means the stream
// ended: err is nil for a clean end ([DONE] prefix or EOF) and non-nil for a
// sticky terminal error (deferred init error, scanner/read error).
func (s *leanResponsesSSESource) next() (data []byte, eventName string, ok bool, err error) {
	if s.done {
		return nil, "", false, s.err
	}
	if s.err != nil {
		s.finish(s.err)
		return nil, "", false, s.err
	}
	if s.rc == nil {
		s.finish(nil)
		return nil, "", false, nil
	}
	for s.scn.Scan() {
		txt := s.scn.Bytes()
		if len(txt) == 0 {
			if len(data) == 0 {
				eventName = ""
				continue
			}
			if bytes.HasPrefix(data, []byte("[DONE]")) {
				s.finish(nil)
				return nil, "", false, nil
			}
			return data, eventName, true, nil
		}
		name, value, _ := bytes.Cut(txt, []byte(":"))
		if len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
		switch string(name) {
		case "":
			continue
		case "event":
			eventName = string(value)
		case "data":
			data = append(data, value...)
			data = append(data, '\n')
		}
	}
	if err := s.scn.Err(); err != nil {
		s.finish(err)
		return nil, "", false, err
	}
	s.finish(nil)
	return nil, "", false, nil
}

func (s *leanResponsesSSESource) close() error {
	s.closeOnce.Do(func() {
		if s.rc != nil {
			s.closeErr = s.rc.Close()
		}
	})
	return s.closeErr
}

// probeErrorField extracts a present top-level "error" field from a raw
// frame. Presence is value-agnostic: ssestream's gjson Exists() probe fires
// even for `"error":null`, and the lean path preserves that for well-formed
// exact-case frames. Exact-case lowercase "error" is the parity contract:
// a case-folded key ("ERROR") may match this strict struct probe where
// ssestream's exact-case gjson probe would not, and a malformed-JSON frame
// carrying an error field may be missed here where gjson's tolerant scan
// would fire. Both divergences are accepted residuals, consistent with the
// landed Chat lean decoder.
func probeErrorField(data []byte) (jsoncodec.RawMessage, bool) {
	var probe struct {
		Error jsoncodec.RawMessage `json:"error"`
	}
	if err := jsoncodec.Unmarshal(data, &probe); err != nil {
		return nil, false
	}
	if len(probe.Error) == 0 {
		return nil, false
	}
	return probe.Error, true
}

func responsesStreamError(eventName string, data []byte, rawErr jsoncodec.RawMessage) *ssestream.StreamError {
	return &ssestream.StreamError{
		Message: fmt.Sprintf("received error while streaming: %s", errorFieldString(rawErr)),
		Event:   ssestream.Event{Type: eventName, Data: data},
	}
}

func errorFieldString(raw jsoncodec.RawMessage) string {
	if string(raw) == "null" {
		return ""
	}
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := jsoncodec.Unmarshal(raw, &s); err == nil {
			return s
		}
	}
	return string(raw)
}
