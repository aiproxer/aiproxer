package adapter

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func TestEventToAipapi_ExactReasoningPart(t *testing.T) {
	t.Parallel()

	dialect := string(aipapi.ReasoningDialectOpenAIResponsesItemV1)
	opaque := json.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"encrypted-state"}`)
	dto := backendplugin.CanonicalEvent{
		Kind:             backendplugin.EventReasoningPart,
		ReasoningDialect: &dialect,
		ReasoningOpaque:  opaque,
	}
	wire, err := backendplugin.CanonicalEventToProto(&dto)
	if err != nil {
		t.Fatal(err)
	}
	back, err := backendplugin.CanonicalEventFromProto(wire)
	if err != nil {
		t.Fatal(err)
	}
	event, err := eventToAipapi(back)
	if err != nil {
		t.Fatal(err)
	}
	if event.Reasoning == nil || event.Reasoning.Dialect != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		t.Fatalf("reasoning = %+v", event.Reasoning)
	}
	if string(event.Reasoning.Opaque) != string(opaque) {
		t.Fatalf("opaque = %s, want %s", event.Reasoning.Opaque, opaque)
	}
}

// Claim: a plugin reasoning event carrying only the Responses opaque
// envelope (no exact DTO fields) is canonicalized at the host adapter:
// the resulting part carries identity, status, and exact fields from the
// envelope, so OpenResponses egress surfaces top-level fields under the
// upstream identity instead of leaking the raw envelope under a minted ID
// (#2886 ABI canonicalization follow-up; Codex connector shape).
// Source: canonicalize-at-producers — the adapter is the producer of the
// host-side canonical event.
// Mutant: copy ReasoningOpaque without filling carriers -> part has no
// ID/status/exact fields -> FAIL.
func TestEventToAipapi_EnvelopeCarriersFill2886(t *testing.T) {
	t.Parallel()
	dialect := string(aipapi.ReasoningDialectOpenAIResponsesItemV1)
	opaque := json.RawMessage(`{"id":"rs_up","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"content":[{"type":"reasoning_text","text":"body"}],"encrypted_content":"enc-opaque","status":"incomplete"}`)
	dto := backendplugin.CanonicalEvent{
		Kind:             backendplugin.EventReasoningPart,
		ReasoningDialect: &dialect,
		ReasoningOpaque:  opaque,
	}
	event, err := eventToAipapi(&dto)
	if err != nil {
		t.Fatal(err)
	}
	rp := event.Reasoning
	if rp == nil {
		t.Fatal("reasoning is nil")
	}
	if rp.ID != "rs_up" || rp.Status != aipapi.ItemStatusIncomplete {
		t.Fatalf("identity carriers = %q/%q, want rs_up/incomplete", rp.ID, rp.Status)
	}
	if !rp.SummaryPresent || !strings.Contains(string(rp.Summary), "plan") {
		t.Fatalf("summary carrier = %s present=%v, want plan summary", rp.Summary, rp.SummaryPresent)
	}
	if !rp.ContentPresent || !strings.Contains(string(rp.Content), "body") {
		t.Fatalf("content carrier = %s present=%v, want body content", rp.Content, rp.ContentPresent)
	}
	if !rp.EncryptedContentPresent || string(rp.EncryptedContent) != `"enc-opaque"` {
		t.Fatalf("encrypted carrier = %s present=%v, want enc-opaque", rp.EncryptedContent, rp.EncryptedContentPresent)
	}
	if string(rp.Opaque) != string(opaque) {
		t.Fatalf("opaque envelope must be preserved verbatim, got %s", rp.Opaque)
	}
}

