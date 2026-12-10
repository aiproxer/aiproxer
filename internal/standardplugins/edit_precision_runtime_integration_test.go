package standardplugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/internal/featurebundle"
	"github.com/aiproxer/aiproxer/internal/plugins/features/editprecision"
	legacyfrontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	responsesfrontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	responsesproto "github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
)

// editPrecisionRuntimeRow is a complete operator configuration for the runtime
// integration matrix: one supported backend/model pair with a per-rule
// temperature, one explicitly unsupported pair, and the global target for
// everything else.
const editPrecisionRuntimeRow = `
target_temperature: 0.2
model_rules:
  - backend_id: openai-responses
    model_pattern: "^logical-model$"
    temperature_support: supported
    temperature: 0.15
  - backend_id: my-compatible-backend
    model_pattern: "^logical-model$"
    temperature_support: unsupported
`

const (
	supportedBackend   = "openai-responses"
	unsupportedBackend = "my-compatible-backend"
	unknownBackend     = "unlisted-backend"
	logicalModel       = "logical-model"
)

// editPrecisionOpen is one outbound canonical call observed by a mock backend's
// Open. It is the only place the matrix inspects what the executor actually
// sends upstream.
type editPrecisionOpen struct {
	backend     string
	model       string
	nativeModel string
	delivery    aipapi.DeliveryMode
	options     aipapi.GenerationOptions
	tempPresent bool
	temp        float64
	call        aipapi.Call
}

// editPrecisionBillingLeg is the content-free projection of one terminal
// call-leg usage record compared across feature states.
type editPrecisionBillingLeg struct {
	sequence int
	backend  string
	provider string
	model    string
	outcome  string
	surfaced string
	input    string
	output   string
	cost     string
}

type editPrecisionBackendSpec struct {
	name string
	fail bool
	text string
}

// editPrecisionHarness wires the standard distribution's merged feature surface
// into a real executor, with mock backends that record the canonical call the
// executor opens.
type editPrecisionHarness struct {
	t        *testing.T
	executor *runtime.Executor
	mu       sync.Mutex
	opens    []editPrecisionOpen
	legs     []usageevidence.CallLegUsageRecord
}

// editPrecisionMergedSurface builds the feature surface exactly as the
// composition root does: the standard bundle registry plus the operator's
// plugins.features row.
func editPrecisionMergedSurface(t *testing.T, enabled bool) (aipfeature.FrozenPlaneSet, int) {
	t.Helper()
	var rows []aipsdk.Registration
	if enabled {
		rows = []aipsdk.Registration{{
			ID:      editprecision.ID,
			Kind:    aipsdk.PluginKindFeature,
			Enabled: true,
			Config:  aipsdk.ConfigPayload{Node: featureConfigNode(t, editPrecisionRuntimeRow)},
		}}
	}
	merged, err := featurebundle.MergeFeatureSurfacesWithHost(testRegistryWithStdBundle(t), rows, featurebundle.HostContributions{})
	require.NoError(t, err)
	return merged.Frozen, len(aipfeature.Get(merged.Frozen, aipfeature.PlaneAttemptTransforms))
}

func newEditPrecisionHarness(t *testing.T, enabled bool, maxAttempts int) *editPrecisionHarness {
	t.Helper()
	planes, transforms := editPrecisionMergedSurface(t, enabled)
	want := 0
	if enabled {
		want = 1
	}
	require.Equal(t, want, transforms, "attempt transforms contributed by the standard composition path")

	store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	require.NoError(t, err)
	bus := hooks.New(hooks.Config{})
	snapshot := extensions.NewRequestRuntimeSnapshot(bus, extensions.SnapshotOptions{FeaturePlanes: planes})

	h := &editPrecisionHarness{t: t}
	h.executor = runtime.TestExecutor()
	h.executor.Store = store
	h.executor.Bus = bus
	h.executor.RuntimeSnapshot = snapshot
	h.executor.MaxAttempts = maxAttempts
	h.executor.Rand = routing.NewSeededRng(2)
	h.executor.BillingLegObserver = runtime.BillingLegObserverFunc(func(_ context.Context, record usageevidence.CallLegUsageRecord) {
		h.mu.Lock()
		h.legs = append(h.legs, record)
		h.mu.Unlock()
	})
	testkit.WireConformanceExecutorSecureSession(t, h.executor)
	return h
}

