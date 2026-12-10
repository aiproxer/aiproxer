package acp

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

const (
	acpUpdateMethod      = "session/update"
	acpSessionUpdatePlan = "plan"
	acpSessionUpdateMode = "current_mode_update"
	acpAgentMessageChunk = "agent_message_chunk"
	acpAgentThoughtChunk = "agent_thought_chunk"
	acpToolCall          = "tool_call"
	acpToolCallUpdate    = "tool_call_update"
)

// SessionUpdateMapperOptions controls how ACP session/update notifications map to aipapi events.
type SessionUpdateMapperOptions struct {
	// DisableAgentThought suppresses agent_thought_chunk → EventReasoningDelta.
	DisableAgentThought bool
	// DisablePlanReasoning emits plan/mode progress as EventWarning instead of EventReasoningDelta.
	DisablePlanReasoning bool
	ToolSink             ToolUpdateSink
	// RetainRPCError opts into structured terminal errors for local classification.
	// Raw provider messages/data are not retained. Default mapping is unchanged.
	RetainRPCError bool
	// SuppressContextOccupancyUsage drops usage_update notifications instead of
	// reporting their used counter as provider-billable total tokens. ACP
	// defines used/size as current context occupancy, not per-turn inference
	// usage; connectors that cannot prove request-level counters opt in here.
	SuppressContextOccupancyUsage bool
	// TerminalResultError rejects a correlated prompt result before emitting success.
	TerminalResultError   func(result map[string]any) error
	TerminalRPCError      func(*RPCError) error
	MapStopReason         bool
	SuppressTerminalUsage bool
}

func mergeMapperOptions(cfg Config) SessionUpdateMapperOptions {
	mapper := cfg.SessionUpdate
	if mapper.ToolSink == nil {
		mapper.ToolSink = newToolSummarySink(nil, true)
	}
	return mapper
}

func textFromACPContent(content map[string]any) string {
	if content == nil {
		return ""
	}
	if td, ok := content["textDelta"].(string); ok && strings.TrimSpace(td) != "" {
		return td
	}
	if typ, ok := content["type"].(string); ok && typ == "text" {
		if raw, ok := content["text"].(string); ok {
			return raw
		}
	}
	return ""
}

func mapSessionUpdateToEvents(ctx context.Context, o SessionUpdateMapperOptions, upd map[string]any) ([]aipapi.Event, error) {
	kind, ok := upd["sessionUpdate"].(string)
	if !ok || kind == "" {
		return nil, nil
	}
	var content map[string]any
	if c, ok := upd["content"].(map[string]any); ok {
		content = c
	}
	// When !ok (wrong JSON shape), textFromACPContent(nil) drops text — same as missing content.

	switch kind {
	case acpAgentMessageChunk:
		text := textFromACPContent(content)
		if text == "" {
			return nil, nil
		}
		return []aipapi.Event{{Kind: aipapi.EventTextDelta, Delta: text}}, nil

	case acpAgentThoughtChunk:
		if o.DisableAgentThought {
			return nil, nil
		}
		text := textFromACPContent(content)
		if text == "" {
			return nil, nil
		}
		return []aipapi.Event{{Kind: aipapi.EventReasoningDelta, Delta: text}}, nil

	case acpSessionUpdatePlan:
		line := planProgressLine(upd)
		if line == "" {
			return nil, nil
		}
		if !o.DisablePlanReasoning {
			return []aipapi.Event{{Kind: aipapi.EventReasoningDelta, Delta: line}}, nil
		}
		return []aipapi.Event{{Kind: aipapi.EventWarning, WarningCode: "acp_plan", WarningMessage: strings.TrimSpace(line)}}, nil

	case acpSessionUpdateMode:
		line := modeProgressLine(upd)
		if line == "" {
			return nil, nil
		}
		if !o.DisablePlanReasoning {
			return []aipapi.Event{{Kind: aipapi.EventReasoningDelta, Delta: line}}, nil
		}
		return []aipapi.Event{{Kind: aipapi.EventWarning, WarningCode: "acp_mode", WarningMessage: strings.TrimSpace(line)}}, nil

	case acpSessionUpdateUsage:
		if o.SuppressContextOccupancyUsage {
			return nil, nil
		}
		if ev, ok := mapUsageUpdateToEvent(upd); ok {
			return []aipapi.Event{ev}, nil
		}
		return nil, nil

	case acpToolCall, acpToolCallUpdate:
		if o.ToolSink != nil {
			return o.ToolSink.HandleToolUpdate(ctx, kind, upd)
		}
		return []aipapi.Event{{
			Kind:           aipapi.EventWarning,
			WarningCode:    "acp_tool_unmapped",
			WarningMessage: "ACP tool update received; configure ToolUpdateSink for full handling",
		}}, nil
	default:
		return nil, nil
	}
}

func planProgressLine(upd map[string]any) string {
	if t, ok := upd["title"].(string); ok && strings.TrimSpace(t) != "" {
		return "[plan] " + strings.TrimSpace(t) + "\n"
	}
	return "[plan]\n"
}

func modeProgressLine(upd map[string]any) string {
	var mode string
	if m, ok := upd["modeId"].(string); ok {
		mode = m
	}
	if mode == "" {
		if m, ok := upd["mode"].(string); ok {
			mode = m
		}
	}
	if strings.TrimSpace(mode) != "" {
		return "[mode] " + strings.TrimSpace(mode) + "\n"
	}
	return "[mode]\n"
}

// decodeProbeLine unmarshals one JSON value into a map. UseNumber is set so JSON numbers stay
// [json.Number] and very large integer "id" values (beyond float53 precision) match [jsonRPCIDEqual]
// against int64 prompt ids.
func decodeProbeLine(line string) (map[string]any, error) {
	dec := jsoncodec.NewDecoder(strings.NewReader(line))
	dec.UseNumber()
	var probe map[string]any
	if err := dec.Decode(&probe); err != nil {
		return nil, fmt.Errorf("acp: decode probe line: %w", err)
	}
	return probe, nil
}

