package acceptance_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// transcript is one doc-cited vendor response fixture: the upstream wire
// bytes replayed verbatim, plus the client request that drives them through
// the real stack. Expectations are hard-coded in the assertions below, never
// derived from the fixture, so a fixture edit cannot silently move the goal.
type transcript struct {
	ID                  string            `json:"id"`
	Doc                 string            `json:"doc"`
	Frontend            string            `json:"frontend"`
	BackendKind         string            `json:"backend_kind"`
	BackendBaseSuffix   string            `json:"backend_base_suffix"`
	BackendEnv          map[string]string `json:"backend_env,omitempty"`
	DiscoveryModel      string            `json:"discovery_model,omitempty"`
	ClientPath          string            `json:"client_path"`
	ClientBody          json.RawMessage   `json:"client_body"`
	ClientHeaders       map[string]string `json:"client_headers,omitempty"`
	UpstreamStatus      int               `json:"upstream_status"`
	UpstreamContentType string            `json:"upstream_content_type"`
	UpstreamBody        string            `json:"upstream_body"`
}

func loadTranscripts(t *testing.T) []transcript {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "testdata", "acceptance", "transcripts")
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("load transcripts from %s: %d files: %v", dir, len(files), err)
	}
	sort.Strings(files)
	var out []transcript
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var fx transcript
		if err := json.Unmarshal(raw, &fx); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if fx.ID == "" || fx.Frontend == "" || fx.BackendKind == "" || fx.UpstreamBody == "" {
			t.Fatalf("%s: id, frontend, backend_kind and upstream_body are required", file)
		}
		if !strings.Contains(fx.Doc, "http") {
			t.Fatalf("%s: doc citation must name the vendor documentation URL; got %q", file, fx.Doc)
		}
		out = append(out, fx)
	}
	return out
}

// TestAcceptance_ResponseTranscripts_VendorWireReplaysToClientTerminal proves
// each doc-cited vendor response transcript reaches its frontend as the
// documented client-visible outcome: observed terminal first, then content,
// tool arguments, reasoning, refusal, or error shape compared against
// hard-coded expectations.
func TestAcceptance_ResponseTranscripts_VendorWireReplaysToClientTerminal(t *testing.T) {
	for _, fx := range loadTranscripts(t) {
		t.Run(fx.ID, func(t *testing.T) {
			status, _, body, posts := runTranscript(t, fx)
			switch fx.ID {
			case "openai-chat-text-terminal":
				assertOpenAIChatTextTerminal(t, status, body)
			case "openai-chat-partial-tool-call":
				assertOpenAIChatToolCall(t, status, body)
			case "openai-chat-refusal":
				assertOpenAIChatRefusal(t, status, body)
			case "openai-chat-error-envelope":
				assertOpenAIErrorEnvelope(t, status, body)
			case "anthropic-thinking-terminal":
				assertAnthropicThinkingTerminal(t, status, body)
			case "openai-responses-text-terminal", "openresponses-text-terminal":
				assertResponsesTextTerminal(t, status, body)
			case "gemini-text-terminal":
				assertGeminiTextTerminal(t, status, body)
			default:
				t.Fatalf("no hard-coded expectations for transcript %q (doc: %s)", fx.ID, fx.Doc)
			}
			if posts != 1 {
				t.Fatalf("upstream received %d inference POSTs, want exactly 1 (no retries)", posts)
			}
		})
	}
}

func runTranscript(t *testing.T, fx transcript) (status int, header http.Header, body string, posts int) {
	t.Helper()
	replay := replayScript(fx.UpstreamStatus, fx.UpstreamContentType, fx.UpstreamBody)
	handler := func(w http.ResponseWriter, r *http.Request, reqBody []byte) {
		if fx.DiscoveryModel != "" && r.Method == http.MethodGet && r.URL.Path == "/v1beta/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"models":[{"name":"models/%s"}]}`, fx.DiscoveryModel)
			return
		}
		replay(w, r, reqBody)
	}
	up := newUpstream(t, handler)

	spec := hostSpec{
		Frontends:    []string{fx.Frontend},
		DefaultRoute: acceptanceRoute,
		MaxAttempts:  1,
		Env:          fx.BackendEnv,
	}
	backend := backendSpec{
		ID: acceptanceBackendID, Kind: fx.BackendKind, BaseURL: up.URL() + fx.BackendBaseSuffix,
		Canonical: acceptanceCanonical, Native: acceptanceNative,
	}
	if fx.BackendKind == "gemini" {
		backend.ConfigLines = []string{fmt.Sprintf("        base_url: %q", up.URL())}
	}
	spec.Backends = []backendSpec{backend}
	ah := startAcceptanceHost(t, spec)

	clientBody := strings.ReplaceAll(string(fx.ClientBody), "__ROUTE__", acceptanceRoute)
	status, header, body = ah.doClient(t, http.MethodPost, fx.ClientPath, clientBody, fx.ClientHeaders)
	for _, req := range up.Requests() {
		if req.Method == http.MethodPost {
			posts++
		}
	}
	return status, header, body, posts
}