// recordingBackend returns a mock backend over both supported operations that
// records the outbound canonical call and optionally fails pre-output.
func (h *editPrecisionHarness) recordingBackend(spec editPrecisionBackendSpec) execbackend.Backend {
	modes := []aipapi.TransportMode{aipapi.TransportModeStreaming, aipapi.TransportModeNonStreaming}
	backend := execbackend.Backend{
		Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityTools),
		TransportCaps: aipapi.NewBackendTransportCaps(
			aipapi.OperationTransportSupport{Operation: aipapi.OperationOpenAIChatCompletions, Modes: modes},
			aipapi.OperationTransportSupport{Operation: aipapi.OperationOpenAIResponses, Modes: modes},
		),
		Open: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			h.mu.Lock()
			h.opens = append(h.opens, editPrecisionOpen{
				backend:     cand.Primary.Backend,
				model:       cand.Primary.Model,
				nativeModel: cand.Primary.NativeModel,
				delivery:    call.Invocation.DeliveryMode,
				options:     call.Options,
				tempPresent: call.Options.Temperature != nil,
				temp:        derefTemperature(call.Options.Temperature),
				call:        aipapi.CloneCall(call),
			})
			h.mu.Unlock()
			if spec.fail {
				return nil, aipapi.RecoverablePreOutputError(errors.New("edit-precision integration: forced pre-output failure"))
			}
			text := spec.text
			if text == "" {
				text = spec.name
			}
			return aipapi.NewFixedEventStream([]aipapi.Event{
				{Kind: aipapi.EventResponseStarted},
				{Kind: aipapi.EventMessageStarted},
				{Kind: aipapi.EventTextDelta, Delta: text},
				{
					Kind: aipapi.EventUsageDelta, InputTokens: 7, OutputTokens: 3,
					UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true},
				},
				{Kind: aipapi.EventResponseFinished},
			}), nil
		},
	}
	return backend
}

// execute runs one canonical call through the executor and drains the stream.
func (h *editPrecisionHarness) execute(call *aipapi.Call) (string, error) {
	h.t.Helper()
	stream, err := h.executor.Execute(h.t.Context(), call)
	if err != nil {
		return "", err
	}
	if stream == nil {
		return "", nil
	}
	collected, err := aipapi.Collect(h.t.Context(), stream)
	if err != nil {
		return "", err
	}
	return collected.Text.String(), nil
}

func (h *editPrecisionHarness) observed() ([]editPrecisionOpen, []editPrecisionBillingLeg) {
	h.mu.Lock()
	defer h.mu.Unlock()
	opens := append([]editPrecisionOpen(nil), h.opens...)
	legs := make([]editPrecisionBillingLeg, 0, len(h.legs))
	for _, leg := range h.legs {
		legs = append(legs, editPrecisionBillingLeg{
			sequence: leg.AttemptSeq,
			backend:  leg.BackendID,
			provider: leg.ProviderID,
			model:    leg.ModelID,
			outcome:  string(leg.Outcome),
			surfaced: string(leg.Surfaced),
			input:    fmt.Sprintf("%+v", leg.Evidence.InputTokens),
			output:   fmt.Sprintf("%+v", leg.Evidence.OutputTokens),
			cost:     fmt.Sprintf("%+v", leg.Evidence.Cost),
		})
	}
	return opens, legs
}

func derefTemperature(value *float64) float64 {
	if value == nil {
		return 0
	}
	return *value
}

