package adapter_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/adapter"
	testkit "github.com/aiproxer/aiproxer/internal/testkit/backendplugin"
	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func TestCompositionFixtures_DefaultToItemAuthority(t *testing.T) {
	call := testCall()
	if !call.HasItemAuthority() {
		t.Fatalf("ordinary connector fixture must use only ordered authority: %+v", call)
	}
	if len(call.Items) != 1 || call.Items[0].Kind != aipapi.ItemKindMessage || call.Items[0].Role != aipapi.RoleUser || len(call.Items[0].Content) != 1 || call.Items[0].Content[0].Text != "hi" {
		t.Fatalf("connector prompt changed: %+v", call.Items)
	}
}

func testCall() aipapi.Call {
	return aipapi.Call{
		ID:         "req-1",
		Session:    aipapi.SessionRef{ALegID: "aleg-1"},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIResponses},
		Items:      []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	}
}

func testCand() routing.AttemptCandidate {
	return routing.AttemptCandidate{
		Primary: routing.Primary{Backend: "fake", Model: "fake-model"},
		Key:     "fake:fake-model",
	}
}

func TestCapabilityInventoryCountFinalize(t *testing.T) {
	t.Parallel()
	fake := &testkit.FakeService{Mode: testkit.ModeValid}
	inst, err := fake.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "i1", FactoryKind: "fake",
		Negotiation:   backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems, EnabledFeatures: []string{backendplugin.FeatureOrderedItems}},
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true, MaxPendingEvents: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	profile, err := inst.Resolve(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	br := adapter.Build(inst, profile, adapter.Options{
		InstanceID: "i1", RoutePrefixes: []string{"fake"}, EnforcesMaxOutput: true,
	})
	be := br.Backend
	if _, ok := be.Caps[aipapi.CapabilityStreaming]; !ok {
		t.Fatal("missing streaming cap")
	}
	if be.ResolveCaps == nil || be.ResolveTransportCaps == nil {
		t.Fatal("expected resolve seams")
	}
	caps := be.ResolveTransportCaps(context.Background(), testCall(), testCand())
	if !caps.Supports(aipapi.OperationOpenAIResponses, aipapi.TransportModeStreaming) {
		t.Fatal("transport caps must derive from profile+call operation")
	}
	if be.TransportCaps != nil {
		t.Fatal("static transport caps must not invent operations")
	}
	if be.ModelInventory == nil {
		t.Fatal("expected inventory")
	}
	if be.ProviderCounter == nil {
		t.Fatal("expected counter")
	}
	if be.FinalizeBilling == nil {
		t.Fatal("expected billing")
	}
	count, err := be.ProviderCounter.CountCall(context.Background(), accountingapp.CountCallInput{
		Backend: "fake", Model: "fake-model", CallID: "req-1", Call: partsItemCall(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if count.InputTokens != 1 {
		t.Fatalf("InputTokens=%d want 1: the connector must count the caller's message", count.InputTokens)
	}
	if count.TotalTokensPresent {
		t.Fatal("must not invent TotalTokens from InputTokens")
	}
	_ = be.Open
	_ = br.Cleanup()
}

// countPayloadCall is a canonical item-authority call whose payload is large
// enough that an empty invocation cannot be mistaken for it: instructions,
// three messages and a tool definition.
func countPayloadCall() aipapi.Call {
	return aipapi.Call{
		ID: "req-1", Session: aipapi.SessionRef{ALegID: "aleg-1"},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIResponses},
		Instructions: []aipapi.Message{{
			Role:  aipapi.RoleSystem,
			Parts: []aipapi.Part{aipapi.TextPart("be brief")},
		}},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "msg-1", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "msg-2", Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}},
			{Kind: aipapi.ItemKindMessage, ID: "msg-3", Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "and now?"}}},
		},
		Tools: []aipapi.ToolDef{{Name: "weather", Parameters: []byte(`{"type":"object"}`)}},
	}
}

