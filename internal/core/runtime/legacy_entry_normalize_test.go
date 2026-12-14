package runtime_test

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/plugins/features/interleavedthinking"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func restoreCall(selector string) *aipapi.Call {
	return &aipapi.Call{
		ID:    "p5-restore",
		Route: aipapi.RouteIntent{Selector: selector},
		Items: []aipapi.Item{
			runtimeTextItem(aipapi.RoleAssistant, p5Visible),
			runtimeTextItem(aipapi.RoleUser, "follow-up"),
		},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: aipapi.DeliveryModeNonStreaming},
	}
}

func reasoningInItems(call aipapi.Call) bool {
	for _, item := range call.Items {
		if item.Kind == aipapi.ItemKindReasoning && item.Reasoning != nil && item.Reasoning.Reasoning != nil && item.Reasoning.Reasoning.Text == p5Thought {
			return true
		}
		for _, cp := range item.Content {
			if cp.Kind == aipapi.ContentPartReasoning && cp.Reasoning != nil && cp.Reasoning.Text == p5Thought {
				return true
			}
		}
	}
	return false
}

func TestReasoningPreservationRestoreReachesOpen(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		ordered bool
	}{
		{"ordered backend sees items reasoning", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var gotRestore aipapi.Call
			ex, parts := p5Executor(t, nil, func(ex *runtime.Executor) {
				be := p5ReplayBackend(func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					if call.ID == "p5-restore" {
						mu.Lock()
						gotRestore = call
						mu.Unlock()
					}
					return aipapi.NewFixedEventStream(p5ReasoningEvents(p5Visible)), nil
				})
				if tc.ordered {
					be.Caps = aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityReasoningReplay, aipapi.CapabilityOrderedItems)
					be.DialectSupport = aipapi.DialectSupport{
						ItemDialects: []aipapi.DialectRequirement{{Kind: "item", Dialect: string(aipapi.ReasoningDialectOpenAIChatTextV1)}},
					}
				}
				ex.Backends = map[string]execbackend.Backend{"be": be}
			})
			observe := p5ObserveCall()
			p5Collect(t, ex, observe)
			if len(mustSnapshot(t, parts, observe.Session.AuthoritativeSessionID)) < 1 {
				t.Fatal("observe must seed artifact")
			}
			restore := restoreCall("be:m")
			restore.Session.ResumeToken = observe.Session.ResumeToken
			restore.Session.AuthoritativeSessionID = observe.Session.AuthoritativeSessionID
			p5Collect(t, ex, restore)
			mu.Lock()
			got := gotRestore
			mu.Unlock()
			if tc.ordered {
				if !reasoningInItems(got) {
					t.Fatalf("ordered backend must see restored reasoning items, texts=%v", rpReasoningTexts(&got))
				}
			}
		})
	}
}

func TestInterleavedThinkerCallProjectsItemAuthority(t *testing.T) {
	t.Parallel()

	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var gotMu sync.Mutex
	var gotCall aipapi.Call
	capture := func(c aipapi.Call) {
		gotMu.Lock()
		gotCall = c
		gotMu.Unlock()
	}

	ex := runtime.TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(ex.Bus, extensions.SnapshotOptions{})
	ex.Rand = routing.NewSeededRng(2)
	ex.Backends = map[string]execbackend.Backend{
		"thinker-be": *interleavedBackend(
			aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools, aipapi.CapabilityOrderedItems),
			capture,
		),
		"unused-exec": recoverableInterleavedBackend(nil),
	}
	ex.InterleavedProcessor = runtime.NewTestInterleavedProcessor(t, interleavedthinking.Config{Instructions: "Think step by step and emit a memo."}, nil)

	call := &aipapi.Call{
		Route:        aipapi.RouteIntent{Selector: "[thinker]thinker-be:m^unused-exec:m"},
		Instructions: []aipapi.Message{{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("existing instruction")}}},
		Tools:        []aipapi.ToolDef{{Name: "search", Description: "search the web"}},
		ToolChoice:   aipapi.ToolChoice{Mode: aipapi.ToolChoiceAuto},
		Items:        []aipapi.Item{runtimeTextItem(aipapi.RoleUser, "plan this")},
		Invocation:   aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: aipapi.DeliveryModeNonStreaming},
	}
	stream, err := ex.Execute(context.Background(), call)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatalf("collect: %v", err)
	}
	gotMu.Lock()
	shaped := gotCall
	gotMu.Unlock()
	if len(shaped.Instructions) == 0 || !strings.Contains(textOf(shaped.Instructions[0]), "Think step by step") {
		t.Fatalf("thinker instructions must be prepended to envelope: %+v", shaped.Instructions)
	}
	foundExisting := false
	for _, ins := range shaped.Instructions {
		if strings.Contains(textOf(ins), "existing instruction") {
			foundExisting = true
		}
	}
	if !foundExisting {
		t.Fatalf("call Instructions must stay the separate envelope, got %+v", shaped.Instructions)
	}
	foundPlan := false
	for _, item := range shaped.Items {
		for _, cp := range item.Content {
			if cp.Text == "plan this" {
				foundPlan = true
			}
		}
	}
	if !foundPlan {
		t.Fatalf("thinker call must carry converted user item, got %+v", shaped.Items)
	}
}

func TestOrderedCallPassesThroughExecute(t *testing.T) {
	t.Parallel()
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var opens atomic.Int32
	ex := runtime.TestExecutor()
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(ex.Bus, extensions.SnapshotOptions{})
	ex.Rand = routing.NewSeededRng(3)
	ex.Backends = map[string]execbackend.Backend{
		"openai": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				opens.Add(1)
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventMessageStarted},
					{Kind: aipapi.EventTextDelta, Delta: "ok"},
					{Kind: aipapi.EventResponseFinished},
				}), nil
			},
		},
	}
	call := &aipapi.Call{
		Route: aipapi.RouteIntent{Selector: "openai:gpt-4"},
		Items: []aipapi.Item{runtimeTextItem(aipapi.RoleUser, "hi")},
	}
	before := append([]aipapi.Item(nil), call.Items...)
	stream, err := ex.Execute(context.Background(), call)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(context.Background(), stream); err != nil {
		t.Fatal(err)
	}
	if opens.Load() != 1 {
		t.Fatalf("opens: %d", opens.Load())
	}
	if !reflect.DeepEqual(before, call.Items) {
		t.Fatalf("already-ordered call items must pass through unchanged: before=%+v after=%+v", before, call.Items)
	}
}
