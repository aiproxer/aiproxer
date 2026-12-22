package runtime_test

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type wireUsageSnapshot struct {
	Input     int
	Output    int
	Total     int
	Cached    int
	Reasoning int
}

type responsesWireUsageDetails struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	TotalTokens        int `json:"total_tokens"`
	InputTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

type chatWireUsageDetails struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func responsesWireUsageSnapshot(t *testing.T, call *aipapi.Call, es aipapi.EventStream) wireUsageSnapshot {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := openairesponses.WriteStreamSSE(context.Background(), rec, call, es, openairesponses.EncodeOptions{}); err != nil {
		t.Fatalf("responses stream encode: %v", err)
	}
	for _, frame := range testkit.ParseRecorderSSE(rec) {
		if frame.Event != "response.completed" {
			continue
		}
		var payload struct {
			Response struct {
				Usage responsesWireUsageDetails `json:"usage"`
			} `json:"response"`
		}
		decodeUsageJSON(t, []byte(frame.Data), &payload)
		u := payload.Response.Usage
		return wireUsageSnapshot{
			Input: u.InputTokens, Output: u.OutputTokens, Total: u.TotalTokens,
			Cached: u.InputTokensDetails.CachedTokens, Reasoning: u.OutputTokensDetails.ReasoningTokens,
		}
	}
	t.Fatalf("responses stream missing response.completed: %s", rec.Body.String())
	return wireUsageSnapshot{}
}

func responsesNonStreamWireUsageSnapshot(t *testing.T, call *aipapi.Call, es aipapi.EventStream) wireUsageSnapshot {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := openairesponses.WriteNonStreamJSON(context.Background(), rec, call, es, openairesponses.EncodeOptions{}); err != nil {
		t.Fatalf("responses nonstream encode: %v", err)
	}
	var payload struct {
		Usage responsesWireUsageDetails `json:"usage"`
	}
	decodeUsageJSON(t, rec.Body.Bytes(), &payload)
	u := payload.Usage
	return wireUsageSnapshot{
		Input: u.InputTokens, Output: u.OutputTokens, Total: u.TotalTokens,
		Cached: u.InputTokensDetails.CachedTokens, Reasoning: u.OutputTokensDetails.ReasoningTokens,
	}
}

func chatWireUsageSnapshot(t *testing.T, call *aipapi.Call, es aipapi.EventStream) wireUsageSnapshot {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := openailegacy.WriteStreamSSE(context.Background(), rec, call, es, openailegacy.EncodeOptions{}); err != nil {
		t.Fatalf("chat stream encode: %v", err)
	}
	var out wireUsageSnapshot
	found := false
	for _, frame := range testkit.ParseRecorderSSE(rec) {
		if frame.Data == "[DONE]" {
			continue
		}
		var chunk struct {
			Usage *chatWireUsageDetails `json:"usage"`
		}
		decodeUsageJSON(t, []byte(frame.Data), &chunk)
		if chunk.Usage == nil {
			continue
		}
		u := chunk.Usage
		out = wireUsageSnapshot{
			Input: u.PromptTokens, Output: u.CompletionTokens, Total: u.TotalTokens,
			Cached: u.PromptTokensDetails.CachedTokens, Reasoning: u.CompletionTokensDetails.ReasoningTokens,
		}
		found = true
	}
	if !found {
		t.Fatalf("chat stream missing usage: %s", rec.Body.String())
	}
	return out
}

func chatNonStreamWireUsageSnapshot(t *testing.T, call *aipapi.Call, es aipapi.EventStream) wireUsageSnapshot {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := openailegacy.WriteNonStreamJSON(context.Background(), rec, call, es, openailegacy.EncodeOptions{}); err != nil {
		t.Fatalf("chat nonstream encode: %v", err)
	}
	var payload struct {
		Usage chatWireUsageDetails `json:"usage"`
	}
	decodeUsageJSON(t, rec.Body.Bytes(), &payload)
	u := payload.Usage
	return wireUsageSnapshot{
		Input: u.PromptTokens, Output: u.CompletionTokens, Total: u.TotalTokens,
		Cached: u.PromptTokensDetails.CachedTokens, Reasoning: u.CompletionTokensDetails.ReasoningTokens,
	}
}

var wireUsageSnapshotCases = []struct {
	name  string
	usage func(*testing.T, *aipapi.Call, aipapi.EventStream) wireUsageSnapshot
}{
	{name: "responses_stream", usage: responsesWireUsageSnapshot},
	{name: "responses_nonstream", usage: responsesNonStreamWireUsageSnapshot},
	{name: "chat_stream", usage: chatWireUsageSnapshot},
	{name: "chat_nonstream", usage: chatNonStreamWireUsageSnapshot},
}

func toolOnlyBackendEvents(providerUsage aipapi.Event) []aipapi.Event {
	return []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "call_1", ToolName: "lookup"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "call_1", Delta: `{"q":"x"}`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "call_1"},
		providerUsage,
		{Kind: aipapi.EventResponseFinished, FinishReason: "tool_calls"},
	}
}

func localOnlyBackendEvents(_ aipapi.Event) []aipapi.Event {
	return []aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "hello"},
		{Kind: aipapi.EventResponseFinished, FinishReason: "stop"},
	}
}