// jsonRPCIDEqual reports whether a JSON-RPC "id" (from encoding/json) matches want.
// It supports [json.Number] (preferred), string, and exact float64 integers; arbitrary float64
// fractional values are rejected.
func jsonRPCIDEqual(id any, want int64) bool {
	if id == nil {
		return false
	}
	wantStr := strconv.FormatInt(want, 10)
	switch v := id.(type) {
	case jsoncodec.Number:
		if strings.TrimSpace(v.String()) == wantStr {
			return true
		}
		n, err := v.Int64()
		return err == nil && n == want
	case string:
		s := strings.TrimSpace(v)
		if s == wantStr {
			return true
		}
		n, err := strconv.ParseInt(s, 10, 64)
		return err == nil && n == want
	case float64:
		// Only exact integers; large values that rounded in float64 will not match wrong want.
		n := int64(v)
		if float64(n) != v {
			return false
		}
		return n == want
	default:
		return false
	}
}

func formatACPError(errObj map[string]any) string {
	message := "unknown error"
	if raw, ok := errObj["message"].(string); ok && strings.TrimSpace(raw) != "" {
		message = strings.TrimSpace(raw)
	}

	var detail string
	switch data := errObj["data"].(type) {
	case string:
		detail = strings.TrimSpace(data)
	case map[string]any:
		for _, key := range []string{"error", "message", "details"} {
			if raw, ok := data[key].(string); ok && strings.TrimSpace(raw) != "" {
				detail = strings.TrimSpace(raw)
				break
			}
		}
	}
	if detail != "" && !strings.Contains(strings.ToLower(message), strings.ToLower(detail)) {
		return message + ": " + detail
	}
	return message
}

// parseNDJSONLine maps one NDJSON line to aipapi events (session/update, terminal prompt result, errors).
func parseNDJSONLine(ctx context.Context, o SessionUpdateMapperOptions, line string, promptRPCID int64) ([]aipapi.Event, error) {
	probe, err := decodeProbeLine(line)
	if err != nil {
		return nil, err
	}

	if errObj, ok := probe["error"].(map[string]any); ok && probe["method"] == nil {
		if o.TerminalRPCError != nil && !jsonRPCIDEqual(probe["id"], promptRPCID) {
			return nil, nil
		}
		if o.RetainRPCError || o.TerminalRPCError != nil {
			var response struct {
				Error *rpcErrorBody `json:"error"`
			}
			if err := jsoncodec.Unmarshal([]byte(line), &response); err != nil {
				return nil, err
			}
			rpc := &RPCError{Method: "session/prompt", Code: int64(response.Error.Code), ErrorKind: errorKindFromBody(response.Error)}
			if o.TerminalRPCError != nil {
				return nil, o.TerminalRPCError(rpc)
			}
			return nil, rpc
		}
		return []aipapi.Event{
			{Kind: aipapi.EventError, ErrorMessage: formatACPError(errObj)},
			{Kind: aipapi.EventResponseFinished},
		}, nil
	}

	if method, ok := probe["method"].(string); ok && method == acpUpdateMethod {
		params, ok := probe["params"].(map[string]any)
		if !ok || params == nil {
			return nil, nil
		}
		upd, ok := params["update"].(map[string]any)
		if !ok || upd == nil {
			return nil, nil
		}
		return mapSessionUpdateToEvents(ctx, o, upd)
	}

	// Agent push notifications (no id) outside session/update: identity
	// pushes surface as redacted warnings; anything else stays dropped.
	if method, ok := probe["method"].(string); ok && method == acpAuthStatusMethod {
		params, _ := probe["params"].(map[string]any)
		if ev, ok := mapAuthStatusToEvent(params); ok {
			return []aipapi.Event{ev}, nil
		}
		return nil, nil
	}

	idVal, hasID := probe["id"]
	if !hasID || idVal == nil {
		return nil, nil
	}
	if !jsonRPCIDEqual(idVal, promptRPCID) {
		return nil, nil
	}

	if errObj, ok := probe["error"].(map[string]any); ok {
		return []aipapi.Event{
			{Kind: aipapi.EventError, ErrorMessage: formatACPError(errObj)},
			{Kind: aipapi.EventResponseFinished},
		}, nil
	}

	if result, ok := probe["result"].(map[string]any); ok {
		if o.TerminalResultError != nil {
			if err := o.TerminalResultError(result); err != nil {
				return nil, err
			}
		}
		finish := aipapi.Event{Kind: aipapi.EventResponseFinished}
		if o.MapStopReason {
			finish.FinishReason = canonicalStopReason(result)
		}
		if !o.SuppressTerminalUsage {
			if usage, ok := mapPromptResultUsage(result); ok {
				return []aipapi.Event{usage, finish}, nil
			}
		}
		return []aipapi.Event{finish}, nil
	}

	return nil, nil
}

// canonicalStopReason maps the ACP terminal stopReason onto the canonical
// finish taxonomy. Unknown reasons pass through trimmed so vendor detail is
// never silently discarded; an absent reason stays empty and leaves the
// existing frontend inference unchanged.
func canonicalStopReason(result map[string]any) string {
	raw, _ := result["stopReason"].(string)
	switch reason := strings.ToLower(strings.TrimSpace(raw)); reason {
	case "":
		return ""
	case "end_turn":
		return "stop"
	case "max_tokens", "max_turn_requests":
		return "length"
	case "refusal":
		return "content_filter"
	case "cancelled":
		return "cancelled"
	default:
		return strings.TrimSpace(raw)
	}
}