// editPrecisionRuntimeCall is the canonical client request shared by the matrix:
// a terminal user turn whose newest tool-result feedback is a failed file edit.
func editPrecisionRuntimeCall(selector string, delivery aipapi.DeliveryMode) *aipapi.Call {
	return &aipapi.Call{
		ID:    "edit-precision-runtime",
		Route: aipapi.RouteIntent{Selector: selector},
		Invocation: aipapi.Invocation{
			Operation:    aipapi.OperationOpenAIChatCompletions,
			DeliveryMode: delivery,
		},
		Messages: []aipapi.Message{
			{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("please update the function signature")}},
			{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{{
				Kind:       aipapi.PartJSON,
				ToolCallID: "call-1",
				ToolName:   "apply_patch",
				Content:    json.RawMessage(`{"input":"x"}`),
			}}},
			{Role: aipapi.RoleTool, Parts: []aipapi.Part{{
				Kind:       aipapi.PartToolResult,
				ToolCallID: "call-1",
				ToolName:   "apply_patch",
				Text:       "apply_patch verification failed: Failed to find expected lines in src/main.go",
			}}},
		},
	}
}

// editPrecisionCodexRuntimeCall is the Codex trajectory: it carries a tool
// schema and a tool result in the production shape the frontend decoders build
// (JSON in Part.Content), so the Codex payload builder emits a structured
// function_call/function_call_output pair.
func editPrecisionCodexRuntimeCall() *aipapi.Call {
	call := editPrecisionRuntimeCall("openai-codex:gpt-5.6-codex", aipapi.DeliveryModeNonStreaming)
	call.ID = "edit-precision-runtime-codex"
	call.Tools = []aipapi.ToolDef{{Name: "apply_patch", Description: "apply a patch"}}
	call.Messages[2].Parts[0] = aipapi.Part{
		Kind:       aipapi.PartToolResult,
		ToolCallID: "call-1",
		ToolName:   "apply_patch",
		Content:    json.RawMessage(strconv.Quote("apply_patch verification failed: Failed to find expected lines in src/main.go")),
	}
	return call
}

// responsesItemInput is the responses-wire item trajectory of the shared
// request: a user turn, an assistant tool call, and its failed-edit output.
func responsesItemInput() []any {
	return []any{
		map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "please update the function signature"},
		}},
		map[string]any{"type": "function_call", "call_id": "call-1", "name": "apply_patch", "arguments": "{}"},
		map[string]any{"type": "function_call_output", "call_id": "call-1", "output": "apply_patch verification failed: Failed to find expected lines in src/main.go"},
	}
}

// editPrecisionSupersededCall is the same trajectory after the agent completed a
// turn: the failure is history, not fresh feedback.
func editPrecisionSupersededCall(selector string, delivery aipapi.DeliveryMode) *aipapi.Call {
	call := editPrecisionRuntimeCall(selector, delivery)
	call.ID = "edit-precision-runtime-superseded"
	call.Messages = append(call.Messages,
		aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("The patch was applied.")}},
		aipapi.Message{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("please continue with the tests")}},
	)
	return call
}

// runEditPrecisionScenario runs one call through a fresh executor and returns
// what the backends and the billing observer saw.
func runEditPrecisionScenario(t *testing.T, enabled bool, maxAttempts int, call *aipapi.Call, specs ...editPrecisionBackendSpec) (*editPrecisionHarness, string, error) {
	t.Helper()
	h := newEditPrecisionHarness(t, enabled, maxAttempts)
	backends := make(map[string]execbackend.Backend, len(specs))
	for _, spec := range specs {
		backends[spec.name] = h.recordingBackend(spec)
	}
	h.executor.Backends = backends
	text, err := h.execute(call)
	return h, text, err
}

// TestEditPrecisionRuntime_EnabledFeatureReceivesFreshFailure covers R14 item 1:
// an enabled standard-distribution feature receives an incoming request whose
// newest feedback is a failed file edit, and its decision reaches upstream. The
// absent-row control proves enablement is the trigger for any change at all.
func TestEditPrecisionRuntime_EnabledFeatureReceivesFreshFailure(t *testing.T) {
	t.Parallel()

	t.Run("enabled lowers the supported candidate", func(t *testing.T) {
		t.Parallel()
		h, _, err := runEditPrecisionScenario(t, true, 3,
			editPrecisionRuntimeCall(supportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming),
			editPrecisionBackendSpec{name: supportedBackend})
		require.NoError(t, err)
		opens, _ := h.observed()
		require.Len(t, opens, 1)
		require.Equal(t, supportedBackend, opens[0].backend)
		require.Equal(t, logicalModel, opens[0].model)
		require.True(t, opens[0].tempPresent, "enabled feature must reach the outbound canonical call")
		require.InDelta(t, 0.15, opens[0].temp, 1e-9)
	})

	t.Run("absent row changes nothing", func(t *testing.T) {
		t.Parallel()
		call := editPrecisionRuntimeCall(supportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming)
		call.Options.Temperature = new(0.9)
		h, _, err := runEditPrecisionScenario(t, false, 3, call,
			editPrecisionBackendSpec{name: supportedBackend})
		require.NoError(t, err)
		opens, _ := h.observed()
		require.Len(t, opens, 1)
		require.True(t, opens[0].tempPresent)
		require.InDelta(t, 0.9, opens[0].temp, 1e-9, "an absent row must leave the client temperature alone")
	})
}

