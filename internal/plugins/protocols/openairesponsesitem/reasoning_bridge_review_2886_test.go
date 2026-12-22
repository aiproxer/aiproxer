package openairesponsesitem_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openairesponsesitem"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func bridgedEnvelope2886(t *testing.T, rp *aipapi.ReasoningPart) map[string]jsoncodec.RawMessage {
	t.Helper()
	if rp == nil {
		t.Fatal("bridged part is nil")
	}
	var env map[string]jsoncodec.RawMessage
	if err := json.Unmarshal(rp.Opaque, &env); err != nil {
		t.Fatalf("unmarshal bridged envelope %s: %v", rp.Opaque, err)
	}
	return env
}

func summaryTexts2886(t *testing.T, raw jsoncodec.RawMessage) []string {
	t.Helper()
	var items []struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("unmarshal summary %s: %v", raw, err)
	}
	out := []string{}
	for _, it := range items {
		out = append(out, it.Text)
	}
	return out
}

func bigSummary2886(targetLen int) jsoncodec.RawMessage {
	// Build a valid summary_text array of exactly targetLen bytes (ASCII
	// text needs no JSON escaping beyond the wrapper measured here).
	wrapper := len(`[{"type":"summary_text","text":""}]`)
	text := strings.Repeat("s", targetLen-wrapper)
	raw, _ := json.Marshal([]struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{{Type: "summary_text", Text: text}})
	return raw
}

// Claim: a content-only openresponses reasoning part (Content present,
// Summary absent, Text derived from Content by DecodeItem) bridges with
// an empty summary, never a summary synthesized from the derived text:
// the client sent content only, and duplicating it into summary fabricates
// a field on the Responses wire.
// Source: DecodeItem derives Text from Content for the legacy carrier;
// the bridge text-only synthesis is only for parts with no exact fields.
// Mutant: synthesize summary from Text whenever Summary is absent ->
// envelope carries both summary and content copies of "step 1" -> FAIL.
func TestBridgeOpenResponsesReasoningPart_ContentOnlyNoFabricatedSummary2886(t *testing.T) {
	t.Parallel()
	part := &aipapi.ReasoningPart{
		ID:             "rs_1",
		Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
		Content:        jsoncodec.RawMessage(`[{"type":"reasoning_text","text":"step 1"}]`),
		ContentPresent: true,
		Text:           "step 1",
	}
	out, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(part, "", "completed")
	if err != nil {
		t.Fatalf("content-only part must bridge: %v", err)
	}
	env := bridgedEnvelope2886(t, out)
	if got := summaryTexts2886(t, env["summary"]); len(got) != 0 {
		t.Fatalf("content-only bridge must emit empty summary, got texts %v (envelope %s)", got, out.Opaque)
	}
	if !strings.Contains(string(env["content"]), "step 1") {
		t.Fatalf("content must survive bridging, got %s", out.Opaque)
	}
}

// Claim: the bridge either preserves a part's Text payload in the envelope
// or fails closed. Text that is not a derived projection of the present
// Summary/Content fields (e.g. summary=[] plus a legacy reasoning text)
// must not vanish silently under a lossless admission claim.
// Source: BridgeOpenResponsesReasoningPart is the shared admission/
// execution eligibility definition; DecodeItem can produce
// SummaryPresent with Text from the legacy reasoning field (#2886).
// Mutant: take the Summary branch and ignore Text -> envelope summary=[]
// while "step 1" is dropped -> FAIL.
func TestBridgeOpenResponsesReasoningPart_DistinctTextFailsClosed2886(t *testing.T) {
	t.Parallel()
	part := &aipapi.ReasoningPart{
		ID:             "rs_1",
		Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent: true,
		Text:           "distinct step",
	}
	out, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(part, "", "completed")
	if err == nil {
		t.Fatalf("distinct Text alongside Summary must fail closed, got envelope %s", outOpaqueForTest(out))
	}
	if out != nil {
		t.Fatalf("failed bridge must not return a part, got %+v", out)
	}
}

