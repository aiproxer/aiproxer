package gemini

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// gemStreamWireScratch holds reusable wire buffers for WriteStreamSSE.
// It must not escape the WriteStreamSSE call stack; FlushSSEDataJSON returns before any other use.
type gemStreamWireScratch struct {
	frame     gemCandStreamWire
	cands     [1]gemCandItem
	textParts [1]gemCandPart
	toolParts [1]gemCandPart
	fc        gemFuncCallWire
}

func (s *gemStreamWireScratch) initFrame() {
	s.frame.Candidates = s.cands[:]
	s.cands[0].Content.Role = "model"
}

// flushFinish emits the terminal candidate carrying only the finish reason.
func (s *gemStreamWireScratch) flushFinish(w io.Writer, fl http.Flusher, reason string) error {
	s.cands[0].Content.Parts = s.textParts[:0]
	s.cands[0].FinishReason = reason
	return stream.FlushSSEDataJSON(w, fl, &s.frame)
}

// geminiFinishReason maps a canonical terminal onto the Gemini finishReason
// vocabulary: MAX_TOKENS for an output-token-limit truncation, SAFETY for a
// refusal, STOP otherwise.
func geminiFinishReason(status, reason string) string {
	if openaiwire.IsOutputLimitStop(status, reason) {
		return "MAX_TOKENS"
	}
	if reason == "content_filter" {
		return "SAFETY"
	}
	return "STOP"
}

func (s *gemStreamWireScratch) flushTextDelta(w io.Writer, fl http.Flusher, delta string) error {
	s.textParts[0].Text = delta
	s.textParts[0].Thought = false
	s.textParts[0].ThoughtSignature = ""
	s.textParts[0].FunctionCall = nil
	s.textParts[0].FileData = nil
	s.textParts[0].InlineData = nil
	s.cands[0].Content.Parts = s.textParts[:1]
	return stream.FlushSSEDataJSON(w, fl, &s.frame)
}

func (s *gemStreamWireScratch) flushThoughtDelta(w io.Writer, fl http.Flusher, delta string) error {
	s.textParts[0].Text = delta
	s.textParts[0].Thought = true
	s.textParts[0].ThoughtSignature = ""
	s.textParts[0].FunctionCall = nil
	s.textParts[0].FileData = nil
	s.textParts[0].InlineData = nil
	s.cands[0].Content.Parts = s.textParts[:1]
	return stream.FlushSSEDataJSON(w, fl, &s.frame)
}

func (s *gemStreamWireScratch) flushThoughtPart(w io.Writer, fl http.Flusher, text, signature string) error {
	s.textParts[0].Text = text
	s.textParts[0].Thought = true
	s.textParts[0].ThoughtSignature = signature
	s.textParts[0].FunctionCall = nil
	s.textParts[0].FileData = nil
	s.textParts[0].InlineData = nil
	s.cands[0].Content.Parts = s.textParts[:1]
	return stream.FlushSSEDataJSON(w, fl, &s.frame)
}

// geminiWireSignature extracts the wire base64 thoughtSignature from a
// gemini.thought.v1 reasoning part's Opaque carrier (a JSON string),
// falling back to the Signature carrier.
func geminiWireSignature(rp *aipapi.ReasoningPart) (string, error) {
	if rp == nil {
		return "", nil
	}
	if len(rp.Opaque) > 0 {
		var s string
		if err := jsoncodec.Unmarshal(rp.Opaque, &s); err != nil {
			return "", fmt.Errorf("gemini: reasoning thought signature carrier: %w", err)
		}
		if s != "" {
			if err := validateGeminiWireSignature(s); err != nil {
				return "", err
			}
			return s, nil
		}
	}
	if err := validateGeminiWireSignature(rp.Signature); err != nil {
		return "", err
	}
	return rp.Signature, nil
}

