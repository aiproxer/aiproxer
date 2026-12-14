package openairesponses

import (
	"context"
	stdjson "encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	coremetering "github.com/aiproxer/aiproxer/internal/core/metering"
	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaiusage"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/openairesponsestream"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/provideranswer"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
)

// responsesStream adapts the OpenAI Responses SSE stream to aipapi.EventStream.
//
// Concurrency: one goroutine calls Recv at a time. Close may run concurrently
// with Recv blocked reading the next frame; Close closes the source body to
// unblock the read. Context: reading the next frame does not observe ctx;
// cancel the request context alone may not return from Recv until Close runs
// (see [aipapi.EventStream] cancellation notes).
type responsesStream struct {
	mu        sync.Mutex
	closeOnce sync.Once

	source *leanResponsesSSESource

	pending           stream.PendingEventQueue
	mapper            *openairesponsestream.Mapper
	closed            bool
	observeCompletion bool
	*coremetering.ProviderEvidenceBuffer
}

// ExecuteResponsesStream runs a streaming Responses request through the
// SDK's raw-response execution (identical auth, retries, and middleware to
// the Responses streaming service for clients constructed by openaicred,
// which both production callers use) and maps the response body with the
// lean decoder. Auth parity is construction-dependent: a plain
// openai.NewClient carrying an ambient admin key can differ from
// NewStreaming's security options, because Execute applies bearer-auth
// preference instead. It appends the service's trailing stream JSONSet on
// a copy of opts, leaving the caller's slice untouched.
func ExecuteResponsesStream(ctx context.Context, cli openai.Client, params responses.ResponseNewParams, maxPending int, opts ...option.RequestOption) aipapi.ManagedEventStream {
	return executeResponsesStream(ctx, cli, params, maxPending, false, opts)
}

// executeResponsesStream is ExecuteResponsesStream with the plugin-only
// completion observation. An execution error is deferred to the first Recv,
// mirroring the SDK stream's deferred-error contract, and any response body
// is closed immediately.
func executeResponsesStream(ctx context.Context, cli openai.Client, params responses.ResponseNewParams, maxPending int, observeCompletion bool, opts []option.RequestOption) aipapi.ManagedEventStream {
	opts = append(slices.Clip(opts), option.WithJSONSet("stream", true))
	var rawResp *http.Response
	execErr := cli.Execute(ctx, http.MethodPost, "responses", params, &rawResp, opts...)
	if execErr != nil {
		if rawResp != nil && rawResp.Body != nil {
			_ = rawResp.Body.Close()
		}
		return newResponsesStream(newLeanResponsesSSESource(nil, execErr), maxPending, observeCompletion)
	}
	if rawResp == nil {
		return newResponsesStream(newLeanResponsesSSESource(nil, nil), maxPending, observeCompletion)
	}
	return newResponsesStream(newLeanResponsesSSESource(rawResp.Body, nil), maxPending, observeCompletion)
}

func newResponsesStream(source *leanResponsesSSESource, maxPending int, observeCompletion bool) aipapi.ManagedEventStream {
	if source == nil {
		source = newLeanResponsesSSESource(nil, nil)
	}
	st := &responsesStream{
		source:                 source,
		observeCompletion:      observeCompletion,
		pending:                stream.NewPendingEventQueue(maxPending),
		ProviderEvidenceBuffer: coremetering.NewProviderEvidenceBuffer(),
	}
	st.mapper = openairesponsestream.New(&st.pending)
	return st
}

func (s *responsesStream) eventMapper() *openairesponsestream.Mapper {
	if s.mapper == nil {
		s.mapper = openairesponsestream.New(&s.pending)
	}
	return s.mapper
}