// Claim: Text that merely restates the Summary (the producer contract:
// frontends derive Text from Summary) bridges without synthesis and
// without failing closed; the summary already carries the text once.
// Source: openai-responses frontend decode sets Text=reasoningSummaryText
// alongside Summary; stream assembly leaves Text empty.
// Mutant: fail closed on any Text alongside Summary -> every
// frontend-decoded Responses-origin part becomes unbridgeable -> FAIL.
func TestBridgeOpenResponsesReasoningPart_DerivedTextBridges2886(t *testing.T) {
	t.Parallel()
	part := &aipapi.ReasoningPart{
		ID:             "rs_1",
		Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent: true,
		Text:           "plan",
	}
	out, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(part, "", "completed")
	if err != nil {
		t.Fatalf("derived duplicate Text must bridge: %v", err)
	}
	env := bridgedEnvelope2886(t, out)
	if got := summaryTexts2886(t, env["summary"]); len(got) != 1 || got[0] != "plan" {
		t.Fatalf("summary must carry plan once, got %v (%s)", got, out.Opaque)
	}
}

// Claim: an empty Summary (`[]`) with legacy Text and no Content preserves
// the text by synthesizing the summary from it (the established text-only
// mapping), instead of emitting an empty summary and dropping the text.
// Source: DecodeItem produces SummaryPresent=true with `[]` when the wire
// carries summary:[] alongside a legacy reasoning string (#2886).
// Mutant: treat presence alone as carried -> envelope summary=[] drops
// "step 1" -> FAIL.
func TestBridgeOpenResponsesReasoningPart_EmptySummaryWithTextSynthesizes2886(t *testing.T) {
	t.Parallel()
	part := &aipapi.ReasoningPart{
		ID:             "rs_1",
		Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
		Summary:        jsoncodec.RawMessage(`[]`),
		SummaryPresent: true,
		Text:           "step 1",
	}
	out, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(part, "", "completed")
	if err != nil {
		t.Fatalf("empty summary plus Text must bridge by synthesis: %v", err)
	}
	env := bridgedEnvelope2886(t, out)
	if got := summaryTexts2886(t, env["summary"]); len(got) != 1 || got[0] != "step 1" {
		t.Fatalf("synthesized summary must carry the text, got %v (%s)", got, out.Opaque)
	}
}

func outOpaqueForTest(p *aipapi.ReasoningPart) string {
	if p == nil {
		return "<nil>"
	}
	return string(p.Opaque)
}

// Claim: a part whose bridged envelope would exceed MaxReasoningOpaqueBytes
// is unbridgeable (CanonizeReasoningItemOpaque rejects oversize envelopes),
// so admission withholds the dialect and execution agrees instead of
// admitting losslessly and failing bridged Validate mid-attempt.
// Source: the bridge is the single eligibility definition; bridged parts
// must satisfy the same validateReasoningPart bounds execution enforces
// via ProjectItemsToLegacyView (#2886).
// Mutant: bypass canonization or its size bound -> oversize envelope
// returned -> FAIL.
func TestBridgeOpenResponsesReasoningPart_EnvelopExceedsOpaqueLimit2886(t *testing.T) {
	t.Parallel()
	summary := bigSummary2886(aipapi.MaxPartJSONBytes - 10)
	if len(summary) > aipapi.MaxPartJSONBytes {
		t.Fatalf("fixture summary must itself be within limits, len=%d", len(summary))
	}
	part := &aipapi.ReasoningPart{
		ID:             "rs_1",
		Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
		Summary:        summary,
		SummaryPresent: true,
	}
	out, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(part, "", "completed")
	if err == nil {
		t.Fatalf("envelope over MaxReasoningOpaqueBytes must be unbridgeable, got opaque len=%d limit=%d", len(outOpaqueForTest(out)), aipapi.MaxReasoningOpaqueBytes)
	}
}

// Claim: a part whose identity exceeds MaxRefStringBytes is unbridgeable:
// the envelope canonizer bounds total size but not ID length, while
// validateReasoningPart bounds ReasoningPart.ID, so an over-limit ID would
// bridge cleanly and fail execution Validate.
// Source: bridged parts must satisfy the same bounds execution enforces
// (#2886).
// Mutant: skip the ID bound in the bridge -> 9000-byte ID bridges and
// bridged Validate fails mid-attempt -> FAIL.
func TestBridgeOpenResponsesReasoningPart_IDExceedsLimit2886(t *testing.T) {
	t.Parallel()
	part := &aipapi.ReasoningPart{
		ID:             strings.Repeat("r", aipapi.MaxRefStringBytes+1),
		Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
		Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
		SummaryPresent: true,
	}
	if out, err := openairesponsesitem.BridgeOpenResponsesReasoningPart(part, "", "completed"); err == nil {
		t.Fatalf("over-limit ID must be unbridgeable, got part with ID len=%d", len(out.ID))
	}
}

