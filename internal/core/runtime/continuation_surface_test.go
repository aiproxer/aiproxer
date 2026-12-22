package runtime_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
)

type continuationSurfaceCapture struct {
	mu       sync.Mutex
	surfaces []routing.ContinuationSurface
}

func (c *continuationSurfaceCapture) observe(surface routing.ContinuationSurface) {
	c.mu.Lock()
	c.surfaces = append(c.surfaces, surface)
	c.mu.Unlock()
}

func (c *continuationSurfaceCapture) last() (routing.ContinuationSurface, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.surfaces) == 0 {
		return routing.ContinuationSurface{}, false
	}
	return c.surfaces[len(c.surfaces)-1], true
}

func TestExecutorContinuationSurfaceReportsProviderBoundRequestEvidence(t *testing.T) {
	t.Parallel()
	ex := runtime.TestExecutor()
	ex.Store = newTestB2BUAStore(t)
	ex.Bus = newTestHooksBus()
	call := affinityTestCall("provider-a:m", uniqueSessionID(t))
	call.Items = append(call.Items, aipapi.Item{
		ID: "rs_1", Kind: aipapi.ItemKindReasoning, Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
			Text:    "plan",
		}},
	})
	backends := continuationSurfaceBackends(map[string][]aipapi.Event{
		"provider-a": {{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "answer"}, {Kind: aipapi.EventResponseFinished}},
	})
	ex.Backends = backends
	var capture continuationSurfaceCapture
	ctx := routing.WithContinuationSurfaceObserver(context.Background(), capture.observe)
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	surface, ok := capture.last()
	if !ok {
		t.Fatal("no continuation surface observed")
	}
	if !surface.ProviderBound || surface.BackendID != "provider-a" || surface.CandidateKey != "provider-a:m" || surface.Model != "m" {
		t.Fatalf("surface = %+v, want provider-a/m provider-bound", surface)
	}
	if len(surface.NativeRequirements) == 0 || surface.NativeRequirements[0].Kind != "reasoning" || surface.NativeRequirements[0].Dialect != string(aipapi.ReasoningDialectOpenAIResponsesItemV1) {
		t.Fatalf("native requirements = %+v, want reasoning dialect evidence", surface.NativeRequirements)
	}
}

func TestExecutorContinuationSurfaceReportsReasoningOutputEvidence(t *testing.T) {
	t.Parallel()
	ex := runtime.TestExecutor()
	ex.Store = newTestB2BUAStore(t)
	ex.Bus = newTestHooksBus()
	call := affinityTestCall("provider-a:m", uniqueSessionID(t))
	ex.Backends = continuationSurfaceBackends(map[string][]aipapi.Event{
		"provider-a": {
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventMessageStarted},
			{Kind: aipapi.EventReasoningDelta, Delta: "think"},
			{Kind: aipapi.EventTextDelta, Delta: "answer"},
			{Kind: aipapi.EventResponseFinished},
		},
	})
	var capture continuationSurfaceCapture
	ctx := routing.WithContinuationSurfaceObserver(context.Background(), capture.observe)
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	surface, ok := capture.last()
	if !ok {
		t.Fatal("no continuation surface observed")
	}
	if !surface.ProviderBound || surface.BackendID != "provider-a" || surface.CandidateKey != "provider-a:m" || surface.Model != "m" {
		t.Fatalf("surface = %+v, want provider-a/m provider-bound", surface)
	}
	if len(surface.NativeRequirements) == 0 || surface.NativeRequirements[0].Kind != "reasoning" {
		t.Fatalf("native requirements = %+v, want reasoning output evidence", surface.NativeRequirements)
	}
}

func TestExecutorContinuationSurfaceReportsPortableAttempt(t *testing.T) {
	t.Parallel()
	ex := runtime.TestExecutor()
	ex.Store = newTestB2BUAStore(t)
	ex.Bus = newTestHooksBus()
	call := affinityTestCall("provider-a:m", uniqueSessionID(t))
	ex.Backends = continuationSurfaceBackends(map[string][]aipapi.Event{
		"provider-a": {{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "answer"}, {Kind: aipapi.EventResponseFinished}},
	})
	var capture continuationSurfaceCapture
	ctx := routing.WithContinuationSurfaceObserver(context.Background(), capture.observe)
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	surface, ok := capture.last()
	if !ok {
		t.Fatal("no continuation surface observed")
	}
	if surface.ProviderBound || len(surface.NativeRequirements) != 0 {
		t.Fatalf("surface = %+v, want portable surface", surface)
	}
	if surface.BackendID != "provider-a" || surface.CandidateKey != "provider-a:m" || surface.Model != "m" {
		t.Fatalf("surface identity = %+v, want provider-a/m", surface)
	}
}