// validateGeminiWireSignature mirrors the backend encoder's carrier rule:
// FE encode never emits non-base64 signature material verbatim.
func validateGeminiWireSignature(s string) error {
	if s == "" {
		return nil
	}
	if _, err := base64.StdEncoding.DecodeString(s); err != nil {
		return fmt.Errorf("gemini: reasoning thought signature carrier: %w", err)
	}
	return nil
}

func (s *gemStreamWireScratch) flushToolCall(w io.Writer, fl http.Flusher, id, name, argsStr, sig string) error {
	s.fc.ID = id
	s.fc.Name = name
	s.fc.Args = openaiwire.ToolArgsRawJSON(argsStr)
	s.toolParts[0].Text = ""
	s.toolParts[0].Thought = false
	s.toolParts[0].ThoughtSignature = sig
	s.toolParts[0].FunctionCall = &s.fc
	s.toolParts[0].FileData = nil
	s.cands[0].Content.Parts = s.toolParts[:1]
	return stream.FlushSSEDataJSON(w, fl, &s.frame)
}

func (s *gemStreamWireScratch) flushFileDataURI(w io.Writer, fl http.Flusher, uri, mime, signature string) error {
	if mime == "" {
		mime = "application/octet-stream"
	}
	s.textParts[0].Text = ""
	s.textParts[0].Thought = false
	s.textParts[0].ThoughtSignature = signature
	s.textParts[0].FunctionCall = nil
	if inlineMime, data, ok := aipapi.StripDataURLBase64(uri); ok {
		if inlineMime != "" {
			mime = inlineMime
		}
		s.textParts[0].FileData = nil
		s.textParts[0].InlineData = &gemInlineDataWire{MIMEType: mime, Data: data}
	} else {
		s.textParts[0].InlineData = nil
		s.textParts[0].FileData = &gemFileDataWire{MIMEType: mime, FileURI: uri}
	}
	s.cands[0].Content.Parts = s.textParts[:1]
	return stream.FlushSSEDataJSON(w, fl, &s.frame)
}

// EncodeOptions controls optional encoding tweaks.
type EncodeOptions struct {
	ExposeAipUsageExtensions bool
}

// gemCandStreamWire matches the streaming generateContent SSE JSON shape.
type gemCandStreamWire struct {
	Candidates []gemCandItem `json:"candidates"`
}

type gemCandItem struct {
	Content gemCandContent `json:"content"`
	// FinishReason is set on the final candidate only. Gemini reports it as an
	// enum lexeme; "STOP" for a clean turn and "MAX_TOKENS" for a truncation.
	FinishReason string `json:"finishReason,omitempty"`
}

type gemCandContent struct {
	Role  string        `json:"role"`
	Parts []gemCandPart `json:"parts"`
}

type gemFileDataWire struct {
	MIMEType string `json:"mimeType"`
	FileURI  string `json:"fileUri"`
}

type gemCandPart struct {
	Text             string             `json:"text,omitempty"`
	Thought          bool               `json:"thought,omitempty"`
	ThoughtSignature string             `json:"thoughtSignature,omitempty"`
	FunctionCall     *gemFuncCallWire   `json:"functionCall,omitempty"`
	FileData         *gemFileDataWire   `json:"fileData,omitempty"`
	InlineData       *gemInlineDataWire `json:"inlineData,omitempty"`
}

type gemInlineDataWire struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

// MarshalJSON emits "text":"" on signature-only thought parts: stock
// SDK/vendor signature-only parts carry the empty text field (genai
// keepEmptyTextOnThoughtSignaturePart restores it because the API may
// reject a signature-only Part with no data field), and omitempty would
// drop it here.
func (p gemCandPart) MarshalJSON() ([]byte, error) {
	type wirePart struct {
		Text             *string            `json:"text,omitempty"`
		Thought          bool               `json:"thought,omitempty"`
		ThoughtSignature string             `json:"thoughtSignature,omitempty"`
		FunctionCall     *gemFuncCallWire   `json:"functionCall,omitempty"`
		FileData         *gemFileDataWire   `json:"fileData,omitempty"`
		InlineData       *gemInlineDataWire `json:"inlineData,omitempty"`
	}
	w := wirePart{
		Thought:          p.Thought,
		ThoughtSignature: p.ThoughtSignature,
		FunctionCall:     p.FunctionCall,
		FileData:         p.FileData,
		InlineData:       p.InlineData,
	}
	if p.Text != "" || (p.Thought && p.ThoughtSignature != "") {
		text := p.Text
		w.Text = &text
	}
	return jsoncodec.Marshal(w)
}

