package openairesponses

import (
	"context"
	"fmt"
	"net/http"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func WriteNonStreamJSON(ctx context.Context, w http.ResponseWriter, call *aipapi.Call, es aipapi.EventStream, opts EncodeOptions) error {
	resp, err := buildWireResponse(ctx, call, es, opts)
	if err != nil {
		return err
	}
	opts.finishContinuation(ctx, &resp)
	sessionwire.WriteResponseCarriers(w, call)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	return jsoncodec.NewEncoder(w).Encode(resp)
}

func buildWireResponse(ctx context.Context, call *aipapi.Call, es aipapi.EventStream, opts EncodeOptions) (wireResponse, error) {
	model := ModelFromCall(call)
	if model == "" {
		model = "gpt-4o-mini"
	}
	opts = defaultEncodeOptions(opts)
	return buildWireResponseInternal(ctx, es, model, opts.ResponseID, opts.MessageID, opts.CreatedAt, opts.ExposeAipUsageExtensions, opts.namespaceTools)
}

func buildWireResponseInternal(ctx context.Context, es aipapi.EventStream, model, rid, mid string, ts int64, exposeExt bool, namespaceTools *namespaceToolMapping) (wireResponse, error) {
	order := &nonstreamOutputOrder{}
	tee := openaiwire.TeeTerminal(es)
	col, err := aipapi.Collect(ctx, &orderTeeStream{inner: tee, order: order})
	if err != nil {
		return wireResponse{}, err
	}
	if col.FinishReceived {
		frontendpipe.NotePrefixConsumption(ctx, tee.Status())
	}
	responsesExact := make([]aipapi.ReasoningPart, 0, len(col.ReasoningParts))
	for i := range col.ReasoningParts {
		if aipapi.NormalizeReasoningDialect(col.ReasoningParts[i].Dialect) == aipapi.ReasoningDialectOpenAIResponsesItemV1 {
			responsesExact = append(responsesExact, col.ReasoningParts[i])
		}
	}
	toolsByID := make(map[string]aipapi.ToolCallSummary, len(col.ToolCallOrder))
	for _, tc := range col.OrderedToolCalls() {
		toolsByID[tc.ID] = tc
	}
	out := make([]any, 0, len(order.markers))
	var messageCount, reasoningCount int
	for _, m := range order.markers {
		switch m.kind {
		case nonstreamOrderMessage:
			text := m.text.String()
			if text == "" && len(m.media) == 0 {
				continue
			}
			out = append(out, map[string]any{
				"type": "message", "id": outputRunID(mid, messageCount), "status": "completed",
				"role": "assistant", "content": wireMessageContentParts(text, m.media),
			})
			messageCount++
		case nonstreamOrderReasoning:
			if m.text.Len() == 0 || order.exactCount > 0 {
				continue
			}
			out = append(out, streamReasoningItem{
				Type: "reasoning", ID: outputRunID("rs_"+rid, reasoningCount), Status: "completed",
				Summary: []streamReasoningSummary{{Type: "summary_text", Text: m.text.String()}},
			})
			reasoningCount++
		case nonstreamOrderExactReasoning:
			if m.exactOrdinal >= len(responsesExact) {
				return wireResponse{}, fmt.Errorf("openairesponses: invalid reasoning item")
			}
			item, err := exactReasoningWireObject(&responsesExact[m.exactOrdinal])
			if err != nil {
				return wireResponse{}, err
			}
			out = append(out, item)
		case nonstreamOrderTool:
			if tc, ok := toolsByID[m.toolCallID]; ok {
				if !utf8.ValidString(tc.Arguments) {
					return wireResponse{}, fmt.Errorf("openairesponses: output argument text is not valid UTF-8")
				}
				if m.customItemID != "" {
					out = append(out, customToolCallWireObject(m.customItemID, tc.ID, tc.Name, tc.Arguments, "completed"))
				} else {
					out = append(out, functionCallWireObject(tc, namespaceTools))
				}
			}
		}
	}
	resp := wireResponse{
		ID:        rid,
		Object:    "response",
		CreatedAt: ts,
		Status:    "completed",
		Model:     model,
		Output:    out,
	}
	if tee.IsOutputLimitTerminal(col) {
		resp.Status = "incomplete"
		resp.IncompleteDetails = &wireIncomplete{Reason: "max_output_tokens"}
	} else if col.FinishReason == "content_filter" {
		resp.Status = "incomplete"
		resp.IncompleteDetails = &wireIncomplete{Reason: "content_filter"}
	}
	resp.Usage = wireResponsesUsage(col, exposeExt)
	return resp, nil
}

// functionCallWireObject emits one completed function_call item. A projected
// namespace member is restored to the client's original bare name plus its
// namespace; ordinary and unknown names pass through unchanged.
func functionCallWireObject(tc aipapi.ToolCallSummary, namespaceTools *namespaceToolMapping) map[string]any {
	name, namespace := restoreNamespaceToolName(namespaceTools, tc.Name)
	item := map[string]any{
		"type":      "function_call",
		"id":        fcItemID(tc.ID),
		"call_id":   tc.ID,
		"name":      name,
		"arguments": tc.Arguments,
		"status":    "completed",
	}
	if namespace != "" {
		item["namespace"] = namespace
	}
	return item
}
