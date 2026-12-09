package contract

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/testkit/conformance"
	"github.com/aiproxer/aiproxer/internal/testkit/contract/semantic"
)

// FeatureOwner records the post-migration authority for one release-critical
// obligation. Matrix evidence is deliberately not an owner kind.
type FeatureOwner struct {
	Feature     string
	Frontend    []string
	Core        []string
	Backend     []string
	Profile     []string
	Protocol    []string
	Sentinel    []string
	ScenarioIDs []string
	// ExecutableTests names assertions that fail when the feature behavior is
	// removed. Registry changes include a behavior-removal mutation in review.
	ExecutableTests []string
}

var releaseCriticalFeatureOwners = []FeatureOwner{
	{Feature: "json_text", Frontend: []string{"frontend.text-baseline"}, Core: []string{"core.requirement-derivation"}, Backend: []string{"backend.text-baseline"}, Sentinel: []string{"builtin-openresponses-sse"}, ScenarioIDs: []string{"text-baseline"}, ExecutableTests: []string{"internal/plugins/frontends/openailegacy/encode_test.go::TestWriteNonStreamJSON_matchesGolden"}},
	{Feature: "sse_text", Frontend: []string{"frontend.text-streaming"}, Core: []string{"core.stream-validation"}, Backend: []string{"backend.text-streaming"}, Sentinel: []string{"builtin-openresponses-sse"}, ScenarioIDs: []string{"text-streaming"}, ExecutableTests: []string{"internal/plugins/frontends/openairesponses/encode_test.go::TestWriteStreamSSE_incrementalTextDeltas"}},
	{Feature: "instructions_roles", Frontend: []string{"frontend.text-baseline"}, Core: []string{"core.requirement-derivation"}, Backend: []string{"backend.text-baseline"}, ScenarioIDs: []string{"text-baseline"}, ExecutableTests: []string{"internal/testkit/contract/backend/leading_instructions_test.go::TestOpenAILeadingInstructions_Chat", "internal/testkit/contract/backend/leading_instructions_test.go::TestOpenAILeadingInstructions_Responses"}},
	{Feature: "history", Frontend: []string{"frontend.text-baseline"}, Core: []string{"core.projection"}, Backend: []string{"backend.text-baseline"}, ScenarioIDs: []string{"text-baseline"}, ExecutableTests: []string{"internal/plugins/backends/openairesponses/history_fidelity_test.go::TestResponsesRepresentableHistoryPreservesPrefixAndOrder"}},
	{Feature: "tools", Frontend: []string{"frontend.tools-execution"}, Core: []string{"core.requirement-derivation"}, Backend: []string{"backend.tools-execution"}, ScenarioIDs: []string{"tools-execution", "tool-call-replay", "tool-result-replay"}, ExecutableTests: []string{"internal/testkit/conformance/agentloopguard_preferred_e2e_test.go::TestPreferredProtocolE2E_ordinaryClientToolThenCompletionPreservesToolLifecycle", "internal/testkit/contract/backend/tool_replay_projection_test.go::TestAnthropicToolResults_Replay"}},
	{Feature: "multimodal", Frontend: []string{"frontend.vision-input"}, Core: []string{"core.admission"}, Backend: []string{"backend.vision-input"}, Profile: []string{"profile.family-capability-bound"}, ScenarioIDs: []string{"vision-input", "documents-input"}, ExecutableTests: []string{"internal/plugins/frontends/anthropic/decode_test.go::TestDecodeMessage_multimodal", "internal/plugins/backends/openairesponses/invoke_test.go::TestParamsForCall_decodedHistoryReplaysExactStringDocument"}},
	{Feature: "assistant_media", Frontend: []string{"frontend.text-streaming"}, Core: []string{"core.stream-validation"}, Backend: []string{"backend.text-streaming"}, Protocol: []string{"protocol.parity"}, ScenarioIDs: []string{"text-streaming"}, ExecutableTests: []string{"pkg/aipapi/events_collector_test.go::TestCollect_assistantMediaAndFinishReason", "internal/plugins/frontends/openailegacy/encode_test.go::TestWriteNonStreamJSON_assistantMediaContentArray"}},
	{Feature: "usage_errors", Frontend: []string{"frontend.usage-present"}, Core: []string{"core.terminal-validation"}, Backend: []string{"backend.usage-present", "backend.terminal-error"}, ScenarioIDs: []string{"usage-present", "usage-zero", "recoverable-error", "terminal-error"}, ExecutableTests: []string{"internal/testkit/contract/backend/terminal_semantics_matrix_test.go::TestBackendTerminalSemantics_Matrix"}},
	{Feature: "reasoning_replay", Frontend: []string{"frontend.reasoning-replay-dialect"}, Core: []string{"core.projection"}, Backend: []string{"backend.reasoning-replay-dialect"}, Protocol: []string{"openresponses.continuation"}, ScenarioIDs: []string{"reasoning-output", "reasoning-replay-dialect"}, ExecutableTests: []string{"internal/plugins/frontends/openairesponses/decode_client_reasoning_test.go::TestDecodeCreate_CodexReasoningHistoryRequiresReplay", "internal/plugins/backends/openairesponses/reasoning_exact_replay_test.go::TestParamsForCall_exactReasoning_presenceVariants", "internal/plugins/frontends/openairesponses/encode_test.go::TestWriteStreamSSE_reasoningDeltaDoesNotBreakCompletion"}},
	{Feature: "assistant_phase", Frontend: []string{"frontend.text-baseline"}, Core: []string{"core.admission"}, Backend: []string{"backend.text-baseline"}, ScenarioIDs: []string{"text-baseline"}, ExecutableTests: []string{"internal/plugins/backends/openresponsescompat/mapping_test.go::TestBuildCreateRequest_OrderedPortableItemsAndControls"}},
	{Feature: "item_references", Frontend: []string{"frontend.item-reference-dialect"}, Core: []string{"core.projection"}, Backend: []string{"backend.ordered-items"}, Protocol: []string{"openresponses.continuation"}, ScenarioIDs: []string{"item-reference-dialect"}, ExecutableTests: []string{"internal/plugins/backends/openresponsescompat/item_reference_dialect_test.go::TestBackend_ItemReferenceDefaultSelfAdmissionRoundTrips", "internal/plugins/backends/openresponsescompat/item_reference_dialect_test.go::TestBackend_ItemReferenceRemovedDialectRejectsBeforeNetwork"}},
	{Feature: "continuation", Frontend: []string{"frontend.compaction-lifecycle"}, Core: []string{"core.materialize"}, Backend: []string{"backend.ordered-items"}, Protocol: []string{"openresponses.continuation"}, Sentinel: []string{"stateful-openresponses-websocket"}, ScenarioIDs: []string{"ordered-items", "item-reference-dialect"}, ExecutableTests: []string{"internal/plugins/frontends/openresponses/websocket_continuation_test.go::TestWebSocketContinuation_SuccessChainStaysContinuable"}},
	{Feature: "compaction", Frontend: []string{"frontend.compaction-lifecycle"}, Core: []string{"core.materialize"}, Backend: []string{"backend.compaction-lifecycle"}, Protocol: []string{"openresponses.compaction"}, ScenarioIDs: []string{"compaction-lifecycle"}, ExecutableTests: []string{"internal/plugins/frontends/openresponses/compact_test.go::TestCompact_RoutesCanonicalOperationToNormalExecutor"}},
	{Feature: "extensions", Frontend: []string{"frontend.opaque-extension-type"}, Core: []string{"core.admission"}, Backend: []string{"backend.opaque-extension-type"}, ScenarioIDs: []string{"opaque-extension-type"}, ExecutableTests: []string{"internal/plugins/backends/openresponsescompat/content_extension_admission_test.go::TestBackend_ExtensionContentPartDeclaredRoundTrips", "internal/plugins/backends/openresponsescompat/content_extension_admission_test.go::TestBackend_ExtensionContentPartMismatchFailsBeforeNetwork"}},
	{Feature: "cancellation", Frontend: []string{"frontend.cancellation"}, Core: []string{"core.output-commitment"}, Backend: []string{"backend.cancellation"}, Sentinel: []string{"builtin-openresponses-sse"}, ScenarioIDs: []string{"cancellation"}, ExecutableTests: []string{"internal/core/runtime/blocker3_ownership_convergence_test.go::TestBlocker3_ALegCancellation_SingleCancelAndClose"}},
	{Feature: "failover", Frontend: []string{"frontend.text-streaming"}, Core: []string{"core.frozen-failover"}, Backend: []string{"backend.text-streaming"}, Sentinel: []string{"builtin-openresponses-sse"}, ScenarioIDs: []string{"text-streaming"}, ExecutableTests: []string{"internal/testkit/conformance/deployment_test.go::TestFailureInjection_MultipleCandidatesFailOver"}},
	{Feature: "no_retry_visible_output", Frontend: []string{"frontend.text-streaming"}, Core: []string{"core.output-commitment"}, Backend: []string{"backend.recoverable-error"}, Sentinel: []string{"builtin-openresponses-sse"}, ScenarioIDs: []string{"recoverable-error"}, ExecutableTests: []string{"internal/core/runtime/plugin_failure_ownership_test.go::TestPostOutput_NoReplayAfterCommit", "internal/testkit/conformance/agentloopguard_preferred_transport_e2e_test.go::TestPreferredProtocolTransportE2E_noFailoverOrReplayAfterClientVisibleCommitment"}},
	{Feature: "connector_host", Backend: []string{"connector.negotiate-execute-close"}, Profile: []string{"profile.family-binding"}, Protocol: []string{"backendplugin.v1"}, Sentinel: []string{"connector-openresponses-sse"}, ScenarioIDs: []string{"lifecycle-close", "close-idempotent"}, ExecutableTests: []string{"internal/testkit/conformance/sentinel_test.go::TestBoundedSentinelComposition"}},
}