type gemFuncCallWire struct {
	ID   string               `json:"id,omitempty"`
	Name string               `json:"name"`
	Args jsoncodec.RawMessage `json:"args"`
}

type gemUsageStreamWire struct {
	UsageMetadata gemUsageMeta `json:"usageMetadata"`
}

type gemUsageMeta struct {
	PromptTokenCount        int    `json:"promptTokenCount"`
	CandidatesTokenCount    int    `json:"candidatesTokenCount"`
	TotalTokenCount         int    `json:"totalTokenCount"`
	CachedContentTokenCount int    `json:"cachedContentTokenCount,omitempty"`
	CostNanoUnits           int64  `json:"xAipCostNanoUnits,omitempty"`
	Currency                string `json:"xAipCurrency,omitempty"`
	CostSource              string `json:"xAipCostSource,omitempty"`
	UncachedTokens          int    `json:"xAipUncachedTokens,omitempty"`
	CacheWriteTokens        int    `json:"xAipCacheWriteTokens,omitempty"`
}

type gemNonStreamWire struct {
	Candidates    []gemCandItem `json:"candidates"`
	UsageMetadata *gemUsageMeta `json:"usageMetadata,omitempty"`
}

func gemUsageMetaFromCollect(col aipapi.Collected, exposeAipExtensions bool) *gemUsageMeta {
	if col.InputTokens == 0 && col.OutputTokens == 0 && col.CacheReadTokens == 0 && col.CacheWriteTokens == 0 && col.TotalTokens == 0 && (!exposeAipExtensions || col.CostNanoUnits == 0) {
		return nil
	}
	// The Gemini prompt count contains the cached prompt subset, so a producer
	// that reports cache reads outside its input counter is translated here.
	// Gemini carries the provider's own total: a reported total is preserved
	// when it does not fall below the translated prompt plus the candidate
	// count, and that floor is reported otherwise. The Gemini usage metadata
	// defines the total as the prompt plus the candidates plus the thoughts
	// plus the tool-use prompt tokens, so a total below the prompt would be a
	// protocol-invalid payload. A larger provider total keeps its separately
	// represented reasoning tokens, and the OpenAI total equality rule is not
	// imported here.
	promptTokenCount := col.InclusiveInputTokens()
	totalTokenCount := col.TotalTokens
	if floor := promptTokenCount + col.OutputTokens; totalTokenCount < floor {
		totalTokenCount = floor
	}
	meta := &gemUsageMeta{
		PromptTokenCount:     promptTokenCount,
		CandidatesTokenCount: col.OutputTokens,
		TotalTokenCount:      totalTokenCount,
	}
	if col.CacheReadTokens > 0 {
		meta.CachedContentTokenCount = col.CacheReadTokens
	}
	if exposeAipExtensions {
		meta.CostNanoUnits = col.CostNanoUnits
		meta.Currency = col.Currency
		meta.CostSource = col.CostSource
		if uncached := col.UncachedInputTokens(); uncached > 0 {
			meta.UncachedTokens = uncached
		}
		if col.CacheWriteTokens > 0 {
			meta.CacheWriteTokens = col.CacheWriteTokens
		}
	}
	return meta
}