// Claim: where the plugin's explicit DTO fields and its envelope disagree,
// a canonizable envelope is the complete authority for exact carriers:
// fields it carries win, and fields it omits clear any DTO value, so both
// egress directions show one history (#2886). Envelope-reading egress
// (Responses) replays only the opaque bytes, while carrier-reading egress
// (OpenResponses) replays only the carriers; a DTO-filled gap would make
// the two histories diverge in presence.
// Source: decision (ii) of the ABI canonicalization slice — envelope is
// authoritative, conflicts are resolved explicitly, never silently split
// across directions.
// Mutant: DTO fields fill envelope gaps -> encrypted_content replays as
// explicit null toward OpenResponses but is absent toward Responses -> FAIL.
func TestEventToAipapi_EnvelopeWinsOverDTOExactFields2886(t *testing.T) {
	t.Parallel()
	dialect := string(aipapi.ReasoningDialectOpenAIResponsesItemV1)
	dto := backendplugin.CanonicalEvent{
		Kind:                      backendplugin.EventReasoningPart,
		ReasoningDialect:          &dialect,
		ReasoningOpaque:           json.RawMessage(`{"id":"rs_up","summary":[{"type":"summary_text","text":"envelope"}]}`),
		ReasoningSummary:          backendplugin.RawJSONFromBytes(json.RawMessage(`[{"type":"summary_text","text":"dto"}]`)),
		ReasoningEncryptedContent: backendplugin.RawJSONNullValue(),
	}
	event, err := eventToAipapi(&dto)
	if err != nil {
		t.Fatal(err)
	}
	rp := event.Reasoning
	if rp == nil {
		t.Fatal("reasoning is nil")
	}
	if !strings.Contains(string(rp.Summary), "envelope") || strings.Contains(string(rp.Summary), "dto") {
		t.Fatalf("envelope summary must win over DTO summary, got %s", rp.Summary)
	}
	if rp.EncryptedContentPresent || len(rp.EncryptedContent) != 0 {
		t.Fatalf("envelope without encrypted_content must clear the DTO value, got %s present=%v", rp.EncryptedContent, rp.EncryptedContentPresent)
	}
	if rp.ID != "rs_up" {
		t.Fatalf("identity must come from the envelope, got %q", rp.ID)
	}
}