// TestEditPrecisionRuntime_SupportedCandidateGetsReducedTemperature covers R14
// item 2 and the R3 clamp on the real open path.
func TestEditPrecisionRuntime_SupportedCandidateGetsReducedTemperature(t *testing.T) {
	t.Parallel()

	t.Run("client temperature above the rule target is reduced", func(t *testing.T) {
		t.Parallel()
		call := editPrecisionRuntimeCall(supportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming)
		call.Options.Temperature = new(0.9)
		clientPtr := call.Options.Temperature
		h, _, err := runEditPrecisionScenario(t, true, 3, call, editPrecisionBackendSpec{name: supportedBackend})
		require.NoError(t, err)
		opens, _ := h.observed()
		require.Len(t, opens, 1)
		require.True(t, opens[0].tempPresent)
		require.InDelta(t, 0.15, opens[0].temp, 1e-9)
		require.InDelta(t, 0.9, *clientPtr, 1e-9, "the outbound override must be a fresh allocation, not a write through the client pointer")
	})

	t.Run("unset client temperature gets the rule target", func(t *testing.T) {
		t.Parallel()
		h, _, err := runEditPrecisionScenario(t, true, 3,
			editPrecisionRuntimeCall(supportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming),
			editPrecisionBackendSpec{name: supportedBackend})
		require.NoError(t, err)
		opens, _ := h.observed()
		require.Len(t, opens, 1)
		require.True(t, opens[0].tempPresent)
		require.InDelta(t, 0.15, opens[0].temp, 1e-9)
	})

	t.Run("client temperature below the target is never increased", func(t *testing.T) {
		t.Parallel()
		call := editPrecisionRuntimeCall(supportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming)
		call.Options.Temperature = new(0.05)
		h, _, err := runEditPrecisionScenario(t, true, 3, call, editPrecisionBackendSpec{name: supportedBackend})
		require.NoError(t, err)
		opens, _ := h.observed()
		require.Len(t, opens, 1)
		require.True(t, opens[0].tempPresent)
		require.InDelta(t, 0.05, opens[0].temp, 1e-9)
	})
}

// TestEditPrecisionRuntime_UnsupportedCandidateKeepsOriginalOptions covers R14
// item 3: an unsupported, unlisted, or Codex-blocked candidate reaches Open with
// the options the client sent.
func TestEditPrecisionRuntime_UnsupportedCandidateKeepsOriginalOptions(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		backend string
	}{
		{name: "operator unsupported rule", backend: unsupportedBackend},
		{name: "no matching rule", backend: unknownBackend},
		{name: "codex route", backend: "openai-codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := editPrecisionRuntimeCall(tc.backend+":"+logicalModel, aipapi.DeliveryModeNonStreaming)
			call.Options.Temperature = new(0.9)
			original := *call.Options.Temperature
			h, _, err := runEditPrecisionScenario(t, true, 3, call, editPrecisionBackendSpec{name: tc.backend})
			require.NoError(t, err)
			opens, _ := h.observed()
			require.Len(t, opens, 1)
			require.Equal(t, tc.backend, opens[0].backend)
			require.True(t, opens[0].tempPresent)
			require.InDelta(t, original, opens[0].temp, 1e-9)
			require.Equal(t, aipapi.GenerationOptions{Temperature: new(original)}, opens[0].options)
		})
	}

	t.Run("unset options stay unset", func(t *testing.T) {
		t.Parallel()
		h, _, err := runEditPrecisionScenario(t, true, 3,
			editPrecisionRuntimeCall(unsupportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming),
			editPrecisionBackendSpec{name: unsupportedBackend})
		require.NoError(t, err)
		opens, _ := h.observed()
		require.Len(t, opens, 1)
		require.False(t, opens[0].tempPresent)
		require.Equal(t, aipapi.GenerationOptions{}, opens[0].options)
	})
}

