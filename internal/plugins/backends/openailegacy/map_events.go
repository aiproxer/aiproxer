package openailegacy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaiusage"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/provideranswer"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/ssestream"
)

// chatStream adapts the OpenAI chat-completions SSE stream to aipapi.EventStream.
//
// Concurrency: one goroutine calls Recv at a time. Close may run concurrently with
// Recv blocked reading the next chunk; Close closes the source body to unblock it.
// Context: reading the next chunk does not observe ctx; cancel the request
// context alone may not return from Recv until Close runs (see
// [aipapi.EventStream] cancellation notes).
type chatStream struct {
	mu        sync.Mutex
	closeOnce sync.Once

	source *leanSSESource

	pending         stream.PendingEventQueue
	sawResp         bool
	sawMsg          bool
	terminalEmitted bool
	closed          bool
	activeTools     map[int64]string
	activeToolOrder []int64
	customTools     customToolProjection
	logprobs        bool
	// outputLimit records that the upstream ended the turn on the OpenAI
	// output-token-limit lexeme; it is applied to the terminal event.
	outputLimit bool
	// refusal records a content-filter refusal lexeme; it is carried verbatim
	// on the terminal with no incomplete classification (a refusal is a
	// complete upstream decision, never length taxonomy).
	refusal bool
	*coremetering.ProviderEvidenceBuffer
}

// terminalEvent builds the canonical terminal for this stream. An
// output-token-limit finish_reason carries incomplete/length; a
// content-filter refusal is carried verbatim with no incomplete
// classification. Every other stop leaves FinishReason empty so the
// continuation recorder and compaction detection keep treating it as a
// clean terminal.
func (s *chatStream) terminalEvent() aipapi.Event {
	ev := aipapi.Event{Kind: aipapi.EventResponseFinished}
	switch {
	case s.outputLimit:
		ev.ResponseStatus = "incomplete"
		ev.FinishReason = "length"
	case s.refusal:
		ev.FinishReason = "content_filter"
	}
	return ev
}

// ExecuteChatStream runs a streaming chat-completions request through the
// SDK's raw-response execution (identical auth, retries, and middleware to
// the Chat Completions streaming service) and maps the response body with
// the lean decoder. It appends the service's trailing stream JSONSet on a
// copy of opts, leaving the caller's slice untouched.
func ExecuteChatStream(ctx context.Context, cli openai.Client, params openai.ChatCompletionNewParams, maxPending int, opts ...option.RequestOption) aipapi.ManagedEventStream {
	return executeChatStream(ctx, cli, params, maxPending, nil, false, true, opts)
}

// executeChatStream is ExecuteChatStream with the plugin-only projections.
// setStream adds the stream JSONSet; the prepared-send path passes false
// because its digested body already carries stream:true. An execution error
// is deferred to the first Recv, mirroring the SDK stream's deferred-error
// contract, and any response body is closed immediately.
func executeChatStream(ctx context.Context, cli openai.Client, params openai.ChatCompletionNewParams, maxPending int, customTools map[string]struct{}, logprobs bool, setStream bool, opts []option.RequestOption) aipapi.ManagedEventStream {
	if setStream {
		opts = append(slices.Clip(opts), option.WithJSONSet("stream", true))
	}
	var rawResp *http.Response
	execErr := cli.Execute(ctx, http.MethodPost, "chat/completions", params, &rawResp, opts...)
	if execErr != nil {
		if rawResp != nil && rawResp.Body != nil {
			_ = rawResp.Body.Close()
		}
		return newChatStream(newLeanSSESource(nil, execErr), maxPending, customTools, logprobs)
	}
	if rawResp == nil {
		return newChatStream(newLeanSSESource(nil, nil), maxPending, customTools, logprobs)
	}
	return newChatStream(newLeanSSESource(rawResp.Body, nil), maxPending, customTools, logprobs)
}

func newChatStream(source *leanSSESource, maxPending int, customTools map[string]struct{}, logprobs bool) aipapi.ManagedEventStream {
	return &chatStream{
		source:                 source,
		pending:                stream.NewPendingEventQueue(maxPending),
		customTools:            newCustomToolProjection(customTools, maxPending),
		logprobs:               logprobs,
		ProviderEvidenceBuffer: coremetering.NewProviderEvidenceBuffer(),
	}
}