func assertOpenAIChatTextTerminal(t *testing.T, status int, body string) {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", status, body)
	}
	frames := parseSSEPayloads(t, body)
	if len(frames) == 0 || frames[len(frames)-1].Data != "[DONE]" {
		t.Fatalf("no [DONE] terminal observed; body: %s", body)
	}
	chunks := decodeChatChunks(t, frames)
	var text strings.Builder
	finish := ""
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			text.WriteString(choice.Delta.Content)
			if choice.FinishReason != nil {
				finish = *choice.FinishReason
			}
		}
	}
	if text.String() != "Hello world" {
		t.Fatalf("joined text = %q, want %q", text.String(), "Hello world")
	}
	if finish != "stop" {
		t.Fatalf("finish_reason = %q, want stop", finish)
	}
}

func assertOpenAIChatToolCall(t *testing.T, status int, body string) {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", status, body)
	}
	frames := parseSSEPayloads(t, body)
	if len(frames) == 0 || frames[len(frames)-1].Data != "[DONE]" {
		t.Fatalf("no [DONE] terminal observed; body: %s", body)
	}
	chunks := decodeChatChunks(t, frames)
	var id, name, args, finish string
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			for _, call := range choice.Delta.ToolCalls {
				if call.ID != "" {
					id = call.ID
				}
				if call.Function.Name != "" {
					name = call.Function.Name
				}
				args += call.Function.Arguments
			}
			if choice.FinishReason != nil {
				finish = *choice.FinishReason
			}
		}
	}
	if id != "call_weather_1" || name != "get_weather" {
		t.Fatalf("reassembled tool call id=%q name=%q, want call_weather_1/get_weather", id, name)
	}
	if args != `{"location":"Paris"}` {
		t.Fatalf("reassembled arguments = %q, want the split fragments joined verbatim", args)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(args), &decoded); err != nil || decoded["location"] != "Paris" {
		t.Fatalf("arguments do not decode to location=Paris: %v %v", decoded, err)
	}
	if finish != "tool_calls" {
		t.Fatalf("finish_reason = %q, want tool_calls", finish)
	}
}

func assertOpenAIChatRefusal(t *testing.T, status int, body string) {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", status, body)
	}
	frames := parseSSEPayloads(t, body)
	if len(frames) == 0 || frames[len(frames)-1].Data != "[DONE]" {
		t.Fatalf("no [DONE] terminal observed; body: %s", body)
	}
	chunks := decodeChatChunks(t, frames)
	var refusal strings.Builder
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			refusal.WriteString(choice.Delta.Refusal)
		}
	}
	if refusal.String() != "I can't help with that." {
		t.Fatalf("joined refusal = %q, want %q; body: %s", refusal.String(), "I can't help with that.", body)
	}
}

// assertOpenAIErrorEnvelope pins the no-leakage error contract: an upstream
// provider error never crosses the client boundary verbatim. The frontend
// maps the untyped backend failure to a generic protocol-legal envelope, so
// neither the upstream status (429) nor its message/code reaches the client.
func assertOpenAIErrorEnvelope(t *testing.T, status int, body string) {
	t.Helper()
	if status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want the generic 500 internal-error mapping; body: %s", status, body)
	}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		t.Fatalf("decode client error envelope %q: %v", body, err)
	}
	if envelope.Error.Message != "internal error" || envelope.Error.Type != "api_error" {
		t.Fatalf("error message/type = %q/%q, want the generic internal-error envelope", envelope.Error.Message, envelope.Error.Type)
	}
	if strings.Contains(body, "Rate limit") || strings.Contains(body, "rate_limit") {
		t.Fatalf("client body leaks the upstream error detail: %s", body)
	}
}

