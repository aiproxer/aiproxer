package acceptance_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

const (
	acceptanceBackendID    = "wire"
	acceptanceCanonical    = "acc/chat"
	acceptanceNative       = "acc-native"
	acceptanceRoute        = acceptanceBackendID + ":" + acceptanceCanonical
	acceptanceUserText     = "Say hello in a few words."
	acceptanceChatPath     = "/v1/chat/completions"
	kindOpenAILegacyCompat = "custom-openai-legacy-compatible"
)

func chatRequestBody(model string, stream bool) string {
	raw, err := json.Marshal(map[string]any{
		"model":    model,
		"stream":   stream,
		"messages": []map[string]any{{"role": "user", "content": acceptanceUserText}},
	})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func singleBackendHost(t *testing.T, frontend, kind, baseURL, defaultRoute string, maxAttempts int) *acceptanceHost {
	t.Helper()
	return startAcceptanceHost(t, hostSpec{
		Frontends:    []string{frontend},
		DefaultRoute: defaultRoute,
		MaxAttempts:  maxAttempts,
		Backends: []backendSpec{{
			ID: acceptanceBackendID, Kind: kind, BaseURL: baseURL,
			Canonical: acceptanceCanonical, Native: acceptanceNative,
		}},
	})
}

// TestAcceptance_Routing_UnqualifiedModel_UsesAdvertisedDefaultRoute proves a
// client that names no route is served by the backend and native model the
// operator read model advertises as the default route.
func TestAcceptance_Routing_UnqualifiedModel_UsesAdvertisedDefaultRoute(t *testing.T) {
	up := newUpstream(t, openAIChatScript(acceptanceNative, "ok", 1, 1))
	ah := singleBackendHost(t, "openai-legacy", kindOpenAILegacyCompat, up.URL()+"/v1", acceptanceRoute, 1)

	snap, err := runtimebundle.InspectRoutes(t.Context(), runtimebundle.InspectInput{
		ConfigPath: ah.configPath,
		Mandatory:  aipsdk.StandardDistributionRequirements(),
	})
	if err != nil {
		t.Fatalf("InspectRoutes: %v", err)
	}
	if snap.EffectiveDefaultRoute != acceptanceRoute {
		t.Fatalf("advertised default route = %q, want %q", snap.EffectiveDefaultRoute, acceptanceRoute)
	}

	status, _, body := ah.doClient(t, http.MethodPost, acceptanceChatPath, chatRequestBody("plain-model", true), nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", status, body)
	}
	frames := parseSSEPayloads(t, body)
	chunks := decodeChatChunks(t, frames)
	var text strings.Builder
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			text.WriteString(choice.Delta.Content)
		}
	}
	if text.String() != "ok" {
		t.Fatalf("client text = %q, want %q; body: %s", text.String(), "ok", body)
	}

	request := up.singleRequest(t)
	if request.Path != acceptanceChatPath {
		t.Fatalf("upstream path = %q, want %q", request.Path, acceptanceChatPath)
	}
	var upstreamBody struct {
		Model    string `json:"model"`
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(request.Body), &upstreamBody); err != nil {
		t.Fatalf("decode upstream request: %v", err)
	}
	if upstreamBody.Model != acceptanceNative {
		t.Fatalf("upstream model = %q, want the advertised native model %q", upstreamBody.Model, acceptanceNative)
	}
	if len(upstreamBody.Messages) != 1 || !strings.Contains(upstreamBody.Messages[0].Content, acceptanceUserText) {
		t.Fatalf("upstream messages = %+v, want the client user text", upstreamBody.Messages)
	}
}