func ReleaseCriticalFeatureOwners() []FeatureOwner {
	out := make([]FeatureOwner, len(releaseCriticalFeatureOwners))
	copy(out, releaseCriticalFeatureOwners)
	return out
}

func ValidateFeatureOwnership() error {
	corpus := semantic.BaselineScenarioCorpus()
	root := filepath.Clean(filepath.Join("..", "..", ".."))
	var inventory struct {
		RequiredFeatureIDs []string `json:"required_feature_ids"`
	}
	data, err := os.ReadFile(filepath.Join(root, "internal", "testkit", "conformance", "testdata", "baseline_cartesian_inventory.json"))
	if err != nil {
		return fmt.Errorf("read baseline feature inventory: %w", err)
	}
	if err := json.Unmarshal(data, &inventory); err != nil {
		return fmt.Errorf("decode baseline feature inventory: %w", err)
	}
	owned := make(map[string]bool, len(releaseCriticalFeatureOwners))
	sentinelIDs := make(map[string]bool)
	for _, tc := range conformance.BoundedSentinelCases() {
		sentinelIDs[tc.ID] = true
	}
	for _, owner := range releaseCriticalFeatureOwners {
		owned[owner.Feature] = true
		if strings.TrimSpace(owner.Feature) == "" {
			return fmt.Errorf("feature owner has empty feature")
		}
		if len(owner.Frontend)+len(owner.Core)+len(owner.Backend)+len(owner.Profile)+len(owner.Protocol)+len(owner.Sentinel) == 0 {
			return fmt.Errorf("feature %q has no owner", owner.Feature)
		}
		if len(owner.ScenarioIDs) == 0 {
			return fmt.Errorf("feature %q has no executable scenario ownership", owner.Feature)
		}
		if len(owner.ExecutableTests) == 0 {
			return fmt.Errorf("feature %q has no executable behavior test", owner.Feature)
		}
		for _, ref := range owner.ExecutableTests {
			parts := strings.SplitN(ref, "::", 2)
			if len(parts) != 2 {
				return fmt.Errorf("feature %q has malformed executable owner %q", owner.Feature, ref)
			}
			source, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(parts[0])))
			if err != nil || !strings.Contains(string(source), "func "+parts[1]+"(") {
				return fmt.Errorf("feature %q executable owner is not present: %q", owner.Feature, ref)
			}
		}
		if owner.Feature == "connector_host" && len(owner.Sentinel) == 0 {
			return fmt.Errorf("connector host feature has no real-stack owner")
		}
		for _, id := range owner.Sentinel {
			if !sentinelIDs[id] {
				return fmt.Errorf("feature %q links unknown sentinel %q", owner.Feature, id)
			}
		}
		for _, id := range append(append([]string{}, owner.Frontend...), owner.Backend...) {
			if strings.HasPrefix(id, "frontend.") || strings.HasPrefix(id, "backend.") {
				if !slices.ContainsFunc(corpus, func(sc semantic.ScenarioDescriptor) bool {
					return string(sc.ID) == strings.TrimPrefix(strings.TrimPrefix(id, "frontend."), "backend.")
				}) {
					return fmt.Errorf("feature %q links unknown scenario owner %q", owner.Feature, id)
				}
			}
		}
	}
	for _, feature := range inventory.RequiredFeatureIDs {
		if !owned[feature] {
			return fmt.Errorf("baseline feature %q has no executable owner", feature)
		}
	}
	return nil
}