func buildGenerateContentWire(col aipapi.Collected) (gemCandStreamWire, error) {
	text := col.Text.String()
	tools := col.OrderedToolCalls()
	parts := make([]gemCandPart, 0, len(tools)+1+len(col.AssistantMedia)+len(col.ReasoningParts))
	// Exact Gemini reasoning parts precede visible content; the collector
	// retains no finer placement relative to text/tool parts. Foreign
	// dialects are not Gemini thought parts and are never emitted.
	// Streamed thought-summary deltas carry no exact part of their own:
	// emit them as a thought part unless an exact part already carries
	// thought text (mirrors streaming delta chunks).
	hasExactThoughtText := false
	for i := range col.ReasoningParts {
		rp := &col.ReasoningParts[i]
		if rp.Text != "" && aipapi.NormalizeReasoningDialect(rp.Dialect) == aipapi.ReasoningDialectGeminiThoughtV1 {
			hasExactThoughtText = true
			break
		}
	}
	if delta := col.Reasoning.String(); delta != "" && !hasExactThoughtText {
		parts = append(parts, gemCandPart{Text: delta, Thought: true})
	}
	for i := range col.ReasoningParts {
		rp := &col.ReasoningParts[i]
		if aipapi.NormalizeReasoningDialect(rp.Dialect) != aipapi.ReasoningDialectGeminiThoughtV1 {
			continue
		}
		sig, err := geminiWireSignature(rp)
		if err != nil {
			return gemCandStreamWire{}, err
		}
		parts = append(parts, gemCandPart{Text: rp.Text, Thought: true, ThoughtSignature: sig})
	}
	if text != "" {
		parts = append(parts, gemCandPart{Text: text})
	}
	for _, tc := range tools {
		parts = append(parts, gemCandPart{
			FunctionCall: &gemFuncCallWire{ID: tc.ID, Name: tc.Name, Args: openaiwire.ToolArgsRawJSON(tc.Arguments)},
		})
	}
	for _, p := range col.AssistantMedia {
		switch p.Kind {
		case aipapi.PartImageRef, aipapi.PartFileRef:
			ref := p.ImageRef
			mime := p.ImageMIME
			if p.Kind == aipapi.PartFileRef {
				ref = p.FileRef
				mime = p.FileMIME
			}
			if mime == "" {
				mime = "application/octet-stream"
			}
			if inlineMime, data, ok := aipapi.StripDataURLBase64(ref); ok {
				if inlineMime != "" {
					mime = inlineMime
				}
				parts = append(parts, gemCandPart{InlineData: &gemInlineDataWire{MIMEType: mime, Data: data}})
			} else {
				parts = append(parts, gemCandPart{FileData: &gemFileDataWire{MIMEType: mime, FileURI: ref}})
			}
		}
	}
	parts = attachBufferedGeminiThoughtSignatures(parts)
	if len(parts) == 0 {
		parts = append(parts, gemCandPart{Text: ""})
	}
	return gemCandStreamWire{
		Candidates: []gemCandItem{{
			Content: gemCandContent{Role: "model", Parts: parts},
		}},
	}, nil
}

// geminiAttachTarget reports whether a buffered signature may ride the
// immediately following part: a functionCall part, a media part, or a
// visible text part (the vendor {text|fileData, thoughtSignature} shapes;
// text attachment also keeps a trailing signature-only part from being
// reordered ahead of the text it followed in non-stream assembly, where
// the collector retains no finer placement). When the assembled turn
// contains a functionCall, only the functionCall is a target: the
// thinking contract requires the signature on the FC, and collector
// placement loss would otherwise misattach it to intervening text.
// Parts already carrying a signature are never targets.
func geminiAttachTarget(next gemCandPart, hasFC bool) bool {
	if next.ThoughtSignature != "" {
		return false
	}
	if next.FunctionCall != nil {
		return true
	}
	if hasFC {
		return false
	}
	if next.FileData != nil || next.InlineData != nil {
		return true
	}
	return next.Text != "" && !next.Thought
}