func TestExecutorPinnedContinuationRejectsIncompatibleRouteBeforeOpen(t *testing.T) {
	t.Parallel()
	ex := runtime.TestExecutor()
	ex.Store = newTestB2BUAStore(t)
	ex.Bus = newTestHooksBus()
	opens := map[string]int{"provider-a": 0, "provider-b": 0}
	ex.Backends = affinityTestBackends(opens, nil, "provider-a", "provider-b")
	call := affinityTestCall("provider-b:m", uniqueSessionID(t))
	ctx := routing.WithContinuationConstraint(context.Background(), &routing.ContinuationConstraint{
		Lineage: aipcont.Lineage{ProviderBound: true, ProviderID: "provider-a", CandidateKey: "provider-a:m", Model: "m"},
	})
	stream, err := ex.Execute(ctx, call)
	if stream != nil {
		_ = stream.Close()
	}
	if err == nil || !routing.IsContinuationRejection(err) {
		t.Fatalf("Execute err = %v, want continuation pin rejection", err)
	}
	if opens["provider-a"] != 0 || opens["provider-b"] != 0 {
		t.Fatalf("pinned rejection opened backends: %+v", opens)
	}
}

func newTestB2BUAStore(t *testing.T) *b2bua.MemoryStore {
	t.Helper()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func newTestHooksBus() *hooks.Bus { return hooks.New(hooks.Config{}) }

func TestExecutorContinuationSurfaceDoesNotPinRequestedReasoningWithoutOutput(t *testing.T) {
	t.Parallel()
	ex := runtime.TestExecutor()
	ex.Store = newTestB2BUAStore(t)
	ex.Bus = newTestHooksBus()
	call := affinityTestCall("provider-a:m", uniqueSessionID(t))
	call.Options.ReasoningEffort = "high"
	ex.Backends = map[string]execbackend.Backend{
		"provider-a": {
			Caps: aipapi.NewBackendCaps(
				aipapi.CapabilityStreaming,
				aipapi.CapabilityOrderedItems,
				aipapi.CapabilityReasoning,
				aipapi.CapabilityReasoningReplay,
			),
			ReplaySupport: aipapi.ReasoningReplaySupport{
				Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenResponsesItemV1},
			},
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventTextDelta, Delta: "answer"},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			},
		},
	}
	var capture continuationSurfaceCapture
	ctx := routing.WithContinuationSurfaceObserver(context.Background(), capture.observe)
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	surface, ok := capture.last()
	if !ok {
		t.Fatal("no continuation surface observed")
	}
	if surface.ProviderBound || len(surface.NativeRequirements) != 0 {
		t.Fatalf("surface = %+v, want portable surface without reasoning output", surface)
	}
}

type appendReasoningPartHook struct{}

func (appendReasoningPartHook) ID() string { return "append-reasoning-part" }
func (appendReasoningPartHook) Order() int { return 0 }
func (appendReasoningPartHook) FailureMode() sdkhooks.FailureMode {
	return sdkhooks.FailClosed
}

func (appendReasoningPartHook) HandleRequestParts(_ context.Context, call *aipapi.Call, _ sdkhooks.PartMeta) error {
	call.Items = append(call.Items, aipapi.Item{
		Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{{
			Kind: aipapi.ContentPartReasoning,
			Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectOpenAIResponsesItemV1,
				Text:    "hooked reasoning",
			},
		}},
	})
	return nil
}