func (s *responsesStream) Recv(ctx context.Context) (aipapi.Event, error) {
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

		if s.source == nil {
			return aipapi.Event{}, io.EOF
		}
		data, eventName, ok, streamErr := s.source.next()
		if streamErr != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return aipapi.Event{}, io.EOF
			}
			return aipapi.Event{}, fmt.Errorf("openai-responses: recv stream: %w", provideranswer.FromOpenAISDK(streamErr))
		}
		if !ok {
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				return aipapi.Event{}, io.EOF
			}
			err := s.eventMapper().FinalizeOnEOF()
			s.mu.Unlock()
			if err != nil {
				return aipapi.Event{}, err
			}
			return aipapi.Event{}, io.EOF
		}

		frame, decErr := s.decodeFrame(ctx, data, eventName)
		if decErr != nil {
			s.source.finish(decErr)
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return aipapi.Event{}, io.EOF
			}
			return aipapi.Event{}, fmt.Errorf("openai-responses: recv stream: %w", provideranswer.FromOpenAISDK(decErr))
		}

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			continue
		}
		if frame.scanned && frame.kind == frameTextDelta && s.pending.Len() == 0 {
			if ev, ok := s.eventMapper().OutputTextDeltaPassthrough(frame.delta); ok {
				s.mu.Unlock()
				return ev, nil
			}
		}
		if err := s.handleFrame(frame); err != nil {
			s.mu.Unlock()
			return aipapi.Event{}, err
		}
		s.mu.Unlock()
	}
}

type leanFrameKind int

const (
	frameCold leanFrameKind = iota
	frameTextDelta
	frameFunctionArgsDelta
	frameReasoningSummaryDelta
	frameReasoningTextDelta
)

type decodedResponsesFrame struct {
	kind leanFrameKind

	// scanned marks a kind==frameTextDelta frame produced by the flat
	// byte scanner (see scanPlainResponsesTextDelta) rather than the lean
	// struct decode; only scanned frames may take the Recv passthrough.
	scanned bool

	delta        string
	itemID       string
	callID       string
	outputIndex  int64
	summaryIndex int64
	contentIndex int64

	union responses.ResponseStreamEventUnion
}

// Lean wire shapes for the hot delta events. Each carries every scalar field
// the SDK typed event validates plus the stream-error probe field, so a
// malformed value the SDK would reject fails lean decode and degrades to the
// full union parse instead of being silently accepted. The parity contract
// is exact-case lowercase wire keys: case-folded keys (for example "ERROR"
// or "DELTA") may match these structs where the SDK's exact-case decoding
// would not, and malformed-JSON error frames may not trip the strict error
// probe where ssestream's tolerant gjson scan would. Both divergences are
// accepted residuals, consistent with the landed Chat lean decoder.
type leanOutputTextDelta struct {
	Type           string               `json:"type"`
	Delta          string               `json:"delta"`
	ItemID         string               `json:"item_id"`
	OutputIndex    int64                `json:"output_index"`
	ContentIndex   int64                `json:"content_index"`
	SequenceNumber int64                `json:"sequence_number"`
	Error          jsoncodec.RawMessage `json:"error"`
}

type leanFunctionCallArgumentsDelta struct {
	Type           string               `json:"type"`
	Delta          string               `json:"delta"`
	ItemID         string               `json:"item_id"`
	CallID         string               `json:"call_id"`
	OutputIndex    int64                `json:"output_index"`
	SequenceNumber int64                `json:"sequence_number"`
	Error          jsoncodec.RawMessage `json:"error"`
}

type leanReasoningSummaryTextDelta struct {
	Type           string               `json:"type"`
	Delta          string               `json:"delta"`
	ItemID         string               `json:"item_id"`
	OutputIndex    int64                `json:"output_index"`
	SummaryIndex   int64                `json:"summary_index"`
	SequenceNumber int64                `json:"sequence_number"`
	Error          jsoncodec.RawMessage `json:"error"`
}

type leanReasoningTextDelta struct {
	Type           string               `json:"type"`
	Delta          string               `json:"delta"`
	ItemID         string               `json:"item_id"`
	OutputIndex    int64                `json:"output_index"`
	ContentIndex   int64                `json:"content_index"`
	SequenceNumber int64                `json:"sequence_number"`
	Error          jsoncodec.RawMessage `json:"error"`
}