// attachBufferedGeminiThoughtSignatures mirrors the backend's
// immediate-neighbor attachment rule on the emitted wire parts: a
// signature-only thought part directly before an attachable part (see
// geminiAttachTarget) moves its signature onto that part (never merging,
// never overwriting a signature already present). Any other
// signature-only thought part stays a standalone thought part.
func attachBufferedGeminiThoughtSignatures(parts []gemCandPart) []gemCandPart {
	hasFC := false
	hasSigOnly := false
	for _, p := range parts {
		if p.FunctionCall != nil {
			hasFC = true
		}
		if isSigOnlyGeminiPart(p) {
			hasSigOnly = true
		}
	}
	if !hasSigOnly {
		return parts
	}
	out := make([]gemCandPart, 0, len(parts))
	pendingSig := ""
	flushPending := func() {
		if pendingSig != "" {
			out = append(out, gemCandPart{Thought: true, ThoughtSignature: pendingSig})
			pendingSig = ""
		}
	}
	for _, p := range parts {
		switch {
		case isSigOnlyGeminiPart(p):
			flushPending()
			pendingSig = p.ThoughtSignature
		case pendingSig != "" && geminiAttachTarget(p, hasFC):
			p.ThoughtSignature = pendingSig
			pendingSig = ""
			out = append(out, p)
		case pendingSig != "" && hasFC && p.Text != "" && !p.Thought && p.FunctionCall == nil && p.FileData == nil:
			// Text passes through while the buffered signature awaits
			// the functionCall it must ride.
			out = append(out, p)
		default:
			flushPending()
			out = append(out, p)
		}
	}
	flushPending()
	return out
}

func isSigOnlyGeminiPart(p gemCandPart) bool {
	return p.Thought && p.Text == "" && p.ThoughtSignature != "" && p.FunctionCall == nil && p.FileData == nil
}

// WriteNonStreamJSON encodes a completed canonical stream as a generateContent JSON body.
func WriteNonStreamJSON(ctx context.Context, w http.ResponseWriter, call *aipapi.Call, es aipapi.EventStream, opts EncodeOptions) error {
	tee := openaiwire.TeeTerminal(es)
	col, err := aipapi.Collect(ctx, tee)
	if err != nil {
		return err
	}
	cands, err := buildGenerateContentWire(col)
	if err != nil {
		return err
	}
	if len(cands.Candidates) > 0 {
		cands.Candidates[0].FinishReason = geminiFinishReason(tee.Status(), col.FinishReason)
	}
	resp := gemNonStreamWire{
		Candidates:    cands.Candidates,
		UsageMetadata: gemUsageMetaFromCollect(col, opts.ExposeAipUsageExtensions),
	}
	sessionwire.WriteResponseCarriers(w, call)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	return jsoncodec.NewEncoder(w).Encode(resp)
}