// Claim: when the bridged call's total reasoning payload would exceed
// MaxReasoningBytesPerCall (each part individually within limits), the
// call-level bridge fails so admission and execution agree. Each part
// is text-only: Text = MaxReasoningTextBytes-4096 fits the per-part
// text cap, the input total is 4x that (< MaxReasoningBytesPerCall),
// and the synthesized summary envelope is Text+framing, within the
// 4096 margin under MaxReasoningOpaqueBytes. The bridged payload per
// item is Text plus that opaque envelope plus ID/status carriers
// (~16MiB), so the bridged total exceeds the per-call aggregate.
// Source: Call.Validate totals ReasoningPayloadBytes across the call;
// bridging adds envelope framing the input payload did not carry (#2886).
// Mutant: check only per-part limits -> four near-cap text parts bridge
// cleanly, admission claims lossless, bridged Validate fails the
// per-call total -> FAIL.
func TestBridgeOpenResponsesReasoningCall_TotalReasoningBytes2886(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("t", aipapi.MaxReasoningTextBytes-4096)
	mk := func(id string) aipapi.Item {
		return aipapi.Item{
			Kind: aipapi.ItemKindReasoning, ID: id, Status: aipapi.ItemStatusCompleted,
			Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
				Dialect: aipapi.ReasoningDialectOpenResponsesItemV1,
				Text:    text,
			}},
		}
	}
	call := aipapi.Call{Items: []aipapi.Item{mk("rs_1"), mk("rs_2"), mk("rs_3"), mk("rs_4")}}
	if err := call.Validate(); err != nil {
		t.Fatalf("fixture input call must itself validate: %v", err)
	}
	if _, err := openairesponsesitem.BridgeOpenResponsesReasoningCall(call); err == nil {
		t.Fatal("bridged total over MaxReasoningBytesPerCall must be unbridgeable")
	}
	if openairesponsesitem.CanBridgeOpenResponsesReasoningCall(call) {
		t.Fatal("read-only eligibility must agree: oversize bridged total is unbridgeable")
	}
}

// Claim: the read-only eligibility check agrees with execution bridging
// (bridgeable -> true, unbridgeable -> false) without mutating the input
// call, so admission never deep-clones a call it discards.
// Source: ResponsesReplaySupportForCall runs the bridge purely as an
// eligibility definition (#2886); BridgeOpenResponsesReasoningCall clones
// lazily only when mutating for execution.
// Mutant: implement the check via the mutating bridge -> admission clones
// the whole call per candidate (and any write-back bug mutates input)
// -> FAIL on the mutation assertions.
func TestCanBridgeOpenResponsesReasoningCall2886(t *testing.T) {
	t.Parallel()
	good := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
				ID:             "rs_1",
				Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
				Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
				SummaryPresent: true,
			}},
			{Kind: aipapi.ContentPartText, Text: "answer"},
		},
	}}}
	orig := good.Items[0].Content[0].Reasoning
	if !openairesponsesitem.CanBridgeOpenResponsesReasoningCall(good) {
		t.Fatal("bridgeable call must be eligible")
	}
	if good.Items[0].Content[0].Reasoning != orig {
		t.Fatal("eligibility check must not mutate the input call")
	}
	if aipapi.NormalizeReasoningDialect(good.Items[0].Content[0].Reasoning.Dialect) != aipapi.ReasoningDialectOpenResponsesItemV1 {
		t.Fatal("eligibility check must not rewrite the input dialect")
	}

	bad := aipapi.Call{Items: []aipapi.Item{{
		Kind: aipapi.ItemKindMessage, ID: "msg-1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant,
		Content: []aipapi.ContentPart{
			{Kind: aipapi.ContentPartReasoning, Reasoning: &aipapi.ReasoningPart{
				Dialect:        aipapi.ReasoningDialectOpenResponsesItemV1,
				Summary:        jsoncodec.RawMessage(`[{"type":"summary_text","text":"plan"}]`),
				SummaryPresent: true,
			}},
		},
	}}}
	if openairesponsesitem.CanBridgeOpenResponsesReasoningCall(bad) {
		t.Fatal("ID-less embedded part must be ineligible")
	}
}