// TestEditPrecisionRuntime_ALegCanonicalInputIsNotModified covers R14 item 4:
// the canonical input the client sent (the A-leg baseline) is still what the
// caller holds after the attempt ran, including the temperature allocation.
func TestEditPrecisionRuntime_ALegCanonicalInputIsNotModified(t *testing.T) {
	t.Parallel()

	t.Run("client temperature survives the attempt", func(t *testing.T) {
		t.Parallel()
		call := editPrecisionRuntimeCall(supportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming)
		call.Options.Temperature = new(0.9)
		baselinePtr := call.Options.Temperature
		before := aipapi.CloneCall(*call)

		h := newEditPrecisionHarness(t, true, 3)
		h.executor.Backends = map[string]execbackend.Backend{supportedBackend: h.recordingBackend(editPrecisionBackendSpec{name: supportedBackend})}
		_, err := h.execute(call)
		require.NoError(t, err)

		opens, _ := h.observed()
		require.Len(t, opens, 1)
		require.InDelta(t, 0.15, opens[0].temp, 1e-9, "precondition: the attempt did receive the override")

		after := aipapi.CloneCall(*call)
		after.Session = aipapi.SessionRef{}
		require.Equal(t, before, after, "the A-leg canonical input must not be permanently modified")
		require.True(t, baselinePtr == call.Options.Temperature, "the baseline temperature must keep its own allocation")
		require.InDelta(t, 0.9, *baselinePtr, 1e-9)
	})

	t.Run("absent client temperature stays absent", func(t *testing.T) {
		t.Parallel()
		call := editPrecisionRuntimeCall(supportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming)
		h := newEditPrecisionHarness(t, true, 3)
		h.executor.Backends = map[string]execbackend.Backend{supportedBackend: h.recordingBackend(editPrecisionBackendSpec{name: supportedBackend})}
		_, err := h.execute(call)
		require.NoError(t, err)
		require.Nil(t, call.Options.Temperature)
	})
}

// TestEditPrecisionRuntime_RequestWithoutFreshFeedbackKeepsOriginalOptions covers
// R14 item 5: the reduced temperature is a one-request effect, not a session
// default.
func TestEditPrecisionRuntime_RequestWithoutFreshFeedbackKeepsOriginalOptions(t *testing.T) {
	t.Parallel()

	fresh := editPrecisionRuntimeCall(supportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming)
	h, _, err := runEditPrecisionScenario(t, true, 3, fresh, editPrecisionBackendSpec{name: supportedBackend})
	require.NoError(t, err)
	firstOpen, _ := h.observed()
	require.Len(t, firstOpen, 1)
	require.InDelta(t, 0.15, firstOpen[0].temp, 1e-9, "precondition: the fresh failure was acted on")

	later := editPrecisionSupersededCall(supportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming)
	later.Options.Temperature = new(0.9)
	h2, _, err := runEditPrecisionScenario(t, true, 3, later, editPrecisionBackendSpec{name: supportedBackend})
	require.NoError(t, err)
	opens, _ := h2.observed()
	require.Len(t, opens, 1)
	require.True(t, opens[0].tempPresent)
	require.InDelta(t, 0.9, opens[0].temp, 1e-9, "a later request without fresh feedback keeps its own options")
}