type leanTypeProbe struct {
	Type  string               `json:"type"`
	Error jsoncodec.RawMessage `json:"error"`
}

// decodeFrame classifies one SSE frame. Dispatch is on event type only: the
// SSE event header when present, otherwise a lightweight type scan of the
// body. Hot delta types try their lean shape first and must echo the
// dispatched type back; anything else — cold/terminal/unknown types, type
// mismatches, and every lean decode failure — degrades to the full SDK union
// parse with handleUnion semantics unchanged. A present top-level "error"
// field terminates as a StreamError before any decode, matching ssestream
// for well-formed exact-case (lowercase) frames; see the case-folding and
// malformed-JSON residual noted on the lean wire shapes above.
func (s *responsesStream) decodeFrame(ctx context.Context, data []byte, eventName string) (decodedResponsesFrame, error) {
	if text, ok := scanPlainResponsesTextDelta(data, eventName); ok {
		return decodedResponsesFrame{kind: frameTextDelta, delta: text, scanned: true}, nil
	}
	candidate := eventName
	errorProbed := false
	if candidate == "" {
		var probe leanTypeProbe
		if err := jsoncodec.Unmarshal(data, &probe); err == nil {
			candidate = probe.Type
			if len(probe.Error) > 0 {
				return decodedResponsesFrame{}, responsesStreamError(eventName, data, probe.Error)
			}
			errorProbed = true
		}
	}

	switch candidate {
	case "response.output_text.delta":
		var w leanOutputTextDelta
		if err := jsoncodec.Unmarshal(data, &w); err == nil && w.Type == candidate {
			if len(w.Error) > 0 {
				return decodedResponsesFrame{}, responsesStreamError(eventName, data, w.Error)
			}
			return decodedResponsesFrame{kind: frameTextDelta, delta: w.Delta}, nil
		}
	case "response.function_call_arguments.delta":
		var w leanFunctionCallArgumentsDelta
		if err := jsoncodec.Unmarshal(data, &w); err == nil && w.Type == candidate {
			if len(w.Error) > 0 {
				return decodedResponsesFrame{}, responsesStreamError(eventName, data, w.Error)
			}
			return decodedResponsesFrame{
				kind:        frameFunctionArgsDelta,
				delta:       w.Delta,
				itemID:      w.ItemID,
				callID:      w.CallID,
				outputIndex: w.OutputIndex,
			}, nil
		}
	case "response.reasoning_summary_text.delta":
		var w leanReasoningSummaryTextDelta
		if err := jsoncodec.Unmarshal(data, &w); err == nil && w.Type == candidate {
			if len(w.Error) > 0 {
				return decodedResponsesFrame{}, responsesStreamError(eventName, data, w.Error)
			}
			return decodedResponsesFrame{
				kind:         frameReasoningSummaryDelta,
				delta:        w.Delta,
				itemID:       w.ItemID,
				outputIndex:  w.OutputIndex,
				summaryIndex: w.SummaryIndex,
			}, nil
		}
	case "response.reasoning_text.delta":
		var w leanReasoningTextDelta
		if err := jsoncodec.Unmarshal(data, &w); err == nil && w.Type == candidate {
			if len(w.Error) > 0 {
				return decodedResponsesFrame{}, responsesStreamError(eventName, data, w.Error)
			}
			return decodedResponsesFrame{
				kind:         frameReasoningTextDelta,
				delta:        w.Delta,
				itemID:       w.ItemID,
				outputIndex:  w.OutputIndex,
				contentIndex: w.ContentIndex,
			}, nil
		}
	}

	if !errorProbed {
		if rawErr, ok := probeErrorField(data); ok {
			return decodedResponsesFrame{}, responsesStreamError(eventName, data, rawErr)
		}
	}
	var union responses.ResponseStreamEventUnion
	if err := stdjson.Unmarshal(data, &union); err != nil {
		return decodedResponsesFrame{}, err
	}
	if s.observeCompletion && (union.Type == "response.completed" || union.Type == "response.incomplete") {
		s.observeCompletion = false
		observeInputTransformations(ctx, union.Response)
	}
	return decodedResponsesFrame{kind: frameCold, union: union}, nil
}