func (s *chatStream) push(ev aipapi.Event) error {
	return s.customTools.push(ev, s.pending.Push)
}

func (s *chatStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if ctx == nil {
		return aipapi.Event{}, aipapi.ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return aipapi.Event{}, err
	}
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return aipapi.Event{}, io.EOF
		}
		if ev, ok := s.pending.PopFront(); ok {
			s.mu.Unlock()
			return ev, nil
		}
		s.mu.Unlock()

		data, eventName, frameOK, streamErr := s.source.nextFrame()
		if streamErr != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return aipapi.Event{}, io.EOF
			}
			return aipapi.Event{}, fmt.Errorf("openai-legacy: recv stream: %w", provideranswer.FromOpenAISDK(streamErr))
		}
		if frameOK {
			if text, scanned := scanPlainChatDelta(data); scanned {
				s.mu.Lock()
				if s.closed {
					s.mu.Unlock()
					continue
				}
				if s.sawResp && s.sawMsg && len(s.customTools.names) == 0 && s.pending.Len() == 0 {
					s.mu.Unlock()
					return aipapi.Event{Kind: aipapi.EventTextDelta, Delta: text}, nil
				}
				chunk := leanChatChunk{Choices: []leanChatChoice{{Delta: leanChatDelta{Content: text}}}}
				err := s.handleChunk(chunk)
				s.mu.Unlock()
				if err != nil {
					return aipapi.Event{}, err
				}
				continue
			}
			cur, decErr := decodeLeanChatFrame(data, eventName)
			if decErr != nil {
				_, _, _ = s.source.finish(decErr)
				s.mu.Lock()
				closed := s.closed
				s.mu.Unlock()
				if closed {
					return aipapi.Event{}, io.EOF
				}
				return aipapi.Event{}, fmt.Errorf("openai-legacy: recv stream: %w", provideranswer.FromOpenAISDK(decErr))
			}
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				continue
			}
			if err := s.handleChunk(cur); err != nil {
				s.mu.Unlock()
				return aipapi.Event{}, err
			}
			s.mu.Unlock()
			continue
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return aipapi.Event{}, io.EOF
		}
		if s.terminalEmitted {
			s.mu.Unlock()
			return aipapi.Event{}, io.EOF
		}
		if !s.sawResp {
			s.mu.Unlock()
			return aipapi.Event{}, io.EOF
		}
		s.terminalEmitted = true
		if err := s.push(s.terminalEvent()); err != nil {
			s.mu.Unlock()
			return aipapi.Event{}, err
		}
		s.mu.Unlock()
	}
}

// EventReady reports whether the following Recv provably returns a
// canonical event without reading the body again. It consumes nothing and
// never reads. A pending front guarantees delivery directly. A buffered wire
// frame alone does not: the custom-tool projection may hold its events, and
// empty-delta or finish-only frames yield zero events, either of which would
// send Recv back to a blocking body read. The frame path therefore accepts
// only frames that guarantee an event: the first chunk (handleChunk always
// emits ResponseStarted or surfaces its parse error), or a plain non-empty
// text delta. A [DONE] frame is deliberately refused: consuming it calls
// finish and closes the response body synchronously before the terminal
// event returns, and an arbitrary Close may block while already-written batch
// bytes wait for the next flush. Everything else reports false and the pump
// keeps per-event flushing.
func (s *chatStream) EventReady(ctx context.Context) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.terminalEmitted {
		return false
	}
	if s.pending.Len() > 0 {
		return true
	}
	if s.source == nil || len(s.customTools.names) > 0 {
		return false
	}
	data, ok := s.source.bufferedFrameData()
	if !ok {
		return false
	}
	if bytes.HasPrefix(data, []byte("[DONE]")) {
		return false
	}
	if !s.sawResp {
		return true
	}
	text, scanned := scanPlainChatDelta(data)
	return scanned && text != ""
}