// TestEditPrecisionRuntime_FailoverDoesNotCarryOverrideIntoUnsupportedCandidate
// covers R14 item 6: the first candidate's override stays on that candidate's
// attempt; the unsupported failover target receives its original options.
func TestEditPrecisionRuntime_FailoverDoesNotCarryOverrideIntoUnsupportedCandidate(t *testing.T) {
	t.Parallel()

	selector := supportedBackend + ":" + logicalModel + "|" + unsupportedBackend + ":" + logicalModel
	h, text, err := runEditPrecisionScenario(t, true, 3,
		editPrecisionRuntimeCall(selector, aipapi.DeliveryModeNonStreaming),
		editPrecisionBackendSpec{name: supportedBackend, fail: true},
		editPrecisionBackendSpec{name: unsupportedBackend, text: "recovered"},
	)
	require.NoError(t, err)
	require.Equal(t, "recovered", text)

	opens, legs := h.observed()
	require.Len(t, opens, 2, "the recoverable pre-output failure must fail over to the second candidate")
	require.Equal(t, supportedBackend, opens[0].backend)
	require.True(t, opens[0].tempPresent)
	require.InDelta(t, 0.15, opens[0].temp, 1e-9)
	require.Equal(t, unsupportedBackend, opens[1].backend)
	require.False(t, opens[1].tempPresent, "the failover candidate must not inherit the previous candidate's override")
	require.Equal(t, aipapi.GenerationOptions{}, opens[1].options)

	require.Len(t, legs, 2, "billing records one leg per attempt")
	require.Equal(t, supportedBackend, legs[0].backend)
	require.Equal(t, unsupportedBackend, legs[1].backend)
	require.Equal(t, []int{1, 2}, []int{legs[0].sequence, legs[1].sequence})
}

// TestEditPrecisionRuntime_StreamingAndNonStreamingFrontendsAgree covers R14
// item 7: equivalent canonical histories decoded from streaming and
// non-streaming frontend requests reach the same decision and the same outbound
// temperature.
func TestEditPrecisionRuntime_StreamingAndNonStreamingFrontendsAgree(t *testing.T) {
	t.Parallel()

	chatBody := func(stream bool) []byte {
		body := map[string]any{
			"model":  logicalModel,
			"stream": stream,
			"messages": []any{
				map[string]any{"role": "user", "content": "please update the function signature"},
				map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
					map[string]any{"id": "call-1", "type": "function", "function": map[string]any{"name": "apply_patch", "arguments": "{}"}},
				}},
				map[string]any{"role": "tool", "tool_call_id": "call-1", "content": "apply_patch verification failed: Failed to find expected lines in src/main.go"},
			},
		}
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		return raw
	}

	responsesBody := func(stream bool) []byte {
		body := map[string]any{
			"model":  logicalModel,
			"stream": stream,
			"input":  responsesItemInput(),
		}
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		return raw
	}

	t.Run("responses frontend", func(t *testing.T) {
		t.Parallel()
		var opens []editPrecisionOpen
		for _, stream := range []bool{false, true} {
			decoded, err := responsesfrontend.DecodeCreateRequest(responsesBody(stream), responsesfrontend.DecodeOptions{
				RouteSelector: supportedBackend + ":" + logicalModel,
			})
			require.NoError(t, err)
			require.Equal(t, stream, decoded.Stream)
			require.Nil(t, decoded.Call.Messages)
			require.Len(t, decoded.Call.Items, 3)
			require.Equal(t, aipapi.ItemKindMessage, decoded.Call.Items[0].Kind)
			require.Equal(t, aipapi.ItemKindToolCall, decoded.Call.Items[1].Kind)
			require.Equal(t, aipapi.ItemKindToolResult, decoded.Call.Items[2].Kind)

			h, _, err := runEditPrecisionScenario(t, true, 3, decoded.Call, editPrecisionBackendSpec{name: supportedBackend})
			require.NoError(t, err)
			observed, _ := h.observed()
			require.Len(t, observed, 1)
			require.Equal(t, aipapi.DeliveryModeFromClientStream(stream), observed[0].delivery)
			require.True(t, observed[0].tempPresent)
			require.InDelta(t, 0.15, observed[0].temp, 1e-9)
			opens = append(opens, observed[0])
		}
		require.Equal(t, opens[0].options, opens[1].options)
	})

	t.Run("chat completions frontend", func(t *testing.T) {
		t.Parallel()
		var opens []editPrecisionOpen
		var texts []string
		for _, stream := range []bool{false, true} {
			decoded, err := legacyfrontend.DecodeChatRequest(chatBody(stream), legacyfrontend.DecodeOptions{
				RouteSelector: supportedBackend + ":" + logicalModel,
			})
			require.NoError(t, err)
			require.Equal(t, stream, decoded.Stream)
			require.Len(t, decoded.Call.Items, 3)
			require.Empty(t, decoded.Call.Messages)

			h, text, err := runEditPrecisionScenario(t, true, 3, decoded.Call, editPrecisionBackendSpec{name: supportedBackend})
			require.NoError(t, err)
			observed, _ := h.observed()
			require.Len(t, observed, 1)
			require.Equal(t, aipapi.DeliveryModeFromClientStream(stream), observed[0].delivery)
			require.True(t, observed[0].tempPresent)
			require.InDelta(t, 0.15, observed[0].temp, 1e-9)
			opens = append(opens, observed[0])
			texts = append(texts, text)
		}
		require.Equal(t, opens[0].options, opens[1].options, "equivalent canonical histories must reach the same outbound options")
		require.Equal(t, texts[0], texts[1])
	})

	// The open-responses protocol carries delivery on the endpoint, not in the
	// JSON body, so the same decoded item trajectory runs under both delivery
	// modes and must reach the same decision.
	t.Run("item authority protocol decode", func(t *testing.T) {
		t.Parallel()
		protocolBody, err := json.Marshal(map[string]any{"model": logicalModel, "input": responsesItemInput()})
		require.NoError(t, err)
		wire, call, err := responsesproto.DecodeRequest(protocolBody)
		require.NoError(t, err)
		require.NotNil(t, wire)
		require.True(t, call.HasItemAuthority(), "the open-responses protocol decode must keep item authority")
		require.Len(t, call.Items, 3)

		var opens []editPrecisionOpen
		for _, stream := range []bool{false, true} {
			attempt := call
			attempt.Route = aipapi.RouteIntent{Selector: supportedBackend + ":" + logicalModel}
			attempt.Invocation = aipapi.Invocation{
				Operation:    aipapi.OperationOpenAIResponses,
				DeliveryMode: aipapi.DeliveryModeFromClientStream(stream),
			}

			h, _, err := runEditPrecisionScenario(t, true, 3, &attempt, editPrecisionBackendSpec{name: supportedBackend})
			require.NoError(t, err)
			observed, _ := h.observed()
			require.Len(t, observed, 1)
			require.Equal(t, aipapi.DeliveryModeFromClientStream(stream), observed[0].delivery)
			require.True(t, observed[0].tempPresent)
			require.InDelta(t, 0.15, observed[0].temp, 1e-9)
			opens = append(opens, observed[0])
		}
		require.Equal(t, opens[0].options, opens[1].options, "delivery mode must not change the decision")
	})
}