// TestAcceptance_ProtocolPair_StreamedChatText_EndsWithStopAndUsage proves
// the OpenAI-legacy frontend to compatible backend pair streams joined text
// ending in a stop finish_reason, [DONE], and the upstream usage.
func TestAcceptance_ProtocolPair_StreamedChatText_EndsWithStopAndUsage(t *testing.T) {
	up := newUpstream(t, openAIChatScript(acceptanceNative, "Hello world", 11, 7))
	ah := singleBackendHost(t, "openai-legacy", kindOpenAILegacyCompat, up.URL()+"/v1", acceptanceRoute, 1)

	status, header, body := ah.doClient(t, http.MethodPost, acceptanceChatPath, chatRequestBody(acceptanceRoute, true), nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", status, body)
	}
	if ct := header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("client content type = %q, want text/event-stream", ct)
	}
	frames := parseSSEPayloads(t, body)
	if len(frames) == 0 || frames[len(frames)-1].Data != "[DONE]" {
		t.Fatalf("stream did not end with the [DONE] terminal; frames: %+v", frames)
	}
	chunks := decodeChatChunks(t, frames)
	var text strings.Builder
	var finish string
	var usagePrompt, usageCompletion, usageTotal int
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			text.WriteString(choice.Delta.Content)
			if choice.FinishReason != nil {
				finish = *choice.FinishReason
			}
		}
		if chunk.Usage != nil {
			usagePrompt = chunk.Usage.PromptTokens
			usageCompletion = chunk.Usage.CompletionTokens
			usageTotal = chunk.Usage.TotalTokens
		}
	}
	if text.String() != "Hello world" {
		t.Fatalf("joined client text = %q, want %q", text.String(), "Hello world")
	}
	if finish != "stop" {
		t.Fatalf("terminal finish_reason = %q, want stop", finish)
	}
	if usagePrompt != 11 || usageCompletion != 7 || usageTotal != 18 {
		t.Fatalf("usage = prompt %d completion %d total %d, want 11/7/18", usagePrompt, usageCompletion, usageTotal)
	}
	request := up.singleRequest(t)
	requireContains(t, request.Body, `"model":"`+acceptanceNative+`"`)
	requireContains(t, request.Body, acceptanceUserText)
}