// TestProviderCounterCountCall_CarriesCallerPayload is the regression for a
// count bridge that dropped its input and asked the connector about an empty
// invocation. Oracle: the testkit fake counts Invocation.Messages, and the
// capturing session proves instructions/tools/model reach the connector too.
func TestProviderCounterCountCall_CarriesCallerPayload(t *testing.T) {
	t.Parallel()
	call := countPayloadCall()

	fake := &testkit.FakeService{Mode: testkit.ModeValid}
	inst, err := fake.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "count-payload", FactoryKind: "fake",
		Negotiation:   backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems, EnabledFeatures: []string{backendplugin.FeatureOrderedItems}},
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true, MaxPendingEvents: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	profile, err := inst.Resolve(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	br := adapter.Build(inst, profile, adapter.Options{
		InstanceID: "count-payload", Negotiation: backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems, EnabledFeatures: []string{backendplugin.FeatureOrderedItems}},
	})
	t.Cleanup(func() { _ = br.Cleanup() })

	res, err := br.Backend.ProviderCounter.CountCall(context.Background(), accountingapp.CountCallInput{
		Backend: "fake", Model: "fake-model", CallID: call.ID, Call: call,
	})
	if err != nil {
		t.Fatalf("CountCall: %v", err)
	}
	if res.InputTokens != 3 {
		t.Fatalf("InputTokens=%d want 3: the connector must see all three messages", res.InputTokens)
	}
	if res.OutputTokens != 0 || res.TotalTokensPresent {
		t.Fatalf("provider count must not invent output/total evidence: %+v", res)
	}

	capture := &capturingCounterSession{}
	captured := adapter.Build(capture, backendplugin.ResolvedProfile{
		Capabilities:        backendplugin.CapabilitySummary{Streaming: true},
		SupportsCountTokens: true,
	}, adapter.Options{InstanceID: "count-shape", Negotiation: orderedNegotiation()})
	t.Cleanup(func() { _ = captured.Cleanup() })

	if _, err := captured.Backend.ProviderCounter.CountCall(context.Background(), accountingapp.CountCallInput{
		Backend: "fake", Model: "fake-model", CallID: call.ID, Call: call,
	}); err != nil {
		t.Fatalf("CountCall: %v", err)
	}
	got := capture.request
	if got.InstanceID != "count-shape" {
		t.Fatalf("InstanceID=%q", got.InstanceID)
	}
	if got.ModelID != "fake-model" {
		t.Fatalf("ModelID=%q", got.ModelID)
	}
	inv := got.Invocation
	if inv.RequestID != "req-1" || inv.ALegID != "aleg-1" {
		t.Fatalf("invocation identity lost: %+v", inv)
	}
	if inv.CanonicalModelID != "fake-model" || inv.NativeModelID != "fake-model" {
		t.Fatalf("invocation model lost: %+v", inv)
	}
	if len(inv.Instructions) != 1 || inv.Instructions[0].Parts[0].Text == nil || *inv.Instructions[0].Parts[0].Text != "be brief" {
		t.Fatalf("instructions lost: %+v", inv.Instructions)
	}
	if len(inv.Items) != 3 {
		t.Fatalf("Items=%d want 3", len(inv.Items))
	}
	if len(inv.Tools) != 1 || inv.Tools[0].Name != "weather" {
		t.Fatalf("tools lost: %+v", inv.Tools)
	}
}

func TestProviderCounterCountCall_MaterializesBlobWithStreamingNegotiation(t *testing.T) {
	t.Parallel()
	blob, withdraw := blobfixture.New(t, "count this spilled text")
	defer withdraw()
	call := partsItemCall()
	call.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
	capture := &capturingCounterSession{}
	br := adapter.Build(capture, backendplugin.ResolvedProfile{SupportsCountTokens: true}, adapter.Options{
		InstanceID: "count-blob", Negotiation: backendplugin.Negotiation{
			Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorStreamingBlobs,
			EnabledFeatures: []string{backendplugin.FeatureOrderedItems, backendplugin.FeatureStreamingBlobs},
		},
	})
	t.Cleanup(func() { _ = br.Cleanup() })
	if _, err := br.Backend.ProviderCounter.CountCall(t.Context(), accountingapp.CountCallInput{Backend: "fake", Model: "fake-model", Call: call}); err != nil {
		t.Fatal(err)
	}
	got, err := backendplugin.CallFromInvocation(capture.request.Invocation)
	if err != nil {
		t.Fatal(err)
	}
	if text := got.Items[0].Content[0].Text; text != "count this spilled text" {
		t.Fatalf("count received %q", text)
	}
}