// TestEditPrecisionRuntime_RoutingRetryAndBillingUnchanged covers R14 item 9 with
// a differential: the same scenarios run with the feature disabled and enabled,
// comparing routing decisions, retry behaviour, client-visible output, and the
// terminal billing leg projection.
func TestEditPrecisionRuntime_RoutingRetryAndBillingUnchanged(t *testing.T) {
	t.Parallel()

	type outcome struct {
		opens []editPrecisionOpen
		legs  []editPrecisionBillingLeg
		text  string
		err   error
	}
	runPair := func(t *testing.T, maxAttempts int, call func() *aipapi.Call, specs ...editPrecisionBackendSpec) (outcome, outcome) {
		t.Helper()
		run := func(enabled bool) outcome {
			h, text, err := runEditPrecisionScenario(t, enabled, maxAttempts, call(), specs...)
			opens, legs := h.observed()
			return outcome{opens: opens, legs: legs, text: text, err: err}
		}
		return run(false), run(true)
	}

	routing := func(opens []editPrecisionOpen) []string {
		projected := make([]string, 0, len(opens))
		for _, open := range opens {
			projected = append(projected, open.backend+"|"+open.model+"|"+open.nativeModel+"|"+string(open.delivery))
		}
		return projected
	}

	t.Run("single candidate routing and billing", func(t *testing.T) {
		t.Parallel()
		call := func() *aipapi.Call {
			c := editPrecisionRuntimeCall(supportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming)
			c.Options.Temperature = new(0.9)
			return c
		}
		disabled, enabled := runPair(t, 3, call, editPrecisionBackendSpec{name: supportedBackend, text: "ok"})
		require.NoError(t, disabled.err)
		require.NoError(t, enabled.err)
		require.Equal(t, routing(disabled.opens), routing(enabled.opens), "routing decisions must not change")
		require.Equal(t, disabled.text, enabled.text, "response semantics must not change")
		require.Equal(t, disabled.legs, enabled.legs, "terminal billing legs must not change")
		require.InDelta(t, 0.9, disabled.opens[0].temp, 1e-9)
		require.InDelta(t, 0.15, enabled.opens[0].temp, 1e-9, "the only difference is the temperature the feature owns")
	})

	t.Run("retry and failover policy", func(t *testing.T) {
		t.Parallel()
		call := func() *aipapi.Call {
			return editPrecisionRuntimeCall(supportedBackend+":"+logicalModel+"|"+unsupportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming)
		}
		disabled, enabled := runPair(t, 3, call,
			editPrecisionBackendSpec{name: supportedBackend, fail: true},
			editPrecisionBackendSpec{name: unsupportedBackend, text: "recovered"},
		)
		require.NoError(t, disabled.err)
		require.NoError(t, enabled.err)
		require.Equal(t, routing(disabled.opens), routing(enabled.opens), "failover order and candidates must not change")
		require.Len(t, enabled.opens, 2)
		require.Equal(t, disabled.text, enabled.text)
		require.Equal(t, disabled.legs, enabled.legs, "a failed attempt and its replacement must bill identically")
	})

	t.Run("retry budget", func(t *testing.T) {
		t.Parallel()
		call := func() *aipapi.Call {
			return editPrecisionRuntimeCall(supportedBackend+":"+logicalModel+"|"+unsupportedBackend+":"+logicalModel, aipapi.DeliveryModeNonStreaming)
		}
		disabled, enabled := runPair(t, 1, call,
			editPrecisionBackendSpec{name: supportedBackend, fail: true},
			editPrecisionBackendSpec{name: unsupportedBackend, text: "recovered"},
		)
		require.Error(t, disabled.err)
		require.Error(t, enabled.err)
		require.Equal(t, routing(disabled.opens), routing(enabled.opens), "MaxAttempts must stay authoritative")
		require.Len(t, enabled.opens, 1)
		require.Equal(t, disabled.legs, enabled.legs)
	})
}

