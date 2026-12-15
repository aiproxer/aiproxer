package acceptance

// Journey is one required tier-1 acceptance journey: an exact test function
// name in this package plus the product behavior it protects.
type Journey struct {
	ID       string
	Protects string
}

// Required lists every tier-1 journey. The tier census fails when this list
// and the TestAcceptance_* test functions in the package disagree, so a
// journey cannot exist without being registered, or be registered without
// existing. Keep the set small and curated: composition, routing, failover,
// reload, and protocol-pair claims only.
var Required = []Journey{
	{ID: "TestAcceptance_Routing_UnqualifiedModel_UsesAdvertisedDefaultRoute", Protects: "an unqualified client model is served by the backend and native model the operator read model advertises as the default route"},
	{ID: "TestAcceptance_ProtocolPair_StreamedChatText_EndsWithStopAndUsage", Protects: "the OpenAI-legacy frontend to compatible backend pair streams joined text ending in a stop finish_reason, [DONE], and the upstream usage, from the exact translated request"},
	{ID: "TestAcceptance_ProtocolPair_CollectedAnthropicText_EndsWithEndTurn", Protects: "the Anthropic frontend to OpenAI-compatible backend pair collects text into an Anthropic message with stop_reason end_turn and translated usage"},
	{ID: "TestAcceptance_Failover_PreOutputUpstreamError_ServesFromFallbackCandidate", Protects: "a pre-output upstream error fails over to the next route candidate, which receives the translated request and serves the client turn"},
	{ID: "TestAcceptance_Reload_ValidBaseURLRewrite_SwitchesServingUpstream", Protects: "a published reload that rewrites a backend base URL switches serving to the new upstream for the same route"},
	{ID: "TestAcceptance_DegradationPolicy_AnthropicTopK_DegradeServesRejectRefusesBeforeUpstream", Protects: "the operator protocol-compatibility policy: degrade serves an unrepresentable field with exactly one observable protocol_field_degraded log event, reject refuses the same request before any upstream I/O"},
	{ID: "TestAcceptance_Continuity_HistoryAcrossFailoverBetweenTurns_PreservedInOrderOnFallback", Protects: "multi-turn history submitted on turn two reaches the fallback candidate intact and in order when the primary fails between turns, after serving turn one"},
	{ID: "TestAcceptance_Reload_InvalidConfigRewrite_KeepsServingPreviousUpstream", Protects: "an invalid reload candidate is rejected and the previous generation keeps serving the same route"},
	{ID: "TestAcceptance_ResponseTranscripts_VendorWireReplaysToClientTerminal", Protects: "doc-cited vendor response transcripts (SSE terminals, partial tool calls, reasoning blocks, refusals, error shapes) replay verbatim upstream and reach every frontend as the documented client-visible outcome"},
	{ID: "TestAcceptance_TierRegistry_MatchesJourneyTestFunctions", Protects: "the tier-1 registry and the journey test functions cannot drift apart"},
	{ID: "TestAcceptance_BlackBoxTier_DeclaresBinaryAcceptanceTargets", Protects: "tier 2 stays wired: make verify-product and make test-stock-sdk-matrix exist and the productsmoke registry is non-empty"},
	{ID: "TestAcceptance_CanonicalBenchmarks_CoverDeclaredHotPaths", Protects: "make bench and make bench-compare share the canonical Makefile BENCH_PACKAGES hot-path set, and every listed package carries benchmarks"},
}