// TestProviderCounterCountCall_RespectsCallerDeadline pins the counting budget
// contract: the accounting service already applies accounting.count_timeout, so
// the adapter metadata timeout may only bound direct callers without a deadline.
func TestProviderCounterCountCall_RespectsCallerDeadline(t *testing.T) {
	t.Parallel()

	capture := &capturingCounterSession{}
	br := adapter.Build(capture, backendplugin.ResolvedProfile{
		Capabilities:        backendplugin.CapabilitySummary{Streaming: true},
		SupportsCountTokens: true,
	}, adapter.Options{InstanceID: "count-deadline", MetadataTimeout: 5 * time.Second, Negotiation: orderedNegotiation()})
	t.Cleanup(func() { _ = br.Cleanup() })
	counter := br.Backend.ProviderCounter
	call := countPayloadCall()

	count := func(ctx context.Context) {
		t.Helper()
		if _, err := counter.CountCall(ctx, accountingapp.CountCallInput{
			Backend: "fake", Model: "fake-model", CallID: call.ID, Call: call,
		}); err != nil {
			t.Fatalf("CountCall: %v", err)
		}
	}

	// A longer caller deadline is forwarded unchanged.
	parent, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	wantDeadline, _ := parent.Deadline()
	count(parent)
	if !capture.hasDeadline || !capture.deadline.Equal(wantDeadline) {
		t.Fatalf("count deadline = %v (present=%v), want exactly caller deadline %v", capture.deadline, capture.hasDeadline, wantDeadline)
	}

	// A deadline-free caller still gets the bounded metadata fallback.
	before := time.Now()
	count(context.Background())
	if !capture.hasDeadline {
		t.Fatal("deadline-free caller received no metadata fallback deadline")
	}
	if earliest := before.Add(5*time.Second - time.Second); capture.deadline.Before(earliest) {
		t.Fatalf("fallback deadline %v earlier than %v", capture.deadline, earliest)
	}
	if latest := time.Now().Add(5*time.Second + time.Second); capture.deadline.After(latest) {
		t.Fatalf("fallback deadline %v later than %v", capture.deadline, latest)
	}

	// A shorter caller deadline is not lengthened.
	shortParent, shortCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer shortCancel()
	shortDeadline, _ := shortParent.Deadline()
	count(shortParent)
	if !capture.hasDeadline || !capture.deadline.Equal(shortDeadline) {
		t.Fatalf("count deadline = %v, want exactly shorter caller deadline %v", capture.deadline, shortDeadline)
	}
}

// TestProviderCounter_NonCallKindsAreExplicitlyUnsupported pins the honest
// boundary: the backend-plugin count ABI counts an invocation's input tokens,
// so text/output counting must fall back to the local tokenizer instead of
// returning provider input-token evidence for non-input content.
func TestProviderCounter_NonCallKindsAreExplicitlyUnsupported(t *testing.T) {
	t.Parallel()
	fake := &testkit.FakeService{Mode: testkit.ModeValid}
	inst, err := fake.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "count-kinds", FactoryKind: "fake",
		Negotiation:   backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems, EnabledFeatures: []string{backendplugin.FeatureOrderedItems}},
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true, MaxPendingEvents: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	profile, err := inst.Resolve(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	br := adapter.Build(inst, profile, adapter.Options{InstanceID: "count-kinds"})
	t.Cleanup(func() { _ = br.Cleanup() })
	counter := br.Backend.ProviderCounter

	for _, kind := range []accountingapp.CountKind{accountingapp.CountKindText, accountingapp.CountKindOutput} {
		support := counter.SupportsCount(context.Background(), accountingapp.ProviderCountInput{
			Backend: "fake", Model: "fake-model", Kind: kind,
		})
		if support.Status != accountingapp.SupportStatusUnsupported {
			t.Fatalf("kind %q support=%+v want unsupported", kind, support)
		}
		if support.Message == "" {
			t.Fatalf("kind %q must explain why it is unsupported", kind)
		}
	}
	if got := counter.SupportsCount(context.Background(), accountingapp.ProviderCountInput{
		Backend: "fake", Model: "fake-model", Kind: accountingapp.CountKindCall,
	}); got.Status != accountingapp.SupportStatusSupported {
		t.Fatalf("call support=%+v want supported", got)
	}

	text, err := counter.CountText(context.Background(), accountingapp.CountTextInput{Model: "fake-model", Text: "hello"})
	if !errors.Is(err, accountingapp.ErrProviderUnsupported) {
		t.Fatalf("CountText err=%v want ErrProviderUnsupported (result %+v)", err, text)
	}
	output, err := counter.CountOutput(context.Background(), accountingapp.CountOutputInput{Model: "fake-model", Text: "hello"})
	if !errors.Is(err, accountingapp.ErrProviderUnsupported) {
		t.Fatalf("CountOutput err=%v want ErrProviderUnsupported (result %+v)", err, output)
	}
}

