package openailegacy

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// streamChunkState holds reusable wire state for chat.completion.chunk SSE frames.
type streamChunkState struct {
	chunk   wireChatCompletion
	choices [1]wireChatChoice
	delta   wireDelta
	fn      wireLegacyToolDeltaFn
	tools   [1]wireLegacyToolDelta
}

// maxPlainTextDeltaBytes bounds the text-delta fast path to the measured
// ~40-byte plain deltas (#2555); larger or non-plain deltas keep the struct
// encoder path.
const maxPlainTextDeltaBytes = 64

// isPlainTextDelta reports whether s can be copied verbatim into a JSON
// string value: non-empty, bounded, and plain ASCII needing no escapes
// under the SetEscapeHTML(false) encoder (jsonshape's check).
func isPlainTextDelta(s string) bool {
	return s != "" && len(s) <= maxPlainTextDeltaBytes &&
		jsonshape.UnescapedASCIIPrefix(s, false) == len(s)
}

// marshalWireString renders s as a quoted JSON string with the same
// SetEscapeHTML(false) encoder FlushSSEDataJSON uses, without the newline.
func marshalWireString(s string) []byte {
	var buf bytes.Buffer
	enc := jsoncodec.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return []byte(`""`)
	}
	b := buf.Bytes()
	return b[:len(b)-1]
}

// EncodeOptions controls wire identifiers for encoded Chat Completions payloads.
type EncodeOptions struct {
	CompletionID             string
	CreatedAt                int64
	ExposeAipUsageExtensions bool
	// KeepLateReasoning sends reasoning that follows visible output on
	// reasoning_content, where clients group it above that output.
	KeepLateReasoning bool
	// OnLateReasoningOmitted reports omitted reasoning once per response.
	OnLateReasoningOmitted func(ctx context.Context, deltas, bytes int)
}

type wireChatCompletion struct {
	ID      string           `json:"id"`
	Object  string           `json:"object"`
	Created int64            `json:"created"`
	Model   string           `json:"model"`
	Choices []wireChatChoice `json:"choices"`
	Usage   *wireUsageLegacy `json:"usage,omitempty"`
}

type wireChatChoice struct {
	Index        int                  `json:"index"`
	Message      *wireAssistant       `json:"message,omitempty"`
	Delta        *wireDelta           `json:"delta,omitempty"`
	FinishReason *string              `json:"finish_reason"`
	Logprobs     jsoncodec.RawMessage `json:"logprobs,omitempty"`
}

type wireAssistant struct {
	Role             string               `json:"role"`
	Content          jsoncodec.RawMessage `json:"content,omitempty"` // JSON string or multimodal part array
	Refusal          string               `json:"refusal,omitempty"`
	ReasoningContent string               `json:"reasoning_content,omitempty"`
	Reasoning        string               `json:"reasoning,omitempty"`
	ToolCalls        []wireToolCallNS     `json:"tool_calls,omitempty"`
}

type wireToolCallNS struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireDelta struct {
	Role             string                `json:"role,omitempty"`
	Content          string                `json:"content,omitempty"`
	Refusal          string                `json:"refusal,omitempty"`
	ReasoningContent string                `json:"reasoning_content,omitempty"`
	Reasoning        string                `json:"reasoning,omitempty"`
	ToolCalls        []wireLegacyToolDelta `json:"tool_calls,omitempty"`
}

type wireLegacyToolDelta struct {
	Index    int                    `json:"index"`
	ID       string                 `json:"id,omitempty"`
	Type     string                 `json:"type,omitempty"`
	Function *wireLegacyToolDeltaFn `json:"function,omitempty"`
}