func TestExecutorContinuationSurfaceUsesRequestHookWireCall(t *testing.T) {
	t.Parallel()
	ex := runtime.TestExecutor()
	ex.Store = newTestB2BUAStore(t)
	ex.Bus = hooks.New(hooks.Config{RequestPartHooks: []sdkhooks.RequestPartHook{appendReasoningPartHook{}}})
	call := affinityTestCall("provider-a:m", uniqueSessionID(t))
	ex.Backends = continuationSurfaceBackends(map[string][]aipapi.Event{
		"provider-a": {
			{Kind: aipapi.EventResponseStarted},
			{Kind: aipapi.EventMessageStarted},
			{Kind: aipapi.EventTextDelta, Delta: "answer"},
			{Kind: aipapi.EventResponseFinished},
		},
	})
	var capture continuationSurfaceCapture
	ctx := routing.WithContinuationSurfaceObserver(context.Background(), capture.observe)
	stream, err := ex.Execute(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	surface, ok := capture.last()
	if !ok {
		t.Fatal("no continuation surface observed")
	}
	if !surface.ProviderBound || len(surface.NativeRequirements) == 0 {
		t.Fatalf("surface = %+v, want hook-injected reasoning evidence provider-bound", surface)
	}
}

// reasoningItemThenErrorStream emits its events and then fails, modelling a
// backend that releases a complete native reasoning item and is then
// interrupted before any text output.
type reasoningItemThenErrorStream struct {
	events []aipapi.Event
	err    error
}

func (s *reasoningItemThenErrorStream) Recv(context.Context) (aipapi.Event, error) {
	if len(s.events) > 0 {
		ev := s.events[0]
		s.events = s.events[1:]
		return ev, nil
	}
	return aipapi.Event{}, s.err
}

func (s *reasoningItemThenErrorStream) Close() error { return nil }

func (s *reasoningItemThenErrorStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeCloseOnly}
}

// TestExecutorReleasedNativeReasoningItemCommitsAttemptBeforeReplacement
// proves content the client already received commits the attempt: a
// complete provider-native reasoning item released to the client must not
// be followed by a silent replacement attempt from another provider.
func TestExecutorReleasedNativeReasoningItemCommitsAttemptBeforeReplacement(t *testing.T) {
	t.Parallel()
	ex := runtime.TestExecutor()
	ex.Store = newTestB2BUAStore(t)
	ex.Bus = newTestHooksBus()
	ex.Rand = routing.NewSeededRng(1)
	reasoningItem := aipapi.Item{
		Kind: aipapi.ItemKindReasoning, Status: aipapi.ItemStatusCompleted,
		Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
			Dialect: aipapi.ReasoningDialectAnthropicThinkingV1, Text: "think", Signature: "sig",
		}},
	}
	caps := aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems, aipapi.CapabilityReasoningReplay)
	ex.Backends = map[string]execbackend.Backend{
		"provider-a": {
			Caps: caps,
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return &reasoningItemThenErrorStream{
					events: []aipapi.Event{
						{Kind: aipapi.EventResponseStarted},
						{Kind: aipapi.EventMessageStarted},
						{Kind: aipapi.EventItem, Item: &reasoningItem},
					},
					err: aipapi.RecoverablePreOutputError(errors.New("provider-a interrupted")),
				}, nil
			},
		},
		"provider-b": {
			Caps: caps,
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventTextDelta, Delta: "from-b"},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			},
		},
	}
	call := affinityTestCall("provider-a:m|provider-b:m", uniqueSessionID(t))
	stream, err := ex.Execute(context.Background(), call)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	collected, collectErr := aipapi.Collect(context.Background(), stream)
	if collectErr == nil {
		t.Fatalf("expected surfaced failure after released native reasoning item, got success with text %q", collected.Text.String())
	}
	if collected.Text.String() == "from-b" {
		t.Fatal("replacement provider output was released after a native reasoning item had already reached the client")
	}
}

func continuationSurfaceBackends(events map[string][]aipapi.Event) map[string]execbackend.Backend {
	out := make(map[string]execbackend.Backend, len(events))
	for id, evs := range events {
		id, evs := id, append([]aipapi.Event(nil), evs...)
		out[id] = execbackend.Backend{
			Caps: aipapi.NewBackendCaps(
				aipapi.CapabilityStreaming,
				aipapi.CapabilityOrderedItems,
				aipapi.CapabilityReasoningReplay,
			),
			ReplaySupport: aipapi.ReasoningReplaySupport{
				Dialects: []aipapi.ReasoningDialect{aipapi.ReasoningDialectOpenAIResponsesItemV1, aipapi.ReasoningDialectOpenResponsesItemV1},
			},
			DialectSupport: aipapi.DialectSupport{
				ItemDialects: []aipapi.DialectRequirement{
					{Kind: "item", Dialect: string(aipapi.ReasoningDialectOpenAIResponsesItemV1)},
					{Kind: "item", Dialect: string(aipapi.ReasoningDialectOpenResponsesItemV1)},
				},
			},
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return aipapi.NewFixedEventStream(append([]aipapi.Event(nil), evs...)), nil
			},
		}
	}
	return out
}