// Claim: a non-canonizable Responses envelope and a foreign-dialect opaque
// payload both pass through the adapter unchanged (no carriers invented,
// no event error) — canonicalization is best-effort at the boundary, and
// mid-stream failure is worse than explicit pass-through (#2886).
// Source: decision (iii) — producers guarantee carriers; leftovers are
// explicit, never silently dropped or fatal mid-stream.
// Mutant: error the event or fabricate carriers -> FAIL.
func TestEventToAipapi_UncanonicalizableEnvelopePassesThrough2886(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		dialect string
		opaque  string
	}{
		"malformed responses envelope": {dialect: string(aipapi.ReasoningDialectOpenAIResponsesItemV1), opaque: `{"id":123,"summary":[]}`},
		"foreign opaque":               {dialect: string(aipapi.ReasoningDialectAnthropicRedactedThinkingV1), opaque: `{"type":"redacted_thinking","data":"abc123"}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dto := backendplugin.CanonicalEvent{
				Kind:             backendplugin.EventReasoningPart,
				ReasoningDialect: &tc.dialect,
				ReasoningOpaque:  json.RawMessage(tc.opaque),
			}
			event, err := eventToAipapi(&dto)
			if err != nil {
				t.Fatal(err)
			}
			rp := event.Reasoning
			if rp == nil {
				t.Fatal("reasoning is nil")
			}
			if rp.ID != "" || rp.Status != "" || rp.SummaryPresent || rp.EncryptedContentPresent {
				t.Fatalf("carriers must stay empty for passthrough, got %+v", rp)
			}
			if string(rp.Opaque) != tc.opaque {
				t.Fatalf("opaque must pass through verbatim, got %s", rp.Opaque)
			}
		})
	}
}

// Claim: a non-canonizable Responses envelope retained alongside DTO
// exact fields passes through with the DTO carriers intact, and the
// operator warning says so accurately: it records the fixed,
// content-free failure reason, never claims no carriers exist, and never
// copies envelope bytes into the log (#2886, Vision: no hidden degradation).
// Source: decision (iii) — pass-through is explicit and observable.
// Mutant: log "passing through without canonical carriers" (or drop the
// reason) while DTO carriers ride along -> FAIL. Not parallel: it swaps
// the process-wide slog default, following omission_warning_test.go.
func TestEventToAipapi_UncanonicalizableEnvelopeWarnsAccurately2886(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	dialect := string(aipapi.ReasoningDialectOpenAIResponsesItemV1)
	dto := backendplugin.CanonicalEvent{
		Kind:             backendplugin.EventReasoningPart,
		ReasoningDialect: &dialect,
		ReasoningOpaque:  json.RawMessage(`{"id":123,"summary":[]}`),
		ReasoningSummary: backendplugin.RawJSONFromBytes(json.RawMessage(`[{"type":"summary_text","text":"dto"}]`)),
	}
	event, err := eventToAipapi(&dto)
	if err != nil {
		t.Fatal(err)
	}
	rp := event.Reasoning
	if rp == nil || !rp.SummaryPresent || !strings.Contains(string(rp.Summary), "dto") {
		t.Fatalf("DTO summary must survive passthrough, got %+v", rp)
	}
	recorded := logs.String()
	if got := strings.Count(recorded, "passing through unchanged"); got != 1 {
		t.Fatalf("operator warnings = %d, want exactly one accurate warning; log=%s", got, recorded)
	}
	if strings.Contains(recorded, "without canonical carriers") {
		t.Fatalf("warning must not deny retained DTO carriers; log=%s", recorded)
	}
	if !strings.Contains(recorded, "invalid id") {
		t.Fatalf("warning must record the fixed failure reason; log=%s", recorded)
	}
	// The envelope id (123) must not reach the warning text. Scope the
	// check to the msg/reason fields: the record's timestamp is not
	// warning content and its digits can contain "123" by chance.
	for line := range strings.SplitSeq(recorded, "\n") {
		if !strings.Contains(line, "passing through unchanged") {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("warning record must be one JSON line: %v; log=%s", err, recorded)
		}
		msg, _ := record["msg"].(string)
		reason, _ := record["reason"].(string)
		if strings.Contains(msg+reason, "123") {
			t.Fatalf("warning must not copy envelope content; log=%s", recorded)
		}
	}
}

// Claim: a canonizable envelope whose id exceeds the host event ID
// limit passes through unchanged (DTO carriers preserved) instead of
// failing event conversion mid-stream (#2886 review remediation).
// Source: canonicalization is best-effort at this boundary and must
// never fail a stream mid-flight; validateReasoningPart bounds
// ReasoningPart.ID at MaxRefStringBytes.
// Mutant: ApplyTo unconditionally -> ValidateEventEnvelope rejects the
// oversize id and eventToAipapi returns an error -> FAIL.
func TestEventToAipapi_OversizeEnvelopeIDPassesThrough2886(t *testing.T) {
	t.Parallel()
	dialect := string(aipapi.ReasoningDialectOpenAIResponsesItemV1)
	longID := strings.Repeat("r", aipapi.MaxRefStringBytes+1)
	opaque := json.RawMessage(`{"id":"` + longID + `","summary":[]}`)
	dto := backendplugin.CanonicalEvent{
		Kind:             backendplugin.EventReasoningPart,
		ReasoningDialect: &dialect,
		ReasoningOpaque:  opaque,
		ReasoningSummary: backendplugin.RawJSONFromBytes(json.RawMessage(`[{"type":"summary_text","text":"dto"}]`)),
	}
	event, err := eventToAipapi(&dto)
	if err != nil {
		t.Fatalf("oversize envelope id must not fail the event: %v", err)
	}
	rp := event.Reasoning
	if rp == nil {
		t.Fatal("reasoning is nil")
	}
	if rp.ID != "" {
		t.Fatalf("oversize id must not be applied, got %d bytes", len(rp.ID))
	}
	if !rp.SummaryPresent || !strings.Contains(string(rp.Summary), "dto") {
		t.Fatalf("DTO summary must survive passthrough, got %s present=%v", rp.Summary, rp.SummaryPresent)
	}
	if string(rp.Opaque) != string(opaque) {
		t.Fatal("opaque must pass through verbatim")
	}
}

func TestEventToAipapi_preservesExactReasoningFields(t *testing.T) {
	t.Parallel()

	dialect := string(aipapi.ReasoningDialectOpenAIResponsesItemV1)
	summary := json.RawMessage(`[{"type":"summary_text","text":"s"}]`)
	content := json.RawMessage(`[{"type":"output_text","text":"t"}]`)
	dto := backendplugin.CanonicalEvent{
		Kind:                      backendplugin.EventReasoningPart,
		ReasoningDialect:          &dialect,
		ReasoningSummary:          backendplugin.RawJSONFromBytes(summary),
		ReasoningContent:          backendplugin.RawJSONFromBytes(content),
		ReasoningEncryptedContent: backendplugin.RawJSONNullValue(),
	}
	wire, err := backendplugin.CanonicalEventToProto(&dto)
	if err != nil {
		t.Fatal(err)
	}
	back, err := backendplugin.CanonicalEventFromProto(wire)
	if err != nil {
		t.Fatal(err)
	}
	event, err := eventToAipapi(back)
	if err != nil {
		t.Fatal(err)
	}
	rp := event.Reasoning
	if rp == nil {
		t.Fatal("reasoning is nil")
	}
	if !rp.SummaryPresent || string(rp.Summary) != string(summary) {
		t.Fatalf("summary=%s present=%v", rp.Summary, rp.SummaryPresent)
	}
	if !rp.ContentPresent || string(rp.Content) != string(content) {
		t.Fatalf("content=%s present=%v", rp.Content, rp.ContentPresent)
	}
	if !rp.EncryptedContentPresent || string(rp.EncryptedContent) != "null" {
		t.Fatalf("encrypted_content=%s present=%v", rp.EncryptedContent, rp.EncryptedContentPresent)
	}
}

// Claim: a replay-enabled plugin backend claims the openresponses dialect
// exactly when the call's openresponses reasoning parts are bridgeable by
// the shared converter — the same eligibility execution enforces — and
// never otherwise, so admission is lossless only where the host bridge
// will actually deliver (#2886 plugin bridge follow-up).
// Source: plugin backends declare Responses replay support
// (replaySupportFromProfile); the host bridge extends that claim to the
// openresponses dialect per call.
// Mutant: claim the dialect unconditionally -> ID-less parts admitted
// losslessly then fail in the plugin -> FAIL. Never claim it -> bridgeable
// history degraded at admission for no reason -> FAIL.
func TestReplaySupportForCall_PluginOpenResponsesBridge2886(t *testing.T) {
	t.Parallel()
	profile := backendplugin.ResolvedProfile{ReasoningReplaySupported: true}
	exactNeg := backendplugin.Negotiation{Compatible: true, NegotiatedMinor: backendplugin.ProtocolMinorExactOpenResponsesFields, EnabledFeatures: []string{backendplugin.FeatureExactOpenResponsesFields}}
	contains := func(support aipapi.ReasoningReplaySupport, d aipapi.ReasoningDialect) bool {
		for _, got := range support.Dialects {
			if aipapi.NormalizeReasoningDialect(got) == d {
				return true
			}
		}
		return false
	}
	embedded := func(id string) aipapi.Call {
		return aipapi.Call{Items: []aipapi.Item{
			{Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}},
			{Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{
				{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
					ID:             id,
					Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
					Summary:        json.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
					SummaryPresent: true,
				}},
				{Kind: aipapi.ContentPartText, Text: "answer"},
			}},
		}}
	}
	if got := replaySupportForCall(profile, embedded("rs_2"), exactNeg); !contains(got, aipapi.ReasoningDialectOpenAIResponsesItemV1) || !contains(got, aipapi.ReasoningDialectOpenResponsesItemV1) {
		t.Fatalf("bridgeable embedded part must claim both dialects, got %v", got.Dialects)
	}
	if got := replaySupportForCall(profile, embedded(""), exactNeg); contains(got, aipapi.ReasoningDialectOpenResponsesItemV1) {
		t.Fatalf("ID-less embedded part must not claim the openresponses dialect, got %v", got.Dialects)
	}
	plain := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}}}
	if got := replaySupportForCall(profile, plain, exactNeg); len(got.Dialects) != 1 || !contains(got, aipapi.ReasoningDialectOpenAIResponsesItemV1) {
		t.Fatalf("call without reasoning must keep the plain responses claim, got %v", got.Dialects)
	}
	if got := replaySupportForCall(profile, embedded("rs_2"), backendplugin.Negotiation{}); contains(got, aipapi.ReasoningDialectOpenResponsesItemV1) {
		t.Fatalf("without exact-fields negotiation the bridge cannot deliver, so no openresponses claim expected, got %v", got.Dialects)
	}
	if got := replaySupportForCall(backendplugin.ResolvedProfile{}, embedded("rs_2"), exactNeg); len(got.Dialects) != 0 {
		t.Fatalf("replay-disabled profile must claim nothing, got %v", got.Dialects)
	}
}