// editPrecisionCodexFixturePath holds the compact JSON of the canonical call the
// real executor path hands to an openai-codex candidate's Open when the feature
// is enabled and the incoming request carries a fresh failed edit. The Codex
// connector module's payload test builds the real Codex payload from that exact
// fixture, because connector modules must not import host-internal feature
// packages.
const editPrecisionCodexFixturePath = "../../connectors/codex/internal/codex/testdata/edit_precision_codex_canonical_call.json"

// TestEditPrecisionRuntime_CodexCandidateMatchesPayloadFixture covers R14 item 8
// on the host side: with the feature enabled and a fresh failed edit, the
// executor opens the Codex candidate with exactly the canonical call the real
// Codex payload builder is proven to accept.
func TestEditPrecisionRuntime_CodexCandidateMatchesPayloadFixture(t *testing.T) {
	t.Parallel()

	h, _, err := runEditPrecisionScenario(t, true, 3, editPrecisionCodexRuntimeCall(),
		editPrecisionBackendSpec{name: "openai-codex"})
	require.NoError(t, err)
	opens, _ := h.observed()
	require.Len(t, opens, 1)
	require.False(t, opens[0].tempPresent, "the feature must never inject a temperature into a Codex candidate")

	observed := opens[0].call
	observed.Session = aipapi.SessionRef{}
	raw, err := json.Marshal(observed)
	require.NoError(t, err)
	fixture, err := os.ReadFile(editPrecisionCodexFixturePath)
	require.NoError(t, err)
	require.Equal(t, strings.TrimSpace(string(fixture)), string(raw), "the Codex payload fixture must be the call the executor opens")
}
