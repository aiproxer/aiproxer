package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicred"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func compatBridgeCall(bareText string) aipapi.Call {
	summary, err := jsoncodec.Marshal([]map[string]string{{"type": "summary_text", "text": bareText}})
	if err != nil {
		panic(err)
	}
	return aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
		{
			Kind: aipapi.ItemKindReasoning, ID: "rs_1", Status: aipapi.ItemStatusCompleted,
			Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectOpenAIResponsesItemV1,
				ID:             "rs_1",
				Text:           bareText,
				Summary:        summary,
				SummaryPresent: true,
			}},
		},
		{Kind: aipapi.ItemKindToolCall, ID: "m2", Status: aipapi.ItemStatusCompleted, ToolCall: &aipapi.ToolCallItem{CallID: "call_1", Name: "lookup", Arguments: `{"q":1}`}},
		{Kind: aipapi.ItemKindToolResult, ID: "m3", Status: aipapi.ItemStatusCompleted, ToolResult: &aipapi.ToolResultItem{CallID: "call_1", Output: "found"}},
		{Kind: aipapi.ItemKindMessage, ID: "m4", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "next"}}},
	}}
}

// Claim: Pi-shaped history through the compat Chat path
// (custom-openai-legacy-compatible) reaches the upstream with
// reasoning_content on the assistant tool-call message — the compat
// invoke path shares the builtin conversion point, it does not
// bypass it.
// Source: #3402 headline flow (Pi openai-responses ->
// custom-openai-legacy-compatible opencode-go -> strict Chat backend).
// Mutant: convert only on the builtin path -> compat body lacks
// reasoning_content (or errors on the responses dialect) -> FAIL.
func TestOpenChat_BareResponsesReasoningBridgesToReasoningContent(t *testing.T) {
	t.Parallel()
	rec := newInvokeRecorder()
	srv := newInvokeServer(t, rec)
	cli := openaicred.NewClient(srv.URL, "sk-test", srv.Client(), new(int))

	call := compatBridgeCall("plan the lookup")
	es, err := OpenChat(context.Background(), cli, InvokeRequest{
		ProviderID: "opencode-go",
		Call:       call,
		Candidate:  invokeTestCandidate("deepseek-r1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = drainInvokeEvents(t, es)

	body := rec.lastBody(t)
	var decoded struct {
		Messages []struct {
			Role             string          `json:"role"`
			ReasoningContent string          `json:"reasoning_content"`
			ToolCalls        json.RawMessage `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode captured body: %v (%s)", err, body)
	}
	if len(decoded.Messages) != 4 {
		t.Fatalf("chat messages = %d, want user + tool-call assistant + tool + user: %s", len(decoded.Messages), body)
	}
	assistant := decoded.Messages[1]
	if assistant.ReasoningContent != "plan the lookup" {
		t.Fatalf("tool-call assistant reasoning_content = %q, want summary text; body=%s", assistant.ReasoningContent, body)
	}
	if len(assistant.ToolCalls) == 0 {
		t.Fatalf("tool-call assistant must carry tool_calls; body=%s", body)
	}
	if !bytes.Contains(body, []byte(`"reasoning_content":"plan the lookup"`)) {
		t.Fatalf("wire body must carry reasoning_content, got %s", body)
	}
	// The caller's call must not be mutated by the compat invoke path.
	if got := call.Items[1].Reasoning.Reasoning.Dialect; got != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		t.Fatalf("OpenChat mutated the caller's call: dialect = %q", got)
	}
}

// Claim: the compat Chat backend's per-call replay resolution keeps
// the responses dialect claim for a bridgeable Pi-shaped call on an
// eligible model and withholds it when the bare item is
// encrypted-only.
// Source: #3402 admission≡execution on the compat path.
// Mutant: chat flavor keeps the static {chat} declaration (strip) or
// claims responses unconditionally (mid-attempt failure) -> FAIL.
func TestChatCompatibleBackend_ReplaySupportNarrowsPerCall(t *testing.T) {
	t.Parallel()
	be := NewBackend(BackendSpec{
		ID:                 "opencode-go",
		BaseURL:            "https://example.invalid/v1",
		Flavor:             FlavorChat,
		CompatibleModeAuth: true,
		HTTPClient:         &http.Client{Timeout: time.Second},
	})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "deepseek-r1"}}
	if be.ResolveReplaySupport == nil {
		t.Fatal("backend must resolve replay support")
	}

	bridgeable := compatBridgeCall("plan")
	got := be.ResolveReplaySupport(context.Background(), bridgeable, cand)
	if !slices.Contains(got.Dialects, aipapi.ReasoningDialectOpenAIResponsesItemV1) {
		t.Fatalf("bridgeable Pi-shaped call must keep the responses claim, got %v", got.Dialects)
	}
	if !slices.Contains(got.Dialects, aipapi.ReasoningDialectOpenAIChatTextV1) {
		t.Fatalf("native chat claim must remain, got %v", got.Dialects)
	}

	encrypted := compatBridgeCall("plan")
	rp := encrypted.Items[1].Reasoning.Reasoning
	rp.Text = ""
	rp.Summary = nil
	rp.SummaryPresent = false
	rp.EncryptedContent = jsoncodec.RawMessage(`"cipher-blob"`)
	rp.EncryptedContentPresent = true
	got = be.ResolveReplaySupport(context.Background(), encrypted, cand)
	if slices.Contains(got.Dialects, aipapi.ReasoningDialectOpenAIResponsesItemV1) {
		t.Fatalf("encrypted-only bare item must withhold the responses claim, got %v", got.Dialects)
	}
}

// Claim: through the compat Chat backend's full admission pair, a
// capsule-bearing bare item is never lossless: log_skip downgrades
// naming reasoning_replay, reject refuses.
// Source: #3402 capsule boundary + admission≡execution on the
// compat path (ResolveReplaySupport alone is not the admission gate).
// Mutant: claim bridged dialects without narrowing -> FAIL.
func TestChatCompatibleBackend_CapsuleBearingPartIsNotLossless(t *testing.T) {
	t.Parallel()
	be := NewBackend(BackendSpec{
		ID:                 "opencode-go",
		BaseURL:            "https://example.invalid/v1",
		Flavor:             FlavorChat,
		CompatibleModeAuth: true,
		HTTPClient:         &http.Client{Timeout: time.Second},
	})
	cand := routing.AttemptCandidate{Primary: routing.Primary{Model: "deepseek-r1"}}
	call := compatBridgeCall("plan")
	rp := call.Items[1].Reasoning.Reasoning
	rp.EncryptedContent = jsoncodec.RawMessage(`"cipher-blob"`)
	rp.EncryptedContentPresent = true
	admit := func(policy aipapi.AttemptPolicy) aipapi.CandidateAdmissionResult {
		caps := be.ResolveCaps(context.Background(), call, cand)
		replay, dialect := execbackend.EffectiveReplayDialectSupport(context.Background(), be, call, cand)
		return aipapi.AdmitCandidate(aipapi.CandidateAdmissionInput{
			Call:             call,
			Invocation:       call.Invocation,
			BackendCaps:      caps,
			ReplaySupport:    replay,
			DialectSupport:   dialect,
			ProjectionTarget: aipapi.LegacyProjectionTargetFromCaps(caps, replay),
			AttemptPolicy:    policy,
		})
	}
	if res := admit(aipapi.AttemptLogSkip); res.Kind != aipapi.NegotiationDowngrade {
		t.Fatalf("capsule-bearing compat call must downgrade under log_skip, got %+v", res)
	}
	if res := admit(aipapi.AttemptReject); res.Kind != aipapi.NegotiationReject {
		t.Fatalf("capsule-bearing compat call must refuse under reject, got %+v", res)
	}
}