// TestAcceptance_ProtocolPair_CollectedAnthropicText_EndsWithEndTurn proves
// the Anthropic frontend to OpenAI-compatible backend pair collects upstream
// text into an Anthropic message with stop_reason end_turn.
func TestAcceptance_ProtocolPair_CollectedAnthropicText_EndsWithEndTurn(t *testing.T) {
	up := newUpstream(t, openAIChatScript(acceptanceNative, "Hello world", 11, 7))
	ah := singleBackendHost(t, "anthropic", kindOpenAILegacyCompat, up.URL()+"/v1", acceptanceRoute, 1)

	body := `{"model":"` + acceptanceRoute + `","max_tokens":64,"messages":[{"role":"user","content":"` + acceptanceUserText + `"}]}`
	status, _, respBody := ah.doClient(t, http.MethodPost, "/v1/messages", body, nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", status, respBody)
	}
	var msg struct {
		Type       string `json:"type"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(respBody), &msg); err != nil {
		t.Fatalf("decode Anthropic response %q: %v", respBody, err)
	}
	if msg.Type != "message" || msg.StopReason != "end_turn" {
		t.Fatalf("Anthropic terminal type=%q stop_reason=%q, want message/end_turn; body: %s", msg.Type, msg.StopReason, respBody)
	}
	if len(msg.Content) != 1 || msg.Content[0].Type != "text" || msg.Content[0].Text != "Hello world" {
		t.Fatalf("Anthropic content = %+v, want one text block %q", msg.Content, "Hello world")
	}
	if msg.Usage.InputTokens != 11 || msg.Usage.OutputTokens != 7 {
		t.Fatalf("Anthropic usage = %+v, want input 11 output 7", msg.Usage)
	}
	request := up.singleRequest(t)
	if request.Path != acceptanceChatPath {
		t.Fatalf("upstream path = %q, want the chat completions translation %q", request.Path, acceptanceChatPath)
	}
	requireContains(t, request.Body, `"model":"`+acceptanceNative+`"`)
}

// TestAcceptance_Failover_PreOutputUpstreamError_ServesFromFallbackCandidate
// proves a pre-output upstream error fails over to the next route candidate,
// which receives the translated request and serves the client turn.
func TestAcceptance_Failover_PreOutputUpstreamError_ServesFromFallbackCandidate(t *testing.T) {
	primary := newUpstream(t, upstreamErrorScript(http.StatusInternalServerError,
		`{"error":{"message":"primary unavailable","type":"server_error","code":"internal"}}`))
	fallback := newUpstream(t, openAIChatScript("fallback-native", "fallback answered", 3, 4))
	ah := startAcceptanceHost(t, hostSpec{
		Frontends:    []string{"openai-legacy"},
		DefaultRoute: "primary:acc/chat|fallback:acc/chat",
		MaxAttempts:  2,
		Backends: []backendSpec{
			{ID: "primary", Kind: kindOpenAILegacyCompat, BaseURL: primary.URL() + "/v1", Canonical: "acc/chat", Native: "primary-native"},
			{ID: "fallback", Kind: kindOpenAILegacyCompat, BaseURL: fallback.URL() + "/v1", Canonical: "acc/chat", Native: "fallback-native"},
		},
	})

	status, _, body := ah.doClient(t, http.MethodPost, acceptanceChatPath, chatRequestBody("acc/chat", true), nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 from the fallback; body: %s", status, body)
	}
	requireContains(t, body, "fallback answered")
	requireContains(t, body, "[DONE]")
	if got := primary.RequestCount(); got != 1 {
		t.Fatalf("primary received %d requests, want exactly 1 failed attempt", got)
	}
	request := fallback.singleRequest(t)
	requireContains(t, request.Body, `"model":"fallback-native"`)
	requireContains(t, request.Body, acceptanceUserText)
}

// reloadJourneyHost builds the one-backend host both reload journeys share:
// route reload:chat, collect mode, provider A serving "provider A".
func reloadJourneyHost(t *testing.T, providerA *upstream) *acceptanceHost {
	t.Helper()
	return startAcceptanceHost(t, hostSpec{
		Frontends:    []string{"openai-legacy"},
		DefaultRoute: "reload:acc/chat",
		MaxAttempts:  1,
		Backends: []backendSpec{{
			ID: "reload", Kind: kindOpenAILegacyCompat, BaseURL: providerA.URL() + "/v1",
			Canonical: "acc/chat", Native: "reload-native",
		}},
	})
}

func reloadRequest(t *testing.T, ah *acceptanceHost) string {
	t.Helper()
	status, _, body := ah.doClient(t, http.MethodPost, acceptanceChatPath, chatRequestBody("reload:acc/chat", false), nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", status, body)
	}
	return body
}

// TestAcceptance_Reload_ValidBaseURLRewrite_SwitchesServingUpstream proves a
// published reload that rewrites a backend base URL switches serving to the
// new upstream for the same route.
func TestAcceptance_Reload_ValidBaseURLRewrite_SwitchesServingUpstream(t *testing.T) {
	providerA := newUpstream(t, openAIChatScript("reload-native", "provider A", 1, 1))
	providerB := newUpstream(t, openAIChatScript("reload-native", "provider B", 1, 1))
	ah := reloadJourneyHost(t, providerA)

	requireContains(t, reloadRequest(t, ah), "provider A")

	result := ah.rewriteBackendBaseURL(t, "reload", providerB.URL()+"/v1")
	if result.Category != sdkreload.ResultPublished {
		t.Fatalf("reload category = %q, want published", result.Category)
	}
	requireContains(t, reloadRequest(t, ah), "provider B")
	if got := providerA.RequestCount(); got != 1 {
		t.Fatalf("provider A received %d requests, want only the pre-reload one", got)
	}
	if got := providerB.RequestCount(); got != 1 {
		t.Fatalf("provider B received %d requests, want exactly the post-reload one", got)
	}
}

// chatMessagesBody renders one non-streaming chat-completions request
// carrying an exact multi-turn history, in the order the caller lists it.
func chatMessagesBody(model string, messages []map[string]any) string {
	raw, err := json.Marshal(map[string]any{
		"model":    model,
		"stream":   false,
		"messages": messages,
	})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// anthropicTopKRequestBody is one Anthropic request whose top_k the
// OpenAI-compatible chat backend cannot represent.
func anthropicTopKRequestBody() string {
	return `{"model":"` + acceptanceRoute + `","max_tokens":64,"messages":[{"role":"user","content":"` + acceptanceUserText + `"}],"top_k":40}`
}

// TestAcceptance_DegradationPolicy_AnthropicTopK_DegradeServesRejectRefusesBeforeUpstream
// proves the operator degradation policy on one unrepresentable field
// (Anthropic top_k to a compatible chat backend): under degrade the request
// is served without top_k and exactly one protocol_field_degraded log event
// names the lost field; under reject the same request is refused before any
// upstream I/O and no degradation is reported as served. Omitting the policy
// serves exactly like explicit degrade: degradation is the shipped default.
func TestAcceptance_DegradationPolicy_AnthropicTopK_DegradeServesRejectRefusesBeforeUpstream(t *testing.T) {
	degradationHost := func(t *testing.T, up *upstream, policy string) *acceptanceHost {
		t.Helper()
		return startAcceptanceHost(t, hostSpec{
			Frontends:             []string{"anthropic"},
			DefaultRoute:          acceptanceRoute,
			MaxAttempts:           1,
			ProtocolCompatibility: policy,
			LogLevel:              "warn",
			Backends: []backendSpec{{
				ID: acceptanceBackendID, Kind: kindOpenAILegacyCompat, BaseURL: up.URL() + "/v1",
				Canonical: acceptanceCanonical, Native: acceptanceNative,
			}},
		})
	}

	requireDegradeServes := func(t *testing.T, ah *acceptanceHost, up *upstream) {
		t.Helper()

		status, _, body := ah.doClient(t, http.MethodPost, "/v1/messages", anthropicTopKRequestBody(), nil)
		if status != http.StatusOK {
			t.Fatalf("status = %d, want 200 under the degrade policy; body: %s", status, body)
		}
		var msg struct {
			StopReason string `json:"stop_reason"`
			Content    []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal([]byte(body), &msg); err != nil {
			t.Fatalf("decode Anthropic response %q: %v", body, err)
		}
		if msg.StopReason != "end_turn" || len(msg.Content) != 1 || msg.Content[0].Text != "Hello world" {
			t.Fatalf("degraded response = %+v, want end_turn with %q; body: %s", msg, "Hello world", body)
		}
		request := up.singleRequest(t)
		requireContains(t, request.Body, `"model":"`+acceptanceNative+`"`)
		if strings.Contains(request.Body, "top_k") {
			t.Fatalf("upstream request carried the unrepresentable top_k field: %s", request.Body)
		}

		logs := ah.Logs()
		if got := strings.Count(logs, "protocol_field_degraded"); got != 1 {
			t.Fatalf("protocol_field_degraded events = %d, want exactly 1 for the one lost field; logs:\n%s", got, logs)
		}
		for _, want := range []string{"field=top_k", "protocol=anthropic", "reason=unsupported_field", "policy=serve"} {
			if !strings.Contains(logs, want) {
				t.Fatalf("degradation log does not contain %q; logs:\n%s", want, logs)
			}
		}
		if strings.Contains(logs, acceptanceUserText) {
			t.Fatalf("degradation log leaked the client prompt; logs:\n%s", logs)
		}
	}

	t.Run("degrade serves with exactly one logged loss", func(t *testing.T) {
		up := newUpstream(t, openAIChatScript(acceptanceNative, "Hello world", 11, 7))
		requireDegradeServes(t, degradationHost(t, up, "degrade"), up)
	})

	t.Run("omitted policy defaults to degrade", func(t *testing.T) {
		up := newUpstream(t, openAIChatScript(acceptanceNative, "Hello world", 11, 7))
		requireDegradeServes(t, degradationHost(t, up, ""), up)
	})

	t.Run("reject refuses before upstream I/O", func(t *testing.T) {
		up := newUpstream(t, openAIChatScript(acceptanceNative, "Hello world", 11, 7))
		ah := degradationHost(t, up, "reject")

		status, _, body := ah.doClient(t, http.MethodPost, "/v1/messages", anthropicTopKRequestBody(), nil)
		if status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 under the reject policy; body: %s", status, body)
		}
		var refusal struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(body), &refusal); err != nil {
			t.Fatalf("decode Anthropic refusal %q: %v", body, err)
		}
		if refusal.Type != "error" || refusal.Error.Type != "invalid_request_error" {
			t.Fatalf("strict refusal = %+v, want an error with type invalid_request_error; body: %s", refusal, body)
		}
		// The wire names the unrepresentable field without leaking the client
		// prompt or internal error wrapping; the exact wording belongs to the
		// core generation-controls test that owns the reject reason.
		if !strings.Contains(refusal.Error.Message, "top_k") {
			t.Fatalf("strict refusal message %q does not name the lost top_k field; body: %s", refusal.Error.Message, body)
		}
		if strings.Contains(refusal.Error.Message, acceptanceUserText) {
			t.Fatalf("strict refusal leaked the client prompt: %s", body)
		}
		if got := up.RequestCount(); got != 0 {
			t.Fatalf("upstream received %d requests under the reject policy, want 0 (refusal before I/O)", got)
		}
		if logs := ah.Logs(); strings.Contains(logs, "protocol_field_degraded") {
			t.Fatalf("strict refusal reported a served degradation; logs:\n%s", logs)
		}
	})
}

// TestAcceptance_Continuity_HistoryAcrossFailoverBetweenTurns_PreservedInOrderOnFallback
// proves multi-turn history survives a failover between turns: turn one is
// served by the primary, the primary then fails pre-output, and turn two is
// served by the fallback, which must receive the exact history the client
// submitted on turn two — nothing dropped, reordered, or fabricated.
// Unlike the streaming first-turn failover journey above, this exercises
// the collect path on a later turn, where the client resubmits its full
// history and the fallback must receive it exactly as submitted rather than
// anything reconstructed from the primary's earlier answer.
func TestAcceptance_Continuity_HistoryAcrossFailoverBetweenTurns_PreservedInOrderOnFallback(t *testing.T) {
	var primaryDown atomic.Bool
	primaryOK := openAIChatScript("primary-native", "primary answer one", 5, 5)
	primaryErr := upstreamErrorScript(http.StatusInternalServerError,
		`{"error":{"message":"primary unavailable","type":"server_error","code":"internal"}}`)
	primary := newUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if primaryDown.Load() {
			primaryErr(w, r, body)
			return
		}
		primaryOK(w, r, body)
	})
	fallback := newUpstream(t, openAIChatScript("fallback-native", "fallback answer two", 3, 4))
	ah := startAcceptanceHost(t, hostSpec{
		Frontends:    []string{"openai-legacy"},
		DefaultRoute: "primary:acc/chat|fallback:acc/chat",
		MaxAttempts:  2,
		Backends: []backendSpec{
			{ID: "primary", Kind: kindOpenAILegacyCompat, BaseURL: primary.URL() + "/v1", Canonical: "acc/chat", Native: "primary-native"},
			{ID: "fallback", Kind: kindOpenAILegacyCompat, BaseURL: fallback.URL() + "/v1", Canonical: "acc/chat", Native: "fallback-native"},
		},
	})

	turnOne := []map[string]any{{"role": "user", "content": "turn one question"}}
	status, _, body := ah.doClient(t, http.MethodPost, acceptanceChatPath, chatMessagesBody("acc/chat", turnOne), nil)
	if status != http.StatusOK {
		t.Fatalf("turn one status = %d, want 200 from the primary; body: %s", status, body)
	}
	requireContains(t, body, "primary answer one")
	if got := primary.RequestCount(); got != 1 {
		t.Fatalf("primary received %d requests after turn one, want exactly 1", got)
	}
	if got := fallback.RequestCount(); got != 0 {
		t.Fatalf("fallback received %d requests after turn one, want 0 (no failover yet)", got)
	}

	primaryDown.Store(true)
	// The submitted assistant message deliberately differs from the answer
	// the primary actually served on turn one: if the fallback received
	// history reconstructed from the primary's earlier answer instead of
	// the client's exact resubmission, the comparison below would fail.
	turnTwo := []map[string]any{
		{"role": "user", "content": "turn one question"},
		{"role": "assistant", "content": "primary answer one, edited by the client"},
		{"role": "user", "content": "turn two question"},
	}
	status, _, body = ah.doClient(t, http.MethodPost, acceptanceChatPath, chatMessagesBody("acc/chat", turnTwo), nil)
	if status != http.StatusOK {
		t.Fatalf("turn two status = %d, want 200 from the fallback; body: %s", status, body)
	}
	requireContains(t, body, "fallback answer two")
	if got := primary.RequestCount(); got != 2 {
		t.Fatalf("primary received %d requests, want turn one plus the failed turn-two attempt", got)
	}

	request := fallback.singleRequest(t)
	var upstreamBody struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(request.Body), &upstreamBody); err != nil {
		t.Fatalf("decode fallback request: %v", err)
	}
	if upstreamBody.Model != "fallback-native" {
		t.Fatalf("fallback request model = %q, want %q", upstreamBody.Model, "fallback-native")
	}
	if len(upstreamBody.Messages) != len(turnTwo) {
		t.Fatalf("fallback received %d messages, want the %d submitted on turn two; request: %s", len(upstreamBody.Messages), len(turnTwo), request.Body)
	}
	for i, want := range turnTwo {
		got := upstreamBody.Messages[i]
		if got.Role != want["role"] || got.Content != want["content"] {
			t.Fatalf("fallback message %d = role %q content %q, want role %q content %q (history must arrive intact and in order); request: %s",
				i, got.Role, got.Content, want["role"], want["content"], request.Body)
		}
	}
}

// TestAcceptance_Reload_InvalidConfigRewrite_KeepsServingPreviousUpstream
// proves an invalid reload candidate is rejected and the previous generation
// keeps serving the same route.
func TestAcceptance_Reload_InvalidConfigRewrite_KeepsServingPreviousUpstream(t *testing.T) {
	providerA := newUpstream(t, openAIChatScript("reload-native", "provider A", 1, 1))
	ah := reloadJourneyHost(t, providerA)

	requireContains(t, reloadRequest(t, ah), "provider A")

	ah.writeConfig(t, "routing:\n  max_attempts: [\n")
	result := ah.reload(t)
	if result.Category != sdkreload.ResultInvalid {
		t.Fatalf("reload category = %q, want invalid (previous generation must stay active)", result.Category)
	}
	requireContains(t, reloadRequest(t, ah), "provider A")
	if got := providerA.RequestCount(); got != 2 {
		t.Fatalf("provider A received %d requests, want the pre- and post-rejection requests", got)
	}
}