// WriteStreamSSE emits Gemini stream chunks incrementally from the canonical stream.
func WriteStreamSSE(ctx context.Context, w http.ResponseWriter, call *aipapi.Call, es aipapi.EventStream, opts EncodeOptions) error {
	// frontendpipe's canonical path hands the encoder stream ownership and never
	// closes the stream itself, so every pre-pump return must close it. PumpSSE
	// owns the close once it is called.
	closeBeforePump := true
	defer func() {
		if closeBeforePump && es != nil {
			_ = es.Close() // Preserve the initial framing/write failure.
		}
	}()

	sessionwire.WriteResponseCarriers(w, call)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	fl, ok := w.(http.Flusher)
	if !ok {
		return fmt.Errorf("gemini: ResponseWriter is not a Flusher")
	}
	fl.Flush()

	var usageCol aipapi.Collected
	toolArgs := make(map[string]*strings.Builder)
	toolNames := make(map[string]string)

	var scratch gemStreamWireScratch
	scratch.initFrame()

	// pendingSig buffers a signature-only exact reasoning part: mirroring
	// the backend's immediate-neighbor rule, the signature attaches to the
	// following functionCall or media part when one is emitted next
	// (tool-call assembly events in between emit no parts). Any other
	// emitted part flushes it first as a standalone thought part.
	var pendingSig string
	flushPendingSig := func() error {
		if pendingSig == "" {
			return nil
		}
		sig := pendingSig
		pendingSig = ""
		return scratch.flushThoughtPart(w, fl, "", sig)
	}

	closeBeforePump = false
	return frontendpipe.PumpSSEWithFailure(ctx, w, es, fmt.Errorf("gemini: stream ended without response_finished"), func(ev aipapi.Event) (bool, error) {
		switch ev.Kind {
		case aipapi.EventTextDelta:
			if err := flushPendingSig(); err != nil {
				return false, err
			}
			if err := scratch.flushTextDelta(w, fl, ev.Delta); err != nil {
				return false, err
			}
		case aipapi.EventAssistantImageRef, aipapi.EventAssistantFileRef:
			mime := ev.AssistantMIME
			if mime == "" {
				mime = "application/octet-stream"
			}
			sig := pendingSig
			pendingSig = ""
			if err := scratch.flushFileDataURI(w, fl, ev.AssistantRef, mime, sig); err != nil {
				return false, err
			}
		case aipapi.EventToolCallStarted:
			if ev.ToolCallID != "" && ev.ToolName != "" {
				toolNames[ev.ToolCallID] = ev.ToolName
			}
		case aipapi.EventToolCallArgsDelta:
			if ev.ToolCallID == "" {
				return false, nil
			}
			b := toolArgs[ev.ToolCallID]
			if b == nil {
				b = new(strings.Builder)
				toolArgs[ev.ToolCallID] = b
			}
			b.WriteString(ev.Delta)
		case aipapi.EventToolCallFinished:
			if ev.ToolCallID == "" {
				return false, nil
			}
			name := toolNames[ev.ToolCallID]
			argsStr := ""
			if b := toolArgs[ev.ToolCallID]; b != nil {
				argsStr = b.String()
			}
			sig := pendingSig
			pendingSig = ""
			if err := scratch.flushToolCall(w, fl, ev.ToolCallID, name, argsStr, sig); err != nil {
				return false, err
			}
		case aipapi.EventUsageDelta:
			usageCol.AccumulateUsage(ev)
		case aipapi.EventResponseFinished:
			if err := flushPendingSig(); err != nil {
				return false, err
			}
			if err := scratch.flushFinish(w, fl, geminiFinishReason(ev.ResponseStatus, ev.FinishReason)); err != nil {
				return false, err
			}
			if meta := gemUsageMetaFromCollect(usageCol, opts.ExposeAipUsageExtensions); meta != nil {
				var u gemUsageStreamWire
				u.UsageMetadata = *meta
				if err := stream.FlushSSEDataJSON(w, fl, u); err != nil {
					return false, err
				}
			}
			return true, nil
		case aipapi.EventResponseStarted, aipapi.EventMessageStarted:
		case aipapi.EventReasoningDelta:
			if err := flushPendingSig(); err != nil {
				return false, err
			}
			if err := scratch.flushThoughtDelta(w, fl, ev.Delta); err != nil {
				return false, err
			}
		case aipapi.EventReasoningPart:
			if ev.Reasoning != nil && aipapi.NormalizeReasoningDialect(ev.Reasoning.Dialect) == aipapi.ReasoningDialectGeminiThoughtV1 {
				sig, err := geminiWireSignature(ev.Reasoning)
				if err != nil {
					return false, err
				}
				if ev.Reasoning.Text == "" && sig != "" {
					if err := flushPendingSig(); err != nil {
						return false, err
					}
					pendingSig = sig
				} else {
					if err := flushPendingSig(); err != nil {
						return false, err
					}
					if err := scratch.flushThoughtPart(w, fl, ev.Reasoning.Text, sig); err != nil {
						return false, err
					}
				}
			}
		default:
		}
		return false, nil
	}, func(err error) error {
		return stream.FlushSSEDataJSON(w, fl, executeAPIError(execerr.ClassifyExecute(err)))
	})
}
