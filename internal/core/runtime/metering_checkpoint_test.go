package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingstream "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/streamusage"
	"github.com/aiproxer/aiproxer/internal/core/workspace"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openresponsescompat"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	aipworkspace "github.com/aiproxer/aiproxer/pkg/aipsdk/workspace"
)

type mutateSubmitHook struct{}

func (mutateSubmitHook) AcceptsContentBlobs() bool { return true }

func (mutateSubmitHook) ID() string                        { return "mutate_submit" }
func (mutateSubmitHook) Order() int                        { return 0 }
func (mutateSubmitHook) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailClosed }
func (mutateSubmitHook) Handle(_ context.Context, call *aipapi.Call, _ *sdkhooks.SubmitMeta) (sdkhooks.SubmitDecision, error) {
	if call != nil && len(call.Items) > 0 && len(call.Items[0].Content) > 0 {
		call.Items[0].Content[0].Text = "after-submit"
	} else if call != nil && len(call.Messages) > 0 && len(call.Messages[0].Parts) > 0 {
		call.Messages[0].Parts[0].Text = "after-submit"
	} else if call != nil && call.HasItemAuthority() {
		call.Items = append(call.Items, aipapi.Item{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleDeveloper,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "after-submit"}},
		})
	}
	return sdkhooks.SubmitDecision{}, nil
}

func TestPrepareSubmitAndALeg_capturesFrontendIngressBeforeSubmit(t *testing.T) {
	t.Parallel()
	b2, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	memSS := memory.New(memory.Options{SimulateDurable: true})
	mgr := testSecureManager(t, memSS, b2)
	snap := extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{
		Workspace: workspace.NewResolverChain([]aipworkspace.Resolver{voidWS{}}),
	})
	ex := setSecureSessionDenialMapper(TestExecutor())
	ex.Store = b2
	ex.Bus = hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{mutateSubmitHook{}}})
	ex.RuntimeSnapshot = snap
	ex.SecureSession = mgr
	ex.Now = func() time.Time { return time.Unix(1700, 0) }

	ctx := execview.WithPrincipal(context.Background(), execview.PrincipalView{ID: "user-z"})
	call := &aipapi.Call{
		ID:    "req-fe-ingress",
		Items: []aipapi.Item{textMessageItem(aipapi.RoleUser, "before-submit")},
	}
	beforeSubmit := aipapi.CloneCall(*call)
	_, baseline, _, _, outCtx, err := ex.prepareSubmitAndALeg(ctx, ex.Bus, call)
	if err != nil {
		t.Fatal(err)
	}
	holder := meteringHolderFrom(outCtx)
	if holder == nil || holder.FrontendIngress == nil {
		t.Fatal("expected frontend ingress checkpoint on context")
	}
	fe := holder.FrontendIngress
	if fe.Public.Boundary != metering.BoundaryFrontendIngress {
		t.Fatalf("boundary=%q", fe.Public.Boundary)
	}
	if fe.Public.Correlation.RequestID != beforeSubmit.ID {
		t.Fatalf("FE ingress request identity=%q want %q", fe.Public.Correlation.RequestID, beforeSubmit.ID)
	}
	if got, ok := checkpoint.QuantityComponentValue(fe.Public.Quantities, metering.ComponentRequest); !ok || got != 1 {
		t.Fatalf("FE ingress request quantity=%d present=%t", got, ok)
	}
	if fe.Billable != (checkpoint.BillableFreeze{}) {
		t.Fatalf("inline frontend capture must not compute an unconsumed proof: %+v", fe.Billable)
	}
	if baseline.Items[0].Content[0].Text != "after-submit" {
		t.Fatalf("post-submit baseline=%q want after-submit", baseline.Items[0].Content[0].Text)
	}
}

