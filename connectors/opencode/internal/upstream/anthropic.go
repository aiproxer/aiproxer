package upstream

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin/legacyview"
)

func openAnthropic(ctx context.Context, hc *http.Client, baseURL, apiKey string, call aipapi.Call, model string, logger *slog.Logger) (aipapi.ManagedEventStream, error) {
	body, err := anthropicRequestBody(call, model, logger)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if !strings.HasSuffix(endpoint, "/v1/messages") {
		endpoint += "/v1/messages"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	if sid := resolveSessionID(call); sid != "" {
		req.Header.Set(HeaderOpenCodeSession, sid)
	}
	if streaming(call) {
		req.Header.Set("Accept", "text/event-stream")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("opencode anthropic HTTP %d", resp.StatusCode)
	}
	if streaming(call) {
		return aipapi.CloseOnlyManagedStream{Stream: newAnthropicSSEStream(resp)}, nil
	}
	s, err := newAnthropicJSONStream(resp)
	if err != nil {
		return nil, err
	}
	return aipapi.CloseOnlyManagedStream{Stream: s}, nil
}

func anthropicRequestBody(call aipapi.Call, model string, logger *slog.Logger) ([]byte, error) {
	projection, err := textOnlyProjection(call, logger)
	if err != nil {
		return nil, err
	}
	messages := make([]map[string]any, 0, len(projection.turns))
	for _, turn := range projection.turns {
		messages = append(messages, map[string]any{"role": anthropicWireRole(turn.role), "content": turn.text})
	}
	payload := map[string]any{
		"model":      model,
		"max_tokens": 4096,
		"messages":   messages,
	}
	if projection.system != "" {
		payload["system"] = projection.system
	}
	if streaming(call) {
		payload["stream"] = true
	}
	return jsoncodec.Marshal(payload)
}

func anthropicWireRole(role aipapi.Role) string {
	if role == aipapi.RoleAssistant {
		return "assistant"
	}
	return "user"
}

func newAnthropicJSONStream(resp *http.Response) (aipapi.EventStream, error) {
	defer func() { _ = resp.Body.Close() }()
	raw, err := readNonStreamResponse(resp.Body)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := jsoncodec.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("opencode anthropic decode: %w", err)
	}
	var events []aipapi.Event
	for _, block := range payload.Content {
		if block.Type == "text" && block.Text != "" {
			events = append(events, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: block.Text})
		}
	}
	return newSliceStream(events), nil
}

func streaming(call aipapi.Call) bool {
	return call.Invocation.DeliveryMode == aipapi.DeliveryModeStreaming ||
		call.Invocation.TransportMode == aipapi.TransportModeStreaming
}

type textOnlyTurn struct {
	role aipapi.Role
	text string
}

type textOnlyProjectionResult struct {
	system string
	turns  []textOnlyTurn
}

// textOnlyProjection projects a call into the text turns both hand-written
// builders serialize. Instructions and system-role messages are preserved
// as the top-level system text; every other message keeps its canonical
// role and order (each builder coerces developer onto its user wire role).
// Blank messages carry no content and are omitted; a call with no usable
// turn fails explicitly below instead of fabricating one. Anything else
// the text-only wire cannot represent (media, tool definitions, cache
// carriers, non-text parts, unsupported roles) fails explicitly instead of being dropped or
// replaced with invented text. The degradations above (blank omission,
// system folding, developer coercion) are logged through logger when
// non-nil.
func textOnlyProjection(call aipapi.Call, logger *slog.Logger) (textOnlyProjectionResult, error) {
	// Reject media before materializing blobs: the walk reads only part
	// kinds, so an unsupported-media call fails without opening any blob.
	if err := aipapi.WalkCallContentParts(call, func(_ aipapi.Item, part aipapi.ContentPart) error {
		switch part.Kind {
		case aipapi.ContentPartImageRef, aipapi.ContentPartFileRef, aipapi.ContentPartVideoRef:
			return fmt.Errorf("opencode: unsupported canonical media content part %q; text-only route", part.Kind)
		}
		return nil
	}); err != nil {
		return textOnlyProjectionResult{}, err
	}
	if len(call.Tools) > 0 {
		return textOnlyProjectionResult{}, fmt.Errorf("opencode: tool definitions are not supported in text-only route")
	}
	// The legacy projection copies TextBlob handles through to Part.TextBlob
	// and these builders read inline Part.Text, so spill-backed text would
	// look empty. Materialize before projecting, as the Gemini protocol
	// adapter does.
	if aipapi.HasContentBlobs(call) {
		inline, err := aipapi.MaterializeBlobs(call)
		if err != nil {
			return textOnlyProjectionResult{}, fmt.Errorf("opencode: materialize content blobs: %w", err)
		}
		call = inline
	}
	warnDegradation := func(event string, role aipapi.Role) {
		if logger != nil {
			logger.Warn("opencode: "+event, "role", string(role))
		}
	}
	target := aipapi.LegacyProjectionTarget{ReplaySupport: aipapi.ReasoningReplaySupport{}}
	view, err := legacyview.ForCall("opencode", call, target)
	if err != nil {
		return textOnlyProjectionResult{}, err
	}
	for _, msg := range view.Instructions {
		for _, part := range msg.Parts {
			if part.Kind != aipapi.PartText {
				return textOnlyProjectionResult{}, fmt.Errorf("opencode: unsupported instruction part %q in text-only route", part.Kind)
			}
		}
	}
	var systemSegments []string
	if text := aipapi.JoinInstructionText(view.Instructions); text != "" {
		systemSegments = append(systemSegments, text)
	}
	var turns []textOnlyTurn
	for _, msg := range view.Messages {
		var b strings.Builder
		for _, part := range msg.Parts {
			if part.Kind != aipapi.PartText {
				return textOnlyProjectionResult{}, fmt.Errorf("opencode: unsupported content part %q in text-only route", part.Kind)
			}
			b.WriteString(part.Text)
		}
		text := b.String()
		switch msg.Role {
		case aipapi.RoleSystem:
			if strings.TrimSpace(text) != "" {
				systemSegments = append(systemSegments, text)
				warnDegradation("system message folded into top-level system text", msg.Role)
			} else {
				warnDegradation("omitted blank text message", msg.Role)
			}
		case aipapi.RoleUser, aipapi.RoleDeveloper, aipapi.RoleAssistant:
			if strings.TrimSpace(text) != "" {
				turns = append(turns, textOnlyTurn{role: msg.Role, text: text})
				if msg.Role == aipapi.RoleDeveloper {
					warnDegradation("developer message coerced to user wire role", msg.Role)
				}
			} else {
				warnDegradation("omitted blank text message", msg.Role)
			}
		default:
			return textOnlyProjectionResult{}, fmt.Errorf("opencode: unsupported message role %q in text-only route", msg.Role)
		}
	}
	if len(turns) == 0 {
		return textOnlyProjectionResult{}, fmt.Errorf("opencode: no text messages in call; instructions alone do not form a request")
	}
	return textOnlyProjectionResult{system: strings.Join(systemSegments, "\n\n"), turns: turns}, nil
}