func (s *chatStream) handleChunk(ch leanChatChunk) error {
	// Decode the deferred usage value before mutating any stream state so a
	// malformed "usage" fails the chunk atomically, like an SDK decode
	// failure. Chunks arriving via leanSSESource.next are already parsed.
	if err := ch.parseUsage(); err != nil {
		return err
	}
	if !s.sawResp {
		s.sawResp = true
		if err := s.push(aipapi.Event{Kind: aipapi.EventResponseStarted}); err != nil {
			return err
		}
	}

	for _, choice := range ch.Choices {
		d := choice.Delta
		if d.Role != "" && !s.sawMsg {
			s.sawMsg = true
			if err := s.push(aipapi.Event{Kind: aipapi.EventMessageStarted}); err != nil {
				return err
			}
		}

		if len(d.ToolCalls) > 0 {
			if !s.sawMsg {
				s.sawMsg = true
				if err := s.push(aipapi.Event{Kind: aipapi.EventMessageStarted}); err != nil {
					return err
				}
			}
			for _, tc := range d.ToolCalls {
				if s.activeTools == nil {
					s.activeTools = make(map[int64]string)
				}
				if tc.ID != "" {
					if _, seen := s.activeTools[tc.Index]; !seen {
						s.activeToolOrder = append(s.activeToolOrder, tc.Index)
					}
					s.activeTools[tc.Index] = tc.ID
					if err := s.push(aipapi.Event{
						Kind:       aipapi.EventToolCallStarted,
						ToolCallID: tc.ID,
						ToolName:   tc.Function.Name,
					}); err != nil {
						return err
					}
				}
				if tc.Function.Arguments != "" {
					id := s.activeTools[tc.Index]
					if err := s.push(aipapi.Event{
						Kind:       aipapi.EventToolCallArgsDelta,
						ToolCallID: id,
						Delta:      tc.Function.Arguments,
					}); err != nil {
						return err
					}
				}
			}
		}

		if reason := deltaReasoningContent(d); reason != "" {
			if !s.sawMsg {
				s.sawMsg = true
				if err := s.push(aipapi.Event{Kind: aipapi.EventMessageStarted}); err != nil {
					return err
				}
			}
			if err := s.push(aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: reason}); err != nil {
				return err
			}
		}

		if d.Content != "" {
			if !s.sawMsg {
				s.sawMsg = true
				if err := s.push(aipapi.Event{Kind: aipapi.EventMessageStarted}); err != nil {
					return err
				}
			}
			if err := s.push(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: d.Content}); err != nil {
				return err
			}
		}

		// A refusal is assistant content, not logprobs metadata: streamed
		// delta.refusal reaches the client whether or not logprobs were
		// requested, so it is never gated on s.logprobs.
		if d.Refusal != "" {
			if err := s.push(openaicontrols.ChatRefusalEvent(d.Refusal)); err != nil {
				return err
			}
		}
		if s.logprobs && len(choice.Logprobs) > 0 && string(choice.Logprobs) != "null" {
			if err := s.push(openaicontrols.ChatLogprobsEvent(string(choice.Logprobs))); err != nil {
				return err
			}
		}

		switch choice.FinishReason {
		case "length":
			s.outputLimit = true
			s.refusal = false
		case "content_filter":
			if !s.outputLimit {
				s.refusal = true
			}
		}

		if choice.FinishReason == "tool_calls" {
			for _, idx := range s.activeToolOrder {
				if id := s.activeTools[idx]; id != "" {
					if err := s.push(aipapi.Event{
						Kind:       aipapi.EventToolCallFinished,
						ToolCallID: id,
					}); err != nil {
						return err
					}
				}
			}
			s.activeTools = nil
			s.activeToolOrder = nil
		}
	}

	if ch.parsedUsage != nil {
		usage := openaiusage.ChatUsageEvent(*ch.parsedUsage)
		openaiusage.AnnotateProviderContext(&usage, ch.ID, ch.ServiceTier)
		if err := s.push(usage); err != nil {
			return err
		}
		if s.ProviderEvidenceBuffer != nil {
			// The canonical accounting event pushed above and this host-only V2
			// draft are one provider report, so they must share one source
			// identity. Keying the draft by the upstream response id made the
			// runtime treat it as a second, independent provider observation and
			// rate the same usage twice. The non-streaming family already keys
			// its draft off the event's own dedupe key; the response id remains
			// only as a fallback for an event that carried none.
			sourceKey := strings.TrimSpace(usage.Accounting.DedupeKey)
			if sourceKey == "" {
				sourceKey = "openai.chat.usage:stream"
				if ch.ID != "" {
					sourceKey = "openai.chat.usage:" + ch.ID
				}
			}
			s.Add(openaiusage.ProviderEvidenceDraft(usage, "openai.chat.v2", sourceKey))
		}
	}
	return nil
}