// poisonedProviderUsageEvent carries every provider-only field (correlation,
// dedupe, tokenizer, cost, raw usage) so client-visible projections fail if
// any of it crosses planes. Cache-inclusion flags stay false here; tests
// that exercise flag preservation set them explicitly.
func poisonedProviderUsageEvent() aipapi.Event {
	return aipapi.Event{
		Kind:            aipapi.EventUsageDelta,
		InputTokens:     1000,
		OutputTokens:    40,
		CacheReadTokens: 700,
		ReasoningTokens: 30,
		TotalTokens:     1040,
		UsagePresence: aipapi.UsagePresence{
			InputTokens: true, OutputTokens: true, CacheReadTokens: true,
			ReasoningTokens: true, TotalTokens: true,
		},
		CostNanoUnits: 99, Currency: "USD", CostSource: string(aipapi.UsageSourceProviderReported), CostPresent: true,
		RawUsageJSON: `{"provider":"usage"}`,
		Accounting: aipapi.UsageAccountingMetadata{
			Plane:              aipapi.UsagePlaneProviderBillable,
			Source:             aipapi.UsageSourceProviderReported,
			Authority:          aipapi.UsageAuthorityAuthoritative,
			ProviderAccountKey: "provider-account-key",
			ProviderRequestID:  "provider-request-id",
			ProviderChargeID:   "provider-charge-id",
			ServiceContext:     "provider-service-context",
			DedupeKey:          "provider-dedupe-key",
			Tokenizer:          aipapi.TokenizerRef{Type: "provider-tokenizer", ID: "tok-1", Version: "v1", Source: "provider", ModelUsed: "gpt-test"},
		},
	}
}

func TestExecutorClientUsageWireReportsAuthoritativeProviderUsage(t *testing.T) {
	t.Parallel()

	providerUsage := poisonedProviderUsageEvent()
	want := wireUsageSnapshot{
		Input: 1000, Output: 40, Total: 1040, Cached: 700, Reasoning: 30,
	}
	for _, tc := range wireUsageSnapshotCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ex := newStreamAccountingExecutor(t, streamAccountingOptions{
				ProviderUsage: &providerUsage,
				BackendEvents: toolOnlyBackendEvents,
			})
			call := accountingCall("acct-provider-wire-"+tc.name, "openai:gpt-test")
			stream, err := ex.Execute(context.Background(), call)
			if err != nil {
				t.Fatal(err)
			}
			recorder := &recordingEventStream{EventStream: stream}
			defer func() { _ = recorder.Close() }()
			got := tc.usage(t, call, recorder)
			if got != want {
				t.Fatalf("client wire usage = %+v, want authoritative provider usage %+v", got, want)
			}
		})
	}
}

func TestExecutorClientUsageProviderProjectionStripsProviderCorrelationMetadata(t *testing.T) {
	t.Parallel()

	providerUsage := poisonedProviderUsageEvent()
	providerUsage.Accounting.InputTokensExcludeCacheRead = true
	providerUsage.Accounting.InputTokensExcludeCacheWrite = true
	ex := newStreamAccountingExecutor(t, streamAccountingOptions{
		ProviderUsage: &providerUsage,
		BackendEvents: toolOnlyBackendEvents,
	})
	call := accountingCall("acct-provider-projection-metadata", "openai:gpt-test")
	stream, err := ex.Execute(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	events := drainEvents(t, stream)
	wantAccounting := providerUsage.Accounting
	assertClientVisibleProjection(t, events, clientProjectionExpectation{
		counters: aipapi.ScopedUsageDelta{
			InputTokens: 1000, OutputTokens: 40, CacheReadTokens: 700,
			ReasoningTokens: 30, TotalTokens: 1040,
			UsagePresence: aipapi.UsagePresence{
				InputTokens: true, OutputTokens: true, CacheReadTokens: true,
				ReasoningTokens: true, TotalTokens: true,
			},
			Accounting: aipapi.UsageAccountingMetadata{
				InputTokensExcludeCacheRead: true, InputTokensExcludeCacheWrite: true,
			},
		},
		providerAccounting: &wantAccounting,
	})
}

func TestExecutorClientUsageWireFallsBackToLocalWithoutProviderUsage(t *testing.T) {
	t.Parallel()

	// The fixture counter counts 2 input tokens and len(released text)=5 output
	// tokens for "hello"; no provider usage exists for this turn.
	want := wireUsageSnapshot{Input: 2, Output: 5, Total: 7}
	for _, tc := range wireUsageSnapshotCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ex := newStreamAccountingExecutor(t, streamAccountingOptions{BackendEvents: localOnlyBackendEvents})
			call := accountingCall("acct-local-fallback-"+tc.name, "openai:gpt-test")
			stream, err := ex.Execute(context.Background(), call)
			if err != nil {
				t.Fatal(err)
			}
			recorder := &recordingEventStream{EventStream: stream}
			defer func() { _ = recorder.Close() }()
			got := tc.usage(t, call, recorder)
			if got != want {
				t.Fatalf("client wire usage = %+v, want local fallback %+v", got, want)
			}
		})
	}
}