type wireLegacyToolDeltaFn struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type wireUsageLegacy struct {
	PromptTokens            int                          `json:"prompt_tokens"`
	CompletionTokens        int                          `json:"completion_tokens"`
	TotalTokens             int                          `json:"total_tokens"`
	PromptTokensDetails     *wirePromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *wireCompletionTokensDetails `json:"completion_tokens_details,omitempty"`
	CostNanoUnits           int64                        `json:"x_aip_cost_nano_units,omitempty"`
	Currency                string                       `json:"x_aip_currency,omitempty"`
	CostSource              string                       `json:"x_aip_cost_source,omitempty"`
}

type wirePromptTokensDetails struct {
	CachedTokens   int `json:"cached_tokens,omitempty"`
	UncachedTokens int `json:"x_aip_uncached_tokens,omitempty"`
	CacheWrite     int `json:"x_aip_cache_write_tokens,omitempty"`
}

type wireCompletionTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens,omitempty"`
}

func wireLegacyUsage(col aipapi.Collected, exposeExt bool) *wireUsageLegacy {
	if col.InputTokens == 0 && col.OutputTokens == 0 && col.CacheReadTokens == 0 && col.CacheWriteTokens == 0 && col.ReasoningTokens == 0 && col.TotalTokens == 0 && col.CostNanoUnits == 0 {
		return nil
	}
	// The OpenAI prompt count contains the cached and rewritten prompt subsets,
	// so a producer that reports them outside its input counter is translated
	// here. The OpenAI total covers the translated prompt and the completion:
	// a provider total that differs stays in the canonical evidence and never
	// leaks into the wire total.
	promptTokens := col.InclusiveInputTokens()
	u := &wireUsageLegacy{
		PromptTokens:     promptTokens,
		CompletionTokens: col.OutputTokens,
		TotalTokens:      promptTokens + col.OutputTokens,
	}
	if col.CacheReadTokens > 0 || col.CacheWriteTokens > 0 {
		u.PromptTokensDetails = &wirePromptTokensDetails{CachedTokens: col.CacheReadTokens}
		if exposeExt {
			u.PromptTokensDetails.UncachedTokens = col.UncachedInputTokens()
			u.PromptTokensDetails.CacheWrite = col.CacheWriteTokens
		}
	}
	if col.ReasoningTokens > 0 {
		u.CompletionTokensDetails = &wireCompletionTokensDetails{ReasoningTokens: col.ReasoningTokens}
	}
	if exposeExt {
		u.CostNanoUnits = col.CostNanoUnits
		u.Currency = col.Currency
		u.CostSource = col.CostSource
	}
	return u
}

// marshalChatAssistantContent returns JSON for Chat Completions assistant message content:
// a JSON string when there is text-only output, otherwise a parts array (text + image_url / file).
func marshalChatAssistantContent(col aipapi.Collected) (jsoncodec.RawMessage, error) {
	if len(col.AssistantMedia) == 0 {
		return jsoncodec.Marshal(col.Text.String())
	}
	parts := []map[string]any{}
	if col.Text.String() != "" {
		parts = append(parts, map[string]any{"type": "text", "text": col.Text.String()})
	}
	for _, p := range col.AssistantMedia {
		switch p.Kind {
		case aipapi.PartImageRef:
			parts = append(parts, map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": p.ImageRef},
			})
		case aipapi.PartFileRef:
			parts = append(parts, map[string]any{
				"type": "file",
				"file": map[string]any{"file_id": p.FileRef},
			})
		}
	}
	return jsoncodec.Marshal(parts)
}

func newResponseID() string { return "chatcmpl_" + rand.Text() }

func defaultEncodeOptions(opts EncodeOptions) EncodeOptions {
	if opts.CompletionID == "" {
		opts.CompletionID = newResponseID()
	}
	if opts.CreatedAt == 0 {
		opts.CreatedAt = time.Now().Unix()
	}
	return opts
}