func (s *responsesStream) handleFrame(frame decodedResponsesFrame) error {
	m := s.eventMapper()
	switch frame.kind {
	case frameTextDelta:
		return m.OutputTextDelta(frame.delta)
	case frameFunctionArgsDelta:
		id := frame.itemID
		if id == "" {
			id = frame.callID
		}
		return m.ToolCallArgsDelta(id, frame.delta)
	case frameReasoningSummaryDelta:
		return m.ReasoningSummaryTextDelta(frame.itemID, frame.outputIndex, frame.summaryIndex, frame.delta)
	case frameReasoningTextDelta:
		return m.ReasoningTextDelta(frame.itemID, frame.outputIndex, frame.contentIndex, frame.delta)
	default:
		return s.handleUnion(frame.union)
	}
}

func (s *responsesStream) handleUnion(cur responses.ResponseStreamEventUnion) error {
	m := s.eventMapper()
	switch cur.Type {
	case "response.created":
		return m.ResponseCreated()
	case "response.output_text.delta":
		return m.OutputTextDelta(cur.Delta)
	case "response.completed":
		resp := cur.Response
		if err := m.BeginCompleted(); err != nil {
			return err
		}
		if err := m.EmitCompletedOutputByIndex(resp); err != nil {
			return err
		}
		if usage := usageFromResponse(resp); usage != nil {
			openaiusage.AnnotateProviderContext(usage, resp.ID, string(resp.ServiceTier))
			if err := m.PushUsage(usage); err != nil {
				return err
			}
			if s.ProviderEvidenceBuffer != nil {
				sourceKey := "openai.responses.usage:stream"
				if resp.ID != "" {
					sourceKey = "openai.responses.usage:" + resp.ID
				}
				s.Add(openaiusage.ProviderEvidenceDraft(*usage, "openai.responses.v2", sourceKey))
			}
		}
		return m.ResponseFinished()
	case "response.incomplete":
		// The upstream cut the turn off (usually the output-token limit). It
		// carries the same payload as response.completed and must terminate the
		// canonical stream with an authoritative incomplete status instead of
		// being dropped, which would leave the turn with no terminal at all.
		resp := cur.Response
		if err := m.BeginCompleted(); err != nil {
			return err
		}
		if err := m.EmitCompletedOutputByIndex(resp); err != nil {
			return err
		}
		if usage := usageFromResponse(resp); usage != nil {
			openaiusage.AnnotateProviderContext(usage, resp.ID, string(resp.ServiceTier))
			if err := m.PushUsage(usage); err != nil {
				return err
			}
			if s.ProviderEvidenceBuffer != nil {
				sourceKey := "openai.responses.usage:stream"
				if resp.ID != "" {
					sourceKey = "openai.responses.usage:" + resp.ID
				}
				s.Add(openaiusage.ProviderEvidenceDraft(*usage, "openai.responses.v2", sourceKey))
			}
		}
		return m.ResponseFinishedIncomplete(resp.IncompleteDetails.Reason)
	case "error":
		ev := cur.AsError()
		return m.StreamError(ev.Code, ev.Message, "stream error")
	case "response.output_item.added":
		addEv := cur.AsResponseOutputItemAdded()
		item := addEv.Item
		switch item.Type {
		case "custom_tool_call":
			return m.CustomToolItemAdded(item.AsCustomToolCall(), addEv.OutputIndex)
		case "function_call":
			fc := item.AsFunctionCall()
			return m.ToolCallAdded(openairesponsestream.ToolCallID(fc.ID, fc.CallID), fc.Name)
		case "reasoning":
			return m.ReasoningOutputItemAdded(addEv.OutputIndex, item)
		default:
			return nil
		}
	case "response.reasoning_summary_part.added":
		ev := cur.AsResponseReasoningSummaryPartAdded()
		return m.ReasoningSummaryPartAdded(ev.ItemID, ev.OutputIndex, ev.SummaryIndex, ev.Part.Text)
	case "response.reasoning_summary_part.done":
		ev := cur.AsResponseReasoningSummaryPartDone()
		return m.ReasoningSummaryPartDone(ev.ItemID, ev.OutputIndex, ev.SummaryIndex, ev.Part.Text)
	case "response.reasoning_summary_text.delta":
		ev := cur.AsResponseReasoningSummaryTextDelta()
		return m.ReasoningSummaryTextDelta(ev.ItemID, ev.OutputIndex, ev.SummaryIndex, ev.Delta)
	case "response.reasoning_summary_text.done":
		ev := cur.AsResponseReasoningSummaryTextDone()
		return m.ReasoningSummaryTextDone(ev.ItemID, ev.OutputIndex, ev.SummaryIndex, ev.Text)
	case "response.reasoning_text.delta":
		ev := cur.AsResponseReasoningTextDelta()
		return m.ReasoningTextDelta(ev.ItemID, ev.OutputIndex, ev.ContentIndex, ev.Delta)
	case "response.reasoning_text.done":
		ev := cur.AsResponseReasoningTextDone()
		return m.ReasoningTextDone(ev.ItemID, ev.OutputIndex, ev.ContentIndex, ev.Text)
	case "response.custom_tool_call_input.delta":
		d := cur.AsResponseCustomToolCallInputDelta()
		return m.CustomToolInputDelta(d.ItemID, d.OutputIndex, d.Delta)
	case "response.custom_tool_call_input.done":
		d := cur.AsResponseCustomToolCallInputDone()
		if !d.JSON.Input.Valid() {
			return fmt.Errorf("openai-responses: custom tool input done requires string input")
		}
		return m.CustomToolInputDone(d.ItemID, d.OutputIndex, d.Input)
	case "response.function_call_arguments.delta":
		d := cur.AsResponseFunctionCallArgumentsDelta()
		id := openairesponsestream.ToolCallIDFromRaw(d.ItemID, d.RawJSON())
		return m.ToolCallArgsDelta(id, d.Delta)
	case "response.function_call_arguments.done":
		d := cur.AsResponseFunctionCallArgumentsDone()
		raw := d.RawJSON()
		id := openairesponsestream.ToolCallIDFromRaw(d.ItemID, raw)
		return m.FinishToolCallArguments(id, openairesponsestream.FunctionNameFromRawJSON(raw), d.Arguments)
	case "response.output_item.done":
		doneEv := cur.AsResponseOutputItemDone()
		item := doneEv.Item
		switch item.Type {
		case "custom_tool_call":
			return m.CustomToolItemDone(item.AsCustomToolCall(), doneEv.OutputIndex)
		case "function_call":
			fc := item.AsFunctionCall()
			return m.FinishToolCallArguments(openairesponsestream.ToolCallID(fc.ID, fc.CallID), fc.Name, fc.Arguments)
		case "reasoning":
			return m.ReasoningOutputItemDone(doneEv.OutputIndex, item)
		default:
			return nil
		}
	default:
		// Ignore intermediate events (in_progress, queued, etc.).
	}
	return nil
}

func usageFromResponse(resp responses.Response) *aipapi.Event {
	if !resp.JSON.Usage.Valid() {
		return nil
	}
	ev := openaiusage.ResponsesUsageEvent(resp.Usage)
	return &ev
}

func (s *responsesStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	if s.mapper != nil {
		s.mapper.AbortReasoningAssembly()
	}
	s.mu.Unlock()
	var err error
	s.closeOnce.Do(func() {
		if s.source != nil {
			err = s.source.close()
		}
	})
	return err
}

func (s *responsesStream) Cancel(_ context.Context, _ leglifecycle.CancelCause) leglifecycle.CancelResult {
	err := s.Close()
	return leglifecycle.CancelResult{Mode: leglifecycle.CancelModeTransport, Err: err}
}