// TestProviderCounterCountCall_EmptyCallFailsExplicitly keeps empty input from
// becoming fabricated authoritative evidence: with no countable content the
// connector is never asked, and the caller gets an error to fall back on.
func TestProviderCounterCountCall_EmptyCallFailsExplicitly(t *testing.T) {
	t.Parallel()
	capture := &capturingCounterSession{}
	br := adapter.Build(capture, backendplugin.ResolvedProfile{
		Capabilities:        backendplugin.CapabilitySummary{Streaming: true},
		SupportsCountTokens: true,
	}, adapter.Options{InstanceID: "count-empty"})
	t.Cleanup(func() { _ = br.Cleanup() })

	res, err := br.Backend.ProviderCounter.CountCall(context.Background(), accountingapp.CountCallInput{
		Backend: "fake", Model: "fake-model", CallID: "req-empty",
		Call: aipapi.Call{ID: "req-empty", Session: aipapi.SessionRef{ALegID: "aleg-1"}},
	})
	if err == nil {
		t.Fatalf("empty call must not yield provider evidence: %+v", res)
	}
	if !errors.Is(err, backendplugin.ErrInvalidInvocation) {
		t.Fatalf("err=%v want ErrInvalidInvocation", err)
	}
	if res.InputTokens != 0 || res.OutputTokens != 0 || res.TotalTokensPresent {
		t.Fatalf("failed count must return zero evidence: %+v", res)
	}
	if capture.calls != 0 {
		t.Fatalf("connector calls=%d want 0", capture.calls)
	}
}

func TestStream_AcceptedDoesNotCommit_PrePostOutput(t *testing.T) {
	t.Parallel()
	fake := &testkit.FakeService{Mode: testkit.ModeValid}
	inst, err := fake.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "i2", FactoryKind: "fake",
		Negotiation:   backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, EnabledFeatures: []string{backendplugin.FeatureOrderedItems}},
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true, MaxPendingEvents: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	profile, _ := inst.Resolve(context.Background(), nil)
	br := adapter.Build(inst, profile, adapter.Options{InstanceID: "i2"})
	stream, err := openCandidate(context.Background(), br.Backend, testCall(), testCand())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })

	var sawText bool
	for {
		ev, err := stream.Recv(context.Background())
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == aipapi.EventTextDelta {
			sawText = true
			if !aipapi.OutputCommitted(ev) {
				t.Fatal("text should commit")
			}
		}
		if ev.Kind == aipapi.EventUsageDelta && aipapi.OutputCommitted(ev) {
			t.Fatal("usage must not commit")
		}
	}
	if !sawText {
		t.Fatal("expected text delta from fake")
	}
	ms, ok := stream.(interface {
		OutputCommitted() bool
		Attempts() int64
	})
	if !ok {
		t.Fatal("stream missing instrumentation")
	}
	if !ms.OutputCommitted() {
		t.Fatal("expected committed")
	}
	if ms.Attempts() != 1 {
		t.Fatalf("attempts=%d", ms.Attempts())
	}
}

func TestPostOutput_NoReplay(t *testing.T) {
	t.Parallel()
	fake := &testkit.FakeService{Mode: testkit.ModeCommitThenFail}
	inst, err := fake.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "i3", FactoryKind: "fake",
		Negotiation:   backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, EnabledFeatures: []string{backendplugin.FeatureOrderedItems}},
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	profile, _ := inst.Resolve(context.Background(), nil)
	var invalidated bool
	br := adapter.Build(inst, profile, adapter.Options{
		InstanceID:           "i3",
		InvalidateGeneration: func() { invalidated = true },
	})
	stream, err := openCandidate(context.Background(), br.Backend, testCall(), testCand())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	ev, err := stream.Recv(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != aipapi.EventTextDelta || !aipapi.OutputCommitted(ev) {
		t.Fatalf("expected committed text, got %+v", ev)
	}
	_, err = stream.Recv(context.Background())
	if err == nil || errors.Is(err, io.EOF) {
		t.Fatal("expected post-output classified failure")
	}
	var ce *adapter.ClassifiedError
	if !errors.As(err, &ce) {
		t.Fatalf("%T %v", err, err)
	}
	if !ce.OutputCommitted || ce.Retryable {
		t.Fatalf("%+v", ce)
	}
	ms, ok := stream.(interface{ Attempts() int64 })
	if !ok {
		t.Fatalf("stream %T missing Attempts", stream)
	}
	if ms.Attempts() != 1 {
		t.Fatalf("host must not restart: attempts=%d", ms.Attempts())
	}
	if !invalidated {
		t.Fatal("expected generation invalidation callback")
	}
}