func TestMeteringCheckpoint_OrderedReasoningRemainsExecutable(t *testing.T) {
	t.Parallel()
	const dialect = aipapi.ReasoningDialectOpenAIResponsesItemV1
	for _, tc := range []struct {
		name      string
		reasoning aipapi.ReasoningPart
	}{
		{"empty summary", aipapi.ReasoningPart{Dialect: dialect, Text: "history", Summary: json.RawMessage{}}},
		{"empty content and opaque", aipapi.ReasoningPart{Dialect: dialect, Text: "history", Content: json.RawMessage{}, Opaque: json.RawMessage{}}},
		{"encrypted bytes without presence", aipapi.ReasoningPart{Dialect: dialect, Text: "history", EncryptedContent: json.RawMessage(`unused`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := &aipapi.Call{
				ID: "ordered-reasoning", Route: aipapi.RouteIntent{Selector: "test:model"},
				Items: []aipapi.Item{
					{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "first"}}},
					{Kind: aipapi.ItemKindReasoning, Reasoning: &aipapi.ReasoningItem{Reasoning: &tc.reasoning}},
					{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "continue"}}},
				},
			}
			if err := call.Validate(); err != nil {
				t.Fatalf("fixture must pass canonical validation: %v", err)
			}
			if _, err := openresponses.EncodeRequest(*call); err != nil {
				t.Fatalf("fixture must be representable by OpenResponses: %v", err)
			}
			ex := TestExecutor()
			ex.Bus = hooks.New(hooks.Config{})
			store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ex.Store = store
			opened := false
			ex.Backends = map[string]execbackend.Backend{
				"test": {
					Caps:          aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems, aipapi.CapabilityReasoningReplay),
					ReplaySupport: aipapi.ReasoningReplaySupport{Dialects: []aipapi.ReasoningDialect{dialect}},
					Open: func(_ context.Context, actual aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
						opened = true
						if _, err := openresponses.EncodeRequest(actual); err != nil {
							return nil, err
						}
						return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventResponseFinished}}), nil
					},
				},
			}
			ctx := execctx.WithDetachedSession(t.Context(), execctx.DetachedSession{})
			stream, err := ex.Execute(ctx, call)
			if err != nil {
				t.Fatalf("valid encodable ordered call must reach backend Open: %v", err)
			}
			if _, err := aipapi.Collect(ctx, stream); err != nil {
				t.Fatal(err)
			}
			if !opened {
				t.Fatal("backend not opened")
			}
		})
	}
}

type checkpointCustomerCounter struct{ stubStreamCounter }

func (c checkpointCustomerCounter) CountCall(_ context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
	if len(in.Call.Items) > 0 && in.Call.Items[0].Content[0].Text == "before-submit" {
		return accountingapp.CountResult{InputTokens: 71}, nil
	}
	if in.Call.PreviousResponseID == "parent" && len(in.Call.Items) == 0 && len(in.Call.Messages) == 0 {
		return accountingapp.CountResult{InputTokens: 3}, nil
	}
	return accountingapp.CountResult{InputTokens: 19}, nil
}

func TestMeteringCheckpoint_EmptyContinuationCustomerUsageRemainsPreSubmit(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := setSecureSessionDenialMapper(TestExecutor())
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{mutateSubmitHook{}}})
	ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{
		Workspace: workspace.NewResolverChain([]aipworkspace.Resolver{voidWS{}}),
	})
	ex.SecureSession = testSecureManager(t, memory.New(memory.Options{SimulateDurable: true}), store)
	ex.StreamUsage = accountingstream.New(&checkpointCustomerCounter{stubStreamCounter{output: accountingapp.CountResult{OutputTokens: 2}}}, accountingstream.Config{})
	rec := &recordingMeter{}
	ex.MeteringRecorder = rec
	ex.Backends = map[string]execbackend.Backend{
		"test": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems), Open: func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			if call.PreviousResponseID != "parent" || len(call.Items) != 1 || call.Items[0].Role != aipapi.RoleDeveloper ||
				len(call.Items[0].Content) != 1 || call.Items[0].Content[0].Text != "after-submit" {
				t.Error("backend did not receive the continuation with the submit-hook item")
			}
			return aipapi.NewFixedEventStream([]aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventMessageStarted},
				{Kind: aipapi.EventTextDelta, Delta: "ok"},
				{Kind: aipapi.EventResponseFinished},
			}), nil
		}},
	}
	ctx := execview.WithPrincipal(t.Context(), execview.PrincipalView{ID: "user-z"})
	stream, err := ex.Execute(ctx, &aipapi.Call{
		Route: aipapi.RouteIntent{Selector: "test:model"},
		Items: []aipapi.Item{}, PreviousResponseID: "parent",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(ctx, stream); err != nil {
		t.Fatal(err)
	}
	for _, fact := range rec.facts {
		if fact.Boundary == metering.BoundaryFrontendEgress {
			if n, ok := checkpoint.QuantityComponentValue(fact.Quantities, metering.ComponentInputToken); !ok || n != 3 {
				t.Fatalf("customer usage input = %d, present = %t; want empty continuation count 3", n, ok)
			}
			return
		}
	}
	t.Fatal("expected frontend egress fact")
}

func TestMeteringCheckpoint_DetachedCustomerUsageRemainsPreSubmit(t *testing.T) {
	t.Parallel()
	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := TestExecutor()
	ex.Store = store
	ex.Bus = hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{mutateSubmitHook{}}})
	ex.StreamUsage = accountingstream.New(&checkpointCustomerCounter{stubStreamCounter{output: accountingapp.CountResult{OutputTokens: 2}}}, accountingstream.Config{})
	rec := &recordingMeter{}
	ex.MeteringRecorder = rec
	ex.Backends = map[string]execbackend.Backend{
		"test": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems), Open: func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			if got := call.Items[0].Content[0].Text; got != "after-submit" {
				t.Errorf("backend got %q; want post-submit call", got)
			}
			return aipapi.NewFixedEventStream([]aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventMessageStarted},
				{Kind: aipapi.EventTextDelta, Delta: "ok"},
				{Kind: aipapi.EventResponseFinished},
			}), nil
		}},
	}
	ctx := execctx.WithDetachedSession(t.Context(), execctx.DetachedSession{})
	stream, err := ex.Execute(ctx, &aipapi.Call{
		ID: "test-detached-metering", Route: aipapi.RouteIntent{Selector: "test:model"},
		Items: []aipapi.Item{textMessageItem(aipapi.RoleUser, "before-submit")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(ctx, stream); err != nil {
		t.Fatal(err)
	}
	for _, fact := range rec.facts {
		if fact.Boundary == metering.BoundaryFrontendEgress {
			if n, ok := checkpoint.QuantityComponentValue(fact.Quantities, metering.ComponentInputToken); !ok || n != 71 {
				t.Fatalf("customer usage input = %d, present = %t; want pre-submit count 71", n, ok)
			}
			return
		}
	}
	t.Fatal("expected frontend egress fact")
}

type customOutputSource string

func (s customOutputSource) Len() int64       { return int64(len(s)) }
func (s customOutputSource) SHA256() [32]byte { return sha256.Sum256([]byte(s)) }
func (s customOutputSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(s))), nil
}