func assertAnthropicThinkingTerminal(t *testing.T, status int, body string) {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", status, body)
	}
	frames := parseSSEPayloads(t, body)
	if len(frames) == 0 || frames[len(frames)-1].Event != "message_stop" {
		t.Fatalf("no message_stop terminal observed; frames: %+v", frames)
	}
	var thinking, text strings.Builder
	stopReason := ""
	for _, frame := range frames {
		var payload struct {
			Type  string `json:"type"`
			Delta struct {
				Type       string `json:"type"`
				Thinking   string `json:"thinking"`
				Text       string `json:"text"`
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(frame.Data), &payload); err != nil {
			t.Fatalf("decode Anthropic event %q: %v", frame.Data, err)
		}
		switch payload.Delta.Type {
		case "thinking_delta":
			thinking.WriteString(payload.Delta.Thinking)
		case "text_delta":
			text.WriteString(payload.Delta.Text)
		}
		if payload.Type == "message_delta" {
			stopReason = payload.Delta.StopReason
		}
	}
	if thinking.String() != "pondering aloud" {
		t.Fatalf("joined thinking = %q, want the reasoning block preserved verbatim; body: %s", thinking.String(), body)
	}
	if text.String() != "done" {
		t.Fatalf("joined text = %q, want %q", text.String(), "done")
	}
	if stopReason != "end_turn" {
		t.Fatalf("stop_reason = %q, want end_turn", stopReason)
	}
}

func assertResponsesTextTerminal(t *testing.T, status int, body string) {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", status, body)
	}
	frames := parseSSEPayloads(t, body)
	var text strings.Builder
	completed := false
	for _, frame := range frames {
		if frame.Data == "[DONE]" {
			// The shipped Responses encoder also terminates the SSE stream
			// with the chat [DONE] sentinel after response.completed.
			continue
		}
		var payload struct {
			Type     string `json:"type"`
			Delta    string `json:"delta"`
			Response struct {
				Status string `json:"status"`
				Usage  *struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
			} `json:"response"`
		}
		if err := json.Unmarshal([]byte(frame.Data), &payload); err != nil {
			t.Fatalf("decode Responses event %q: %v", frame.Data, err)
		}
		switch payload.Type {
		case "response.output_text.delta":
			text.WriteString(payload.Delta)
		case "response.completed":
			completed = true
			if payload.Response.Status != "completed" {
				t.Fatalf("response.completed status = %q, want completed", payload.Response.Status)
			}
			if payload.Response.Usage == nil || payload.Response.Usage.InputTokens != 11 || payload.Response.Usage.OutputTokens != 7 {
				t.Fatalf("response.completed usage = %+v, want input 11 output 7", payload.Response.Usage)
			}
		}
	}
	if !completed {
		t.Fatalf("no response.completed terminal observed; body: %s", body)
	}
	if text.String() != "Hello world" {
		t.Fatalf("joined output text = %q, want %q", text.String(), "Hello world")
	}
}

func assertGeminiTextTerminal(t *testing.T, status int, body string) {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", status, body)
	}
	frames := parseSSEPayloads(t, body)
	var text strings.Builder
	finish := ""
	usageSeen := false
	for _, frame := range frames {
		var chunk struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
				FinishReason string `json:"finishReason"`
			} `json:"candidates"`
			UsageMetadata *struct {
				PromptTokenCount     int `json:"promptTokenCount"`
				CandidatesTokenCount int `json:"candidatesTokenCount"`
			} `json:"usageMetadata"`
		}
		if err := json.Unmarshal([]byte(frame.Data), &chunk); err != nil {
			t.Fatalf("decode Gemini chunk %q: %v", frame.Data, err)
		}
		for _, candidate := range chunk.Candidates {
			for _, part := range candidate.Content.Parts {
				text.WriteString(part.Text)
			}
			if candidate.FinishReason != "" {
				finish = candidate.FinishReason
			}
		}
		if chunk.UsageMetadata != nil && chunk.UsageMetadata.PromptTokenCount == 11 && chunk.UsageMetadata.CandidatesTokenCount == 7 {
			usageSeen = true
		}
	}
	if text.String() != "Hello world" {
		t.Fatalf("joined text = %q, want %q; body: %s", text.String(), "Hello world", body)
	}
	if finish != "STOP" {
		t.Fatalf("finishReason = %q, want the STOP terminal", finish)
	}
	if !usageSeen {
		t.Fatalf("no chunk carried usageMetadata 11/7; body: %s", body)
	}
}