func (s *chatStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	var err error
	s.closeOnce.Do(func() {
		if s.source != nil {
			err = s.source.close()
		}
	})
	return err
}

func (s *chatStream) Cancel(_ context.Context, _ leglifecycle.CancelCause) leglifecycle.CancelResult {
	err := s.Close()
	return leglifecycle.CancelResult{Mode: leglifecycle.CancelModeTransport, Err: err}
}

// deltaReasoningContent reads the OpenAI-compatible reasoning_content /
// reasoning delta fields, in that precedence order. Both are vendor
// extensions that may carry non-string payloads (structured reasoning
// objects or arrays); those are ignored, matching the pre-lean
// ExtraFields probe, instead of failing chunk decode.
func deltaReasoningContent(d leanChatDelta) string {
	if s := rawJSONString(d.ReasoningContent); s != "" {
		return s
	}
	return rawJSONString(d.Reasoning)
}

// rawJSONString decodes a JSON string raw value; non-string values yield "".
func rawJSONString(raw jsoncodec.RawMessage) string {
	if len(raw) < 2 || raw[0] != '"' {
		return ""
	}
	var s string
	if err := jsoncodec.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

// leanChatChunk is the subset of a chat-completion chunk the canonical
// mapping consumes. Decoding into it (instead of the SDK's full chunk
// type with extra-field capture) measured 15-17x faster per event.
type leanChatChunk struct {
	ID          string               `json:"id"`
	Choices     []leanChatChoice     `json:"choices"`
	Usage       jsoncodec.RawMessage `json:"usage"`
	ServiceTier string               `json:"service_tier"`
	Error       jsoncodec.RawMessage `json:"error"`

	// parsedUsage holds Usage decoded through the SDK type. It stays
	// unexported so the lean wire decode never pays for the SDK usage
	// shape on chunks that carry no usage.
	parsedUsage *openai.CompletionUsage
}

// parseUsage decodes the raw usage value into parsedUsage, once. An absent
// or null usage leaves parsedUsage nil.
func (ch *leanChatChunk) parseUsage() error {
	if ch.parsedUsage != nil || len(ch.Usage) == 0 || string(ch.Usage) == "null" {
		return nil
	}
	var parsed openai.CompletionUsage
	if err := jsoncodec.Unmarshal([]byte(ch.Usage), &parsed); err != nil {
		return err
	}
	ch.parsedUsage = &parsed
	return nil
}

type leanChatChoice struct {
	Delta        leanChatDelta        `json:"delta"`
	FinishReason string               `json:"finish_reason"`
	Logprobs     jsoncodec.RawMessage `json:"logprobs"`
}

type leanChatDelta struct {
	Role             string               `json:"role"`
	Content          string               `json:"content"`
	Refusal          string               `json:"refusal"`
	ReasoningContent jsoncodec.RawMessage `json:"reasoning_content"`
	Reasoning        jsoncodec.RawMessage `json:"reasoning"`
	ToolCalls        []leanChatToolCall   `json:"tool_calls"`
}

type leanChatToolCall struct {
	Index    int64  `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// leanSSESource mirrors openai-go ssestream semantics for Chat Completions
// over a raw SSE body: events dispatch on blank lines, multi-line data joins
// with newlines, [DONE] ends cleanly, an "error" field becomes a StreamError,
// partial events at EOF are dropped, terminal errors stay sticky, and the
// body closes on termination. Decoding targets leanChatChunk via jsoncodec
// (which falls back to stdlib errors) instead of the SDK chunk type.
// maxLeanLineBytes bounds one SSE line, matching the scanner buffer cap
// this source used before it read lines through a buffered reader.
const maxLeanLineBytes = bufio.MaxScanTokenSize << 9

// leanReaderSize is the buffered-reader window the readiness peek can
// inspect without reading. It must hold several typical chat SSE frames
// so a burst already delivered by the transport peeks as one batch;
// the bufio default (4 KiB) would cap coalescing at a handful of frames.
const leanReaderSize = 32 << 10

type leanSSESource struct {
	rc        io.ReadCloser
	br        *bufio.Reader
	line      []byte
	eofSeen   bool
	err       error
	done      bool
	closeOnce sync.Once
	closeErr  error
}

func newLeanSSESource(body io.ReadCloser, initErr error) *leanSSESource {
	s := &leanSSESource{rc: body, err: initErr}
	if body != nil {
		s.br = bufio.NewReaderSize(body, leanReaderSize)
	}
	return s
}

// trimLeanLineEnd mirrors bufio.ScanLines: one trailing newline (already
// split away in the buffered path) and one trailing carriage return.
func trimLeanLineEnd(line []byte) []byte {
	line = bytes.TrimSuffix(line, []byte("\n"))
	return bytes.TrimSuffix(line, []byte("\r"))
}

// readLine returns the next line without its terminator, mirroring
// bufio.Scanner token semantics: a final unterminated line is returned
// once, lines over maxLeanLineBytes fail with bufio.ErrTooLong, and other
// read errors surface verbatim. The returned slice is valid until the next
// readLine call; callers consume it immediately.
func (s *leanSSESource) readLine() ([]byte, bool, error) {
	if s.eofSeen {
		return nil, false, nil
	}
	for {
		frag, err := s.br.ReadSlice('\n')
		if err == nil && len(s.line) == 0 {
			return trimLeanLineEnd(frag), true, nil
		}
		s.line = append(s.line, frag...)
		switch err {
		case nil:
			if len(s.line) > maxLeanLineBytes {
				return nil, false, bufio.ErrTooLong
			}
			line := trimLeanLineEnd(s.line)
			s.line = s.line[:0]
			return line, true, nil
		case bufio.ErrBufferFull:
			if len(s.line) >= maxLeanLineBytes {
				return nil, false, bufio.ErrTooLong
			}
			continue
		case io.EOF:
			s.eofSeen = true
			if len(s.line) == 0 {
				return nil, false, nil
			}
			if len(s.line) > maxLeanLineBytes {
				return nil, false, bufio.ErrTooLong
			}
			line := trimLeanLineEnd(s.line)
			s.line = s.line[:0]
			return line, true, nil
		default:
			return nil, false, err
		}
	}
}

// frameReady reports whether the buffered bytes already hold one complete
// SSE frame (a data line terminated by a blank line). It never reads: the
// peek covers exactly the bytes already buffered, so a following nextFrame
// cannot block on the body.
func (s *leanSSESource) frameReady() bool {
	_, ok := s.bufferedFrameData()
	return ok
}

// bufferedFrameData returns the joined data payload of the first complete
// SSE frame already buffered, mirroring nextFrame's dispatch (blank-line
// termination, multi-line data joined with newlines, leading space after
// the colon stripped). It never reads: an incomplete frame at the buffer
// edge reports false so a following nextFrame remains the only reader.
func (s *leanSSESource) bufferedFrameData() ([]byte, bool) {
	if s.done || s.err != nil || s.br == nil {
		return nil, false
	}
	n := s.br.Buffered()
	if n == 0 {
		return nil, false
	}
	b, err := s.br.Peek(n)
	if err != nil {
		return nil, false
	}
	var data []byte
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			return nil, false
		}
		line := trimLeanLineEnd(b[:i])
		b = b[i+1:]
		if len(line) == 0 {
			if len(data) > 0 {
				return data, true
			}
			continue
		}
		name, value, _ := bytes.Cut(line, []byte(":"))
		if len(value) > 0 && value[0] == ' ' {
			value = value[1:]
		}
		if string(name) == "data" {
			data = append(data, value...)
			data = append(data, '\n')
		}
	}
	return nil, false
}

func (s *leanSSESource) finish(err error) (leanChatChunk, bool, error) {
	s.done = true
	s.err = err
	_ = s.close()
	return leanChatChunk{}, false, err
}

func (s *leanSSESource) next() (leanChatChunk, bool, error) {
	data, eventName, ok, err := s.nextFrame()
	if err != nil {
		return leanChatChunk{}, false, err
	}
	if !ok {
		return leanChatChunk{}, false, nil
	}
	chunk, decErr := decodeLeanChatFrame(data, eventName)
	if decErr != nil {
		return s.finish(decErr)
	}
	return chunk, true, nil
}

// nextFrame returns the next dispatched SSE frame's joined data payload.
// ok=false means the stream ended (clean [DONE]/EOF or a sticky error in
// err); the body is closed via finish on every termination path.
func (s *leanSSESource) nextFrame() (data []byte, eventName string, ok bool, err error) {
	if s.done {
		return nil, "", false, s.err
	}
	if s.err != nil {
		_, _, _ = s.finish(s.err)
		return nil, "", false, s.err
	}
	if s.rc == nil {
		_, _, _ = s.finish(nil)
		return nil, "", false, nil
	}
	for {
		txt, tokOK, lerr := s.readLine()
		if lerr != nil {
			_, _, _ = s.finish(lerr)
			return nil, "", false, lerr
		}
		if !tokOK {
			break
		}
		if len(txt) == 0 {
			if len(data) == 0 {
				eventName = ""
				continue
			}
			if bytes.HasPrefix(data, []byte("[DONE]")) {
				_, _, _ = s.finish(nil)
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
	_, _, _ = s.finish(nil)
	return nil, "", false, nil
}

// decodeLeanChatFrame is the pre-existing lean chunk decode for one frame.
// A non-nil error is terminal: the caller finishes the source with it so
// the error stays sticky and the body closes.
func decodeLeanChatFrame(data []byte, eventName string) (leanChatChunk, error) {
	var chunk leanChatChunk
	if err := jsoncodec.Unmarshal(data, &chunk); err != nil {
		// Cold path: an error frame whose sibling fields fail
		// lean decoding still surfaces as a StreamError,
		// matching ssestream's error-check-before-decode.
		if rawErr, ok := probeErrorField(data); ok {
			return leanChatChunk{}, streamError(eventName, data, rawErr)
		}
		return leanChatChunk{}, err
	}
	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		return leanChatChunk{}, streamError(eventName, data, chunk.Error)
	}
	// The SDK decodes usage as part of the chunk, so a malformed
	// usage value fails here — before any canonical event from
	// this chunk is mapped.
	if err := chunk.parseUsage(); err != nil {
		return leanChatChunk{}, err
	}
	return chunk, nil
}

// probeErrorField extracts a non-null "error" field from a raw frame.
// A nullable "error": null is not a stream error.
func probeErrorField(data []byte) (jsoncodec.RawMessage, bool) {
	var probe struct {
		Error jsoncodec.RawMessage `json:"error"`
	}
	if err := jsoncodec.Unmarshal(data, &probe); err != nil {
		return nil, false
	}
	if len(probe.Error) == 0 || string(probe.Error) == "null" {
		return nil, false
	}
	return probe.Error, true
}

func streamError(eventName string, data []byte, rawErr jsoncodec.RawMessage) *ssestream.StreamError {
	return &ssestream.StreamError{
		Message: fmt.Sprintf("received error while streaming: %s", errorFieldString(rawErr)),
		Event:   ssestream.Event{Type: eventName, Data: data},
	}
}

func errorFieldString(raw jsoncodec.RawMessage) string {
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := jsoncodec.Unmarshal(raw, &s); err == nil {
			return s
		}
	}
	return string(raw)
}

func (s *leanSSESource) close() error {
	s.closeOnce.Do(func() {
		if s.rc != nil {
			s.closeErr = s.rc.Close()
		}
	})
	return s.closeErr
}