func TestUnadvertisedOptionalNil(t *testing.T) {
	t.Parallel()
	sess := &minimalSession{}
	profile := backendplugin.ResolvedProfile{
		Capabilities: backendplugin.CapabilitySummary{Streaming: true},
	}
	br := adapter.Build(sess, profile, adapter.Options{InstanceID: "m"})
	if br.Backend.ModelInventory != nil || br.Backend.ProviderCounter != nil || br.Backend.FinalizeBilling != nil {
		t.Fatal("unadvertised seams must stay nil")
	}
	if br.Backend.ResolveReplaySupport != nil {
		t.Fatal("replay seam only when advertised")
	}
}

func TestBuild_PooledLifecycleCallbacksRemainNil(t *testing.T) {
	t.Parallel()
	br := adapter.Build(minimalSession{}, backendplugin.ResolvedProfile{}, adapter.Options{InstanceID: "pool-compatible"})
	t.Cleanup(func() { _ = br.Cleanup() })

	tests := []struct {
		name  string
		isSet func(execbackend.Backend) bool
	}{
		{name: "Close", isSet: func(be execbackend.Backend) bool { return be.Close != nil }},
		{name: "Start", isSet: func(be execbackend.Backend) bool { return be.Start != nil }},
		{name: "Stop", isSet: func(be execbackend.Backend) bool { return be.Stop != nil }},
		{name: "CleanupIdleTransports", isSet: func(be execbackend.Backend) bool {
			return be.CleanupIdleTransports != nil
		}},
		{name: "PreflightCapability", isSet: func(be execbackend.Backend) bool {
			return be.PreflightCapability != nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.isSet(br.Backend) {
				t.Fatalf("adapter.Build returned %s callback; standard executable adapters must remain pool-compatible", tt.name)
			}
		})
	}
}

func TestInvocationFromCall_Validates(t *testing.T) {
	t.Parallel()
	inv, err := adapter.InvocationFromCall(partsItemCall(), testCand(), orderedNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	if inv.CanonicalModelID != "fake-model" || inv.BLegID != "fake:fake-model" {
		t.Fatalf("%+v", inv)
	}
	if len(inv.Items) != 1 || inv.Items[0].Content[0].Text == nil {
		t.Fatalf("%+v", inv)
	}
}

func TestOrderedItemAuthorityCapabilityNoNetwork_rejectsMajor1BeforeConfigure(t *testing.T) {
	t.Parallel()

	fake := &testkit.FakeService{Mode: testkit.ModeValid}
	inst, err := fake.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "ord-old", FactoryKind: "fake",
		Negotiation: backendplugin.Negotiation{
			Compatible: true, NegotiatedMajor: 1, PluginMajor: 1, NegotiatedMinor: 1,
			EnabledFeatures: []string{backendplugin.FeatureOrderedItems},
		},
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true, MaxPendingEvents: 8},
	})
	if inst != nil {
		t.Fatalf("major-1 configure must create no instance: %#v", inst)
	}
	if !errors.Is(err, backendplugin.ErrIncompatibleMajor) {
		t.Fatalf("configure err=%v, want typed ErrIncompatibleMajor", err)
	}
	if fake.ExecuteCount.Load() != 0 {
		t.Fatalf("ExecuteCount=%d want 0", fake.ExecuteCount.Load())
	}
}