// WriteNonStreamJSON encodes a completed canonical stream as chat.completion JSON.
func WriteNonStreamJSON(ctx context.Context, w http.ResponseWriter, call *aipapi.Call, es aipapi.EventStream, opts EncodeOptions) error {
	model := ModelFromCall(call)
	if model == "" {
		model = "gpt-4o-mini"
	}
	opts = defaultEncodeOptions(opts)
	return writeNonStreamJSONCore(ctx, w, model, opts.CompletionID, opts.CreatedAt, opts.ExposeAipUsageExtensions, func(w http.ResponseWriter) {
		sessionwire.WriteResponseCarriers(w, call)
	}, opts.orderReasoning(es))
}

func writeNonStreamJSONCore(ctx context.Context, w http.ResponseWriter, model, cid string, ts int64, exposeExt bool, writeCarriers func(w http.ResponseWriter), es aipapi.EventStream) error {
	tee := openaiwire.TeeTerminal(es)
	output := chatOutputStream{EventStream: tee}
	col, err := aipapi.Collect(ctx, &output)
	if err != nil {
		return err
	}
	if col.FinishReceived {
		frontendpipe.NotePrefixConsumption(ctx, tee.Status())
	}
	tools := col.OrderedToolCalls()
	stop := "stop"
	if len(tools) > 0 {
		stop = "tool_calls"
	}
	// An output-token-limit stop wins over tool_calls: the upstream may have cut
	// the turn off midway through tool arguments. A content-filter refusal is
	// surfaced verbatim (never length taxonomy, never clean-stop).
	if tee.IsOutputLimitTerminal(col) {
		stop = "length"
	} else if col.FinishReason == "content_filter" {
		stop = "content_filter"
	}
	contentJSON, err := marshalChatAssistantContent(col)
	if err != nil {
		return err
	}
	msg := &wireAssistant{Role: "assistant", Content: contentJSON, Refusal: output.refusal.String()}
	if reasoning := col.Reasoning.String(); reasoning != "" {
		msg.ReasoningContent = reasoning
		msg.Reasoning = reasoning
	}
	for _, tc := range tools {
		var wtc wireToolCallNS
		wtc.ID = tc.ID
		wtc.Type = "function"
		wtc.Function.Name = tc.Name
		wtc.Function.Arguments = tc.Arguments
		msg.ToolCalls = append(msg.ToolCalls, wtc)
	}
	logprobs, err := output.result()
	if err != nil {
		return err
	}
	out := wireChatCompletion{
		ID:      cid,
		Object:  "chat.completion",
		Created: ts,
		Model:   model,
		Choices: []wireChatChoice{{
			Index:        0,
			Message:      msg,
			FinishReason: &stop,
			Logprobs:     logprobs,
		}},
	}
	out.Usage = wireLegacyUsage(col, exposeExt)
	if writeCarriers != nil {
		writeCarriers(w)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	return jsoncodec.NewEncoder(w).Encode(out)
}

// WriteStreamSSE emits chat.completion.chunk SSE events incrementally from the canonical stream.
func WriteStreamSSE(ctx context.Context, w http.ResponseWriter, call *aipapi.Call, es aipapi.EventStream, opts EncodeOptions) error {
	model := ModelFromCall(call)
	if model == "" {
		model = "gpt-4o-mini"
	}
	opts = defaultEncodeOptions(opts)
	stream, lateFilter := opts.streamingLateReasoning(ctx, es)
	return writeStreamSSECore(ctx, w, model, opts.CompletionID, opts.CreatedAt, opts.ExposeAipUsageExtensions, func(w http.ResponseWriter) {
		sessionwire.WriteResponseCarriers(w, call)
	}, stream, lateFilter)
}

func writeStreamSSECore(ctx context.Context, w http.ResponseWriter, model, cid string, ts int64, exposeExt bool, writeCarriers func(w http.ResponseWriter), es aipapi.EventStream, lateFilter *lateReasoningFilter) error {
	// The encoder owns cleanup until PumpSSE takes over.
	closeBeforePump := true
	defer func() {
		if closeBeforePump && es != nil {
			_ = es.Close() // Preserve the initial framing/write failure.
		}
	}()
	if writeCarriers != nil {
		writeCarriers(w)
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fl, ok := w.(http.Flusher)
	if !ok {
		return fmt.Errorf("openailegacy: ResponseWriter is not a Flusher")
	}
	// Already-buffered events coalesce into one flush per batch: every
	// per-event Flush below goes through the batch, and the pump flushes
	// once at each batch end (immediately when a single event is ready).
	batch, batchCtx := frontendpipe.NewFlushBatch(ctx, fl)
	fl = batch

	var st streamChunkState
	st.chunk.ID = cid
	st.chunk.Object = "chat.completion.chunk"
	st.chunk.Created = ts
	st.chunk.Model = model
	st.choices[0].Index = 0
	st.choices[0].FinishReason = nil
	st.delta.Role = "assistant"
	st.choices[0].Delta = &st.delta
	st.chunk.Choices = st.choices[:]
	if err := stream.FlushSSEDataJSON(w, fl, st.chunk); err != nil {
		return err
	}

	// Text-delta fast path (#2555): plain bounded deltas render as a
	// precomputed prefix + verbatim delta + suffix, with the literal quotes
	// around delta in the prefix/suffix, instead of reflecting the chunk
	// struct per event. The prefix is built lazily on the first plain delta.
	// Every other case below assigns st.delta fresh before flushing, so
	// bypassing st here cannot leak a stale delta into a later frame.
	// FlushSSEDataJoined still does the single Write + Flush.
	var textDeltaPrefix, textDeltaSuffix []byte

	var usageCol aipapi.Collected
	// streamToolIndex stays nil until the first tool call: text-only
	// streams (the overwhelming majority) never allocate the map.
	// Reads from a nil map are safe; both insert sites allocate lazily.
	var streamToolIndex map[string]int
	nextToolStreamIndex := 0
	sawTool := false

	closeBeforePump = false
	return frontendpipe.PumpSSEWithFailure(batchCtx, w, es, fmt.Errorf("openailegacy: stream ended without response_finished"), func(ev aipapi.Event) (bool, error) {
		if lateFilter != nil && !lateFilter.keep(ctx, ev) {
			return false, nil
		}
		switch ev.Kind {
		case aipapi.EventResponseStarted, aipapi.EventMessageStarted:
		case aipapi.EventUsageDelta:
			usageCol.AccumulateUsage(ev)
		case aipapi.EventTextDelta:
			if isPlainTextDelta(ev.Delta) {
				if textDeltaPrefix == nil {
					textDeltaPrefix = []byte(`{"id":` + string(marshalWireString(cid)) +
						`,"object":"chat.completion.chunk","created":` + strconv.FormatInt(ts, 10) +
						`,"model":` + string(marshalWireString(model)) +
						`,"choices":[{"index":0,"delta":{"content":"`)
					textDeltaSuffix = []byte(`"},"finish_reason":null}]}`)
				}
				if err := stream.FlushSSEDataJoined(w, fl, textDeltaPrefix, []byte(ev.Delta), textDeltaSuffix); err != nil {
					return false, err
				}
			} else {
				st.choices[0].FinishReason = nil
				st.delta = wireDelta{Content: ev.Delta}
				st.choices[0].Delta = &st.delta
				if err := stream.FlushSSEDataJSON(w, fl, st.chunk); err != nil {
					return false, err
				}
			}
		case aipapi.EventItem:
			raw := openaicontrols.ChatLogprobsFromEvent(ev)
			refusal, err := openaicontrols.ChatRefusalFromEvent(ev)
			if err != nil {
				return false, err
			}
			if len(raw) != 0 || refusal != "" {
				st.choices[0].FinishReason = nil
				st.delta = wireDelta{Refusal: refusal}
				st.choices[0].Delta = &st.delta
				st.choices[0].Logprobs = raw
				err := stream.FlushSSEDataJSON(w, fl, st.chunk)
				st.choices[0].Logprobs = nil
				if err != nil {
					return false, err
				}
			}
		case aipapi.EventToolCallStarted:
			sawTool = true
			idx := nextToolStreamIndex
			nextToolStreamIndex++
			if streamToolIndex == nil {
				streamToolIndex = make(map[string]int)
			}
			streamToolIndex[ev.ToolCallID] = idx
			st.choices[0].FinishReason = nil
			st.fn = wireLegacyToolDeltaFn{Name: ev.ToolName}
			st.tools[0] = wireLegacyToolDelta{
				Index:    idx,
				ID:       ev.ToolCallID,
				Type:     "function",
				Function: &st.fn,
			}
			st.delta = wireDelta{ToolCalls: st.tools[:]}
			st.choices[0].Delta = &st.delta
			if err := stream.FlushSSEDataJSON(w, fl, st.chunk); err != nil {
				return false, err
			}
		case aipapi.EventToolCallArgsDelta:
			sawTool = true
			idx, ok := streamToolIndex[ev.ToolCallID]
			if !ok {
				idx = nextToolStreamIndex
				nextToolStreamIndex++
				if streamToolIndex == nil {
					streamToolIndex = make(map[string]int)
				}
				streamToolIndex[ev.ToolCallID] = idx
			}
			st.choices[0].FinishReason = nil
			st.fn = wireLegacyToolDeltaFn{Arguments: ev.Delta}
			st.tools[0] = wireLegacyToolDelta{
				Index:    idx,
				Function: &st.fn,
			}
			st.delta = wireDelta{ToolCalls: st.tools[:]}
			st.choices[0].Delta = &st.delta
			if err := stream.FlushSSEDataJSON(w, fl, st.chunk); err != nil {
				return false, err
			}
		case aipapi.EventToolCallFinished:
			sawTool = true
		case aipapi.EventResponseFinished:
			stop := "stop"
			if sawTool {
				stop = "tool_calls"
			}
			// An output-token-limit stop wins over tool_calls: the upstream may
			// have cut the turn off midway through tool arguments. A
			// content-filter refusal is surfaced verbatim.
			if openaiwire.IsOutputLimitStop(ev.ResponseStatus, ev.FinishReason) {
				stop = "length"
			} else if ev.FinishReason == "content_filter" {
				stop = "content_filter"
			}
			st.delta = wireDelta{}
			st.choices[0].Delta = &st.delta
			st.choices[0].FinishReason = &stop
			st.chunk.Usage = wireLegacyUsage(usageCol, exposeExt)
			if err := stream.FlushSSEDataJSON(w, fl, st.chunk); err != nil {
				return false, err
			}
			if _, err := io.WriteString(w, "data: [DONE]\n\n"); err != nil {
				return false, err
			}
			fl.Flush()
			return true, nil
		case aipapi.EventReasoningDelta:
			st.choices[0].FinishReason = nil
			st.delta = wireDelta{ReasoningContent: ev.Delta, Reasoning: ev.Delta}
			st.choices[0].Delta = &st.delta
			if err := stream.FlushSSEDataJSON(w, fl, st.chunk); err != nil {
				return false, err
			}
		default:
		}
		return false, nil
	}, func(cause error) error {
		out := execerr.ClassifyExecute(cause)
		_, message, errType, code := frontendpipe.MapOpenAIExecuteError(out)
		switch out.Status {
		case http.StatusForbidden:
			errType = "permission_error"
		case http.StatusTooManyRequests:
			if out.Kind != execerr.KindBillingDenied && out.Kind != execerr.KindLimitDenied {
				errType, code = "rate_limit_error", "rate_limit_exceeded"
			}
		}
		if err := stream.FlushSSEDataJSON(w, fl, map[string]any{"error": map[string]string{
			"message": message, "type": errType, "code": code,
		}}); err != nil {
			return err
		}
		if errors.Is(cause, leglifecycle.ErrOperatorTerminated) {
			return nil
		}
		if _, err := io.WriteString(w, "data: [DONE]\n\n"); err != nil {
			return err
		}
		fl.Flush()
		return nil
	})
}