func TestMeteringCheckpoint_OrderedCustomOutputReachesHTTPBackend(t *testing.T) {
	const padded = "\u00a0\"output\"\u00a0"
	for _, tc := range []struct {
		name, payload string
		blob          bool
	}{
		{"padded inline", padded, false},
		{"unpadded blob", `"output"`, true},
		{"padded blob", padded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := &aipapi.ToolResultItem{CallID: "invocation"}
			if tc.blob {
				var err error
				result.CustomOutputBlob, err = aipapi.NewContentBlob(customOutputSource(tc.payload))
				if err != nil {
					t.Fatal(err)
				}
			} else {
				result.CustomOutput = json.RawMessage(tc.payload)
			}
			user := func(text string) aipapi.Item {
				return aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}
			}
			call := &aipapi.Call{
				ID: "ordered-custom-output", Route: aipapi.RouteIntent{Selector: "test:model"},
				Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenResponsesCreate, DeliveryMode: aipapi.DeliveryModeNonStreaming},
				Items: []aipapi.Item{
					user("first"),
					{Kind: aipapi.ItemKindToolCall, ToolCall: toolCallFixture("invocation", "tool", json.RawMessage(`{}`))},
					{Kind: aipapi.ItemKindToolResult, ToolResult: result},
					user("next"),
				},
			}
			if err := call.Validate(); err != nil {
				t.Fatalf("fixture must pass canonical validation: %v", err)
			}
			requests := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				select {
				case requests <- string(data):
				default:
					t.Error("unexpected second HTTP request")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"resp_test","object":"response","created_at":1719900000,"status":"completed","model":"model","output":[{"type":"message","id":"msg_out","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":5,"output_tokens":7,"total_tokens":12}}`)
			}))
			defer srv.Close()
			be := openresponsescompat.NewBackend(openresponsescompat.BackendSpec{
				ID: "test", BaseURL: srv.URL, HTTPClient: srv.Client(),
				Caps:           aipapi.NewBackendCaps(aipapi.CapabilityOrderedItems, aipapi.CapabilityStreaming, aipapi.CapabilityTools, aipapi.CapabilityCustomTools),
				DialectSupport: aipapi.DialectSupport{ItemDialects: []aipapi.DialectRequirement{{Kind: "item", Dialect: openresponsescompat.DefaultItemDialect}}},
			})
			ex := TestExecutor()
			ex.Bus = hooks.New(hooks.Config{})
			var err error
			ex.Store, err = b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ex.Backends = map[string]execbackend.Backend{"test": be}
			ctx := execctx.WithDetachedSession(t.Context(), execctx.DetachedSession{})
			stream, err := ex.Execute(ctx, call)
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			collected, err := aipapi.Collect(ctx, stream)
			if err != nil || collected.Text.String() != "ok" {
				t.Fatalf("collect: text=%q err=%v", collected.Text.String(), err)
			}
			select {
			case body := <-requests:
				var req struct {
					Input []struct {
						Type   string `json:"type"`
						CallID string `json:"call_id"`
					} `json:"input"`
				}
				if err := json.Unmarshal([]byte(body), &req); err != nil {
					t.Fatal(err)
				}
				if len(req.Input) != 4 || req.Input[2].Type != "function_call_output" || req.Input[2].CallID != "invocation" {
					t.Errorf("unexpected backend request: %s", body)
				}
			default:
				t.Fatal("no production HTTP request")
			}
		})
	}
}