func TestOrderedItemAuthorityCapabilityNoNetwork_executesViaAdapterSession(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		ID:         "req-ordered",
		Session:    aipapi.SessionRef{ALegID: "aleg-1"},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenResponsesCreate},
		Items: []aipapi.Item{
			{Kind: aipapi.ItemKindItemReference, ID: "ref-1", Status: aipapi.ItemStatusCompleted, Reference: &aipapi.ItemReference{ID: "prev"}},
			{Kind: aipapi.ItemKindReasoning, ID: "rs-1", Status: aipapi.ItemStatusCompleted, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectOpenAIChatTextV1, Text: "chain",
			}}},
			{
				Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
				Content: []aipapi.ContentPart{
					{Kind: aipapi.ContentPartJSON, Text: `{"k":1}`},
					{Kind: aipapi.ContentPartToolResult, Text: "72F"},
				},
			},
		},
	}
	fake := &testkit.FakeService{Mode: testkit.ModeValid}
	neg := backendplugin.Negotiation{
		Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems,
		EnabledFeatures: []string{backendplugin.FeatureOrderedItems},
	}
	inst, err := fake.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "ord-new", FactoryKind: "fake",
		Negotiation:   neg,
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true, MaxPendingEvents: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
	profile, err := inst.Resolve(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	br := adapter.Build(inst, profile, adapter.Options{InstanceID: "ord-new", Negotiation: neg})
	stream, err := br.Backend.Open(context.Background(), call, testCand())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	var sawText bool
	for {
		ev, err := stream.Recv(context.Background())
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == aipapi.EventTextDelta {
			sawText = true
		}
	}
	if fake.ExecuteCount.Load() != 1 {
		t.Fatalf("ExecuteCount=%d", fake.ExecuteCount.Load())
	}
	if !sawText {
		t.Fatal("expected text delta from fake Execute path")
	}
	if fake.LastStartInvocation == nil || len(fake.LastStartInvocation.Items) == 0 {
		t.Fatal("expected ordered item invocation at Execute")
	}
	if fake.LastStartCall == nil || len(fake.LastStartCall.Items) != 3 {
		t.Fatalf("reconstructed call=%#v", fake.LastStartCall)
	}
	_ = br.Cleanup()
}

func TestOrderedItemAuthorityCapabilityNoNetwork_rejectsWithoutOrderedFeature(t *testing.T) {
	t.Parallel()

	fake := &testkit.FakeService{Mode: testkit.ModeValid}
	inst, err := fake.Configure(context.Background(), backendplugin.ConfigureRequest{
		InstanceID: "ord-m2", FactoryKind: "fake",
		Negotiation: backendplugin.Negotiation{
			Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2,
			NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems,
		},
		RuntimePolicy: backendplugin.RuntimePolicy{DisableTransportRetries: true, MaxPendingEvents: 8},
	})
	if inst != nil {
		t.Fatalf("v2-without-ordered configure must create no instance: %#v", inst)
	}
	if !errors.Is(err, backendplugin.ErrMajor2OrderedItemsRequired) {
		t.Fatalf("configure err=%v, want ErrMajor2OrderedItemsRequired", err)
	}
	if fake.ExecuteCount.Load() != 0 {
		t.Fatalf("ExecuteCount=%d want 0", fake.ExecuteCount.Load())
	}
}

type minimalSession struct{}

func (minimalSession) Resolve(context.Context, *string) (backendplugin.ResolvedProfile, error) {
	return backendplugin.ResolvedProfile{}, nil
}

func (minimalSession) ListModels(context.Context, uint32) (backendplugin.ListModelsResponse, error) {
	return backendplugin.ListModelsResponse{}, nil
}
func (minimalSession) Execute(backendplugin.ExecuteStream) error { return nil }
func (minimalSession) Close(context.Context) error               { return nil }

// capturingCounterSession records the exact count request the bridge sends to
// the connector boundary, so a payload that never leaves the adapter is visible.
type capturingCounterSession struct {
	minimalSession
	request     backendplugin.CountTokensRequest
	calls       int
	deadline    time.Time
	hasDeadline bool
}

func (s *capturingCounterSession) CountTokens(ctx context.Context, req backendplugin.CountTokensRequest) (backendplugin.CountTokensResponse, error) {
	s.request = req
	s.calls++
	s.deadline, s.hasDeadline = ctx.Deadline()
	n := int64(len(req.Invocation.Items))
	return backendplugin.CountTokensResponse{
		InputTokens: &n,
		Presence:    backendplugin.UsagePresence{InputTokens: true},
	}, nil
}
