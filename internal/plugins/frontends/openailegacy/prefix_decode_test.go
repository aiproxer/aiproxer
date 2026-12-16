package openailegacy_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// defaultOpts returns a DecodeOptions suitable for resume decode tests.
func resumeOpts() openailegacy.DecodeOptions {
	return openailegacy.DecodeOptions{RouteSelector: "stub:gpt-4o-mini"}
}

// emptyPrefix returns a not-present VerifiedPrefix (triggers cold decode).
func emptyPrefix() prefixreuse.VerifiedPrefix { return prefixreuse.VerifiedPrefix{} }

// mustColdDecode calls DecodeChatRequest and fatals on error.
func mustColdDecode(t *testing.T, body string) *openailegacy.DecodedChat {
	t.Helper()
	d, err := openailegacy.DecodeChatRequest([]byte(body), resumeOpts())
	if err != nil {
		t.Fatalf("cold decode: %v", err)
	}
	return d
}

// mustResumeDecode calls DecodeChatRequestResume and fatals on error.
func mustResumeDecode(t *testing.T, body string, prefix prefixreuse.VerifiedPrefix) (*openailegacy.DecodedChat, []prefixreuse.DecodedItem) {
	t.Helper()
	d, items, err := openailegacy.DecodeChatRequestResume([]byte(body), resumeOpts(), prefix)
	if err != nil {
		t.Fatalf("resume decode: %v", err)
	}
	return d, items
}

// assertDecodedChatEqual checks that two DecodedChat values are semantically identical.
func assertDecodedChatEqual(t *testing.T, want, got *openailegacy.DecodedChat) {
	t.Helper()
	if want.Stream != got.Stream {
		t.Errorf("Stream: want %v got %v", want.Stream, got.Stream)
	}
	if want.Model != got.Model {
		t.Errorf("Model: want %v got %v", want.Model, got.Model)
	}
	if want.DirectiveSourceMappingComplete != got.DirectiveSourceMappingComplete {
		t.Errorf("DirectiveSourceMappingComplete: want %v got %v", want.DirectiveSourceMappingComplete, got.DirectiveSourceMappingComplete)
	}
	if !reflect.DeepEqual(want.Call, got.Call) {
		wantJSON, _ := json.MarshalIndent(want.Call, "", "  ")
		gotJSON, _ := json.MarshalIndent(got.Call, "", "  ")
		t.Errorf("Call mismatch:\nwant: %s\ngot:  %s", wantJSON, gotJSON)
	}
}

// buildItemsFromCold parses a body and builds the expected DecodedItem slice.
// Every source message gets an entry in source-index order (omitted items included).
func buildItemsFromCold(t *testing.T, body string) []prefixreuse.DecodedItem {
	t.Helper()
	_, items, err := openailegacy.DecodeChatRequestResume([]byte(body), resumeOpts(), emptyPrefix())
	if err != nil {
		t.Fatalf("cold decode for items: %v", err)
	}
	return items
}

func TestDecodeResumed_ColdPathMatchesColdDecode(t *testing.T) {
	t.Parallel()
	bodies := []string{
		`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}`,
		`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"},{"role":"user","content":"c"}]}`,
		`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"x"}],"temperature":0.7,"stream":true}`,
		`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"fn","parameters":{}}}]}`,
	}
	for _, body := range bodies {
		body := body
		t.Run("", func(t *testing.T) {
			t.Parallel()
			cold := mustColdDecode(t, body)
			resumed, items := mustResumeDecode(t, body, emptyPrefix())
			assertDecodedChatEqual(t, cold, resumed)
			if len(items) == 0 {
				t.Error("cold path must return non-empty items for staging")
			}
		})
	}
}

func TestDecodeResumed_EmptyPrefixMatchesColdSourceCoverage(t *testing.T) {
	body := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"a"},{"role":"assistant","content":""},{"role":"user","content":"b"}]}`
	cold := mustColdDecode(t, body)
	resumed, items := mustResumeDecode(t, body, emptyPrefix())
	assertDecodedChatEqual(t, cold, resumed)
	if len(items) != 3 {
		t.Fatalf("items count: got %d want 3", len(items))
	}
	if items[0].Outcome != prefixreuse.DecodedItems {
		t.Errorf("items[0].Outcome: got %v want DecodedItems", items[0].Outcome)
	}
	if items[1].Outcome != prefixreuse.OmittedEmptyAssistant {
		t.Errorf("items[1].Outcome: got %v want OmittedEmptyAssistant", items[1].Outcome)
	}
	if items[2].Outcome != prefixreuse.DecodedItems {
		t.Errorf("items[2].Outcome: got %v want DecodedItems", items[2].Outcome)
	}
	for i, item := range items {
		if item.SourceIndex != i {
			t.Errorf("items[%d].SourceIndex: got %d want %d", i, item.SourceIndex, i)
		}
	}
}

func TestDecodeResumed_DirectiveSourceMappingCompleteTracksOmissions(t *testing.T) {
	t.Parallel()
	// 3 source items, one is empty assistant → DirectiveSourceMappingComplete = false
	body := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"a"},{"role":"assistant","content":""},{"role":"user","content":"b"}]}`
	cold := mustColdDecode(t, body)
	resumed, _ := mustResumeDecode(t, body, emptyPrefix())
	if cold.DirectiveSourceMappingComplete != resumed.DirectiveSourceMappingComplete {
		t.Errorf("DirectiveSourceMappingComplete mismatch: cold=%v resumed=%v", cold.DirectiveSourceMappingComplete, resumed.DirectiveSourceMappingComplete)
	}
}

func TestDecodeResumed_AppendedItemUsesExistingParserForSuffix(t *testing.T) {
	t.Parallel()
	msgA := `{"role":"user","content":"first"}`
	msgB := `{"role":"user","content":"second"}`
	body1 := `{"model":"gpt-4o-mini","messages":[` + msgA + `]}`
	body2 := `{"model":"gpt-4o-mini","messages":[` + msgA + `,` + msgB + `]}`

	// Decode body1 fully (cold) to get items for prefix
	_, items1, err := openailegacy.DecodeChatRequestResume([]byte(body1), resumeOpts(), emptyPrefix())
	if err != nil {
		t.Fatalf("cold decode body1: %v", err)
	}
	if len(items1) != 1 {
		t.Fatalf("items1 count: %d", len(items1))
	}

	// Construct a VerifiedPrefix for body2: first message is known, second is new
	prefix := prefixreuse.VerifiedPrefix{
		Present:             true,
		SourceCount:         2,
		RetainedSourceCount: 1,
		Items:               items1,
	}

	cold2 := mustColdDecode(t, body2)
	resumed2, items2 := mustResumeDecode(t, body2, prefix)

	assertDecodedChatEqual(t, cold2, resumed2)
	if len(items2) != 2 {
		t.Fatalf("items2 count: %d", len(items2))
	}
	if items2[0].SourceIndex != 0 || items2[1].SourceIndex != 1 {
		t.Errorf("source indices: %v %v", items2[0].SourceIndex, items2[1].SourceIndex)
	}
}

func TestDecodeResumed_MalformedSuffixIsSkipped(t *testing.T) {
	t.Parallel()
	msgA := `{"role":"user","content":"first"}`
	// malformed tool message: empty tool_call_id → skipped
	msgB := `{"role":"tool","tool_call_id":"","content":"result"}`
	msgC := `{"role":"user","content":"last"}`
	body := `{"model":"gpt-4o-mini","messages":[` + msgA + `,` + msgB + `,` + msgC + `]}`

	// Prefix covers only the first item
	_, items1, err := openailegacy.DecodeChatRequestResume([]byte(body), resumeOpts(), emptyPrefix())
	if err != nil {
		t.Fatalf("cold decode: %v", err)
	}
	if len(items1) != 3 {
		t.Fatalf("want 3 items, got %d", len(items1))
	}
	if items1[1].Outcome != prefixreuse.OmittedMalformedHistory {
		t.Errorf("items1[1].Outcome: got %v want OmittedMalformedHistory", items1[1].Outcome)
	}

	prefix := prefixreuse.VerifiedPrefix{
		Present:             true,
		SourceCount:         3,
		RetainedSourceCount: 1,
		Items:               items1[:1],
	}
	cold := mustColdDecode(t, body)
	resumed, items2 := mustResumeDecode(t, body, prefix)

	assertDecodedChatEqual(t, cold, resumed)
	if len(items2) != 3 {
		t.Fatalf("items2 count: %d", len(items2))
	}
	if items2[1].Outcome != prefixreuse.OmittedMalformedHistory {
		t.Errorf("suffix malformed not carried: items2[1].Outcome=%v", items2[1].Outcome)
	}
}

func TestDecodeResumed_EmptyAssistantInSuffixIsSkipped(t *testing.T) {
	t.Parallel()
	msgA := `{"role":"user","content":"first"}`
	msgB := `{"role":"assistant","content":""}` // empty → skipped
	msgC := `{"role":"user","content":"last"}`
	body := `{"model":"gpt-4o-mini","messages":[` + msgA + `,` + msgB + `,` + msgC + `]}`

	prefix := prefixreuse.VerifiedPrefix{
		Present:             true,
		SourceCount:         3,
		RetainedSourceCount: 1,
		Items: []prefixreuse.DecodedItem{
			{SourceIndex: 0, Outcome: prefixreuse.DecodedItems, Items: mustColdDecode(t, `{"model":"m","messages":[{"role":"user","content":"first"}]}`).Call.Items},
		},
	}
	cold := mustColdDecode(t, body)
	resumed, items := mustResumeDecode(t, body, prefix)

	assertDecodedChatEqual(t, cold, resumed)
	if len(items) != 3 {
		t.Fatalf("items count: %d", len(items))
	}
	if items[1].Outcome != prefixreuse.OmittedEmptyAssistant {
		t.Errorf("empty assistant in suffix: items[1].Outcome=%v", items[1].Outcome)
	}
}

func TestDecodeResumed_FatalErrorInSuffixPropagatesToCaller(t *testing.T) {
	t.Parallel()
	msgA := `{"role":"user","content":"first"}`
	msgBad := `{"role":"function","content":""}` // role "function" is an error
	body := `{"model":"gpt-4o-mini","messages":[` + msgA + `,` + msgBad + `]}`

	prefix := prefixreuse.VerifiedPrefix{
		Present:             true,
		SourceCount:         2,
		RetainedSourceCount: 1,
		Items: []prefixreuse.DecodedItem{
			{SourceIndex: 0, Outcome: prefixreuse.DecodedItems, Items: mustColdDecode(t, `{"model":"m","messages":[{"role":"user","content":"first"}]}`).Call.Items},
		},
	}
	_, _, err := openailegacy.DecodeChatRequestResume([]byte(body), resumeOpts(), prefix)
	if err == nil {
		t.Fatal("expected error for unsupported role in suffix")
	}
	if !strings.Contains(err.Error(), "messages[1]") {
		t.Errorf("expected original source index in error, got: %v", err)
	}
}

func TestDecodeResumed_PrefixItemsUsedDirectlyNotReparsed(t *testing.T) {
	t.Parallel()
	body := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"original"}]}`
	// Inject a prefix item with different content than what parseMessage would produce.
	// If the codec re-parses, it would produce "original"; if it uses the prefix, it produces "injected".
	prefix := prefixreuse.VerifiedPrefix{
		Present:             true,
		SourceCount:         1,
		RetainedSourceCount: 1,
		Items: []prefixreuse.DecodedItem{
			{SourceIndex: 0, Outcome: prefixreuse.DecodedItems, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "injected"}}}}},
		},
	}
	resumed, items := mustResumeDecode(t, body, prefix)
	if len(resumed.Call.Items) != 1 {
		t.Fatalf("messages count: %d", len(resumed.Call.Items))
	}
	if resumed.Call.Items[0].Role != aipapi.RoleAssistant {
		t.Errorf("expected injected role (assistant), got %v", resumed.Call.Items[0].Role)
	}
	if len(resumed.Call.Items[0].Content) != 1 || resumed.Call.Items[0].Content[0].Text != "injected" {
		t.Errorf("expected injected content, got %v", resumed.Call.Items[0].Content)
	}
	if len(items) != 1 || !reflect.DeepEqual(items[0], prefix.Items[0]) {
		t.Errorf("items[0] should be the prefix item: %+v", items[0])
	}
}

func TestDecodeResumed_SuffixUsesExistingParserSemantics(t *testing.T) {
	t.Parallel()
	// Verify suffix parsing handles developer role (maps to system) same as cold decode.
	msgA := `{"role":"user","content":"first"}`
	msgB := `{"role":"developer","content":"sys"}`
	body := `{"model":"gpt-4o-mini","messages":[` + msgA + `,` + msgB + `]}`

	prefix := prefixreuse.VerifiedPrefix{
		Present:             true,
		SourceCount:         2,
		RetainedSourceCount: 1,
		Items: []prefixreuse.DecodedItem{
			{SourceIndex: 0, Outcome: prefixreuse.DecodedItems, Items: mustColdDecode(t, `{"model":"m","messages":[{"role":"user","content":"first"}]}`).Call.Items},
		},
	}
	cold := mustColdDecode(t, body)
	resumed, _ := mustResumeDecode(t, body, prefix)
	assertDecodedChatEqual(t, cold, resumed)
	if resumed.Call.Items[1].Role != aipapi.RoleSystem {
		t.Errorf("developer role in suffix should map to system, got %v", resumed.Call.Items[1].Role)
	}
}

func TestDecodeResumed_TrailingModelFieldAfterMessages(t *testing.T) {
	t.Parallel()
	// model appears AFTER messages — existing decoder handles this, resume must too.
	body := `{"messages":[{"role":"user","content":"hi"}],"stream":true,"model":"gpt-4o-mini"}`
	cold := mustColdDecode(t, body)
	resumed, _ := mustResumeDecode(t, body, emptyPrefix())
	assertDecodedChatEqual(t, cold, resumed)
}

func TestDecodeResumed_ControlsChangedAfterPrefixUsesCurrentControls(t *testing.T) {
	t.Parallel()
	msgA := `{"role":"user","content":"q"}`
	body := `{"model":"gpt-4o-mini","messages":[` + msgA + `],"temperature":0.9,"stream":true}`

	// Prefix covers the message; outer controls in body differ from retained.
	prefix := prefixreuse.VerifiedPrefix{
		Present:             true,
		SourceCount:         1,
		RetainedSourceCount: 1,
		Items: []prefixreuse.DecodedItem{
			{SourceIndex: 0, Outcome: prefixreuse.DecodedItems, Items: mustColdDecode(t, `{"model":"m","messages":[{"role":"user","content":"q"}]}`).Call.Items},
		},
	}
	cold := mustColdDecode(t, body)
	resumed, _ := mustResumeDecode(t, body, prefix)

	assertDecodedChatEqual(t, cold, resumed)
	if resumed.Call.Options.Temperature == nil || *resumed.Call.Options.Temperature != 0.9 {
		t.Errorf("current temperature not applied: %v", resumed.Call.Options.Temperature)
	}
	if !resumed.Stream {
		t.Error("current stream not applied")
	}
}

func TestDecodeResumed_FallbackOnAbsentPrefix(t *testing.T) {
	t.Parallel()
	body := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`
	cold := mustColdDecode(t, body)

	// Present=false → cold path
	resumed, _ := mustResumeDecode(t, body, prefixreuse.VerifiedPrefix{Present: false})
	assertDecodedChatEqual(t, cold, resumed)
}

func TestDecodeResumed_FallbackOnSourceCountMismatch(t *testing.T) {
	t.Parallel()
	body := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`
	cold := mustColdDecode(t, body)

	// SourceCount=99 doesn't match len(messages)=1 → cold path
	prefix := prefixreuse.VerifiedPrefix{
		Present:     true,
		SourceCount: 99,
		Items: []prefixreuse.DecodedItem{
			{SourceIndex: 0, Outcome: prefixreuse.DecodedItems, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant}}},
		},
	}
	resumed, _ := mustResumeDecode(t, body, prefix)
	assertDecodedChatEqual(t, cold, resumed)
}

func TestDecodeResumed_ErrorPreservesOriginalBehavior(t *testing.T) {
	t.Parallel()
	// Invalid JSON → error from both paths.
	_, _, err := openailegacy.DecodeChatRequestResume([]byte("{invalid"), resumeOpts(), emptyPrefix())
	if err == nil {
		t.Fatal("expected error on invalid JSON")
	}
	// Missing route selector.
	_, _, err = openailegacy.DecodeChatRequestResume([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), openailegacy.DecodeOptions{}, emptyPrefix())
	if err == nil {
		t.Fatal("expected error for empty route selector")
	}
	// Empty messages.
	_, _, err = openailegacy.DecodeChatRequestResume([]byte(`{"model":"m","messages":[]}`), resumeOpts(), emptyPrefix())
	if err == nil {
		t.Fatal("expected error for empty messages array")
	}
}

func TestDecodeResumed_ItemsForStagingMatchSourceIndexOrder(t *testing.T) {
	t.Parallel()
	// 4 messages: user, empty-assistant (omitted), tool-malformed (omitted), user
	body := `{"model":"gpt-4o-mini","messages":[` +
		`{"role":"user","content":"a"},` +
		`{"role":"assistant","content":""},` +
		`{"role":"tool","tool_call_id":"","content":"x"},` +
		`{"role":"user","content":"d"}` +
		`]}`
	_, items, err := openailegacy.DecodeChatRequestResume([]byte(body), resumeOpts(), emptyPrefix())
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(items) != 4 {
		t.Fatalf("items count: %d want 4", len(items))
	}
	for i, item := range items {
		if item.SourceIndex != i {
			t.Errorf("items[%d].SourceIndex=%d", i, item.SourceIndex)
		}
	}
	if items[0].Outcome != prefixreuse.DecodedItems {
		t.Errorf("items[0].Outcome: %v", items[0].Outcome)
	}
	if items[1].Outcome != prefixreuse.OmittedEmptyAssistant {
		t.Errorf("items[1].Outcome: %v", items[1].Outcome)
	}
	if items[2].Outcome != prefixreuse.OmittedMalformedHistory {
		t.Errorf("items[2].Outcome: %v", items[2].Outcome)
	}
	if items[3].Outcome != prefixreuse.DecodedItems {
		t.Errorf("items[3].Outcome: %v", items[3].Outcome)
	}
}

func TestDecodeResumed_ResumeWithOmittedPrefixItemPreservesCoverage(t *testing.T) {
	t.Parallel()
	// Prefix includes an omitted item (empty assistant at index 1).
	msgA := `{"role":"user","content":"a"}`
	msgB := `{"role":"assistant","content":""}` // omitted
	msgC := `{"role":"user","content":"c"}`
	body := `{"model":"gpt-4o-mini","messages":[` + msgA + `,` + msgB + `,` + msgC + `]}`

	// Prefix covers indices 0 and 1 (including the omitted one).
	prefixItems := []prefixreuse.DecodedItem{
		{SourceIndex: 0, Outcome: prefixreuse.DecodedItems, Items: mustColdDecode(t, `{"model":"m","messages":[{"role":"user","content":"a"}]}`).Call.Items},
		{SourceIndex: 1, Outcome: prefixreuse.OmittedEmptyAssistant},
	}
	prefix := prefixreuse.VerifiedPrefix{
		Present:             true,
		SourceCount:         3,
		RetainedSourceCount: 2,
		Items:               prefixItems,
	}
	cold := mustColdDecode(t, body)
	resumed, items := mustResumeDecode(t, body, prefix)

	assertDecodedChatEqual(t, cold, resumed)
	if len(items) != 3 {
		t.Fatalf("items count: %d", len(items))
	}
	if items[1].Outcome != prefixreuse.OmittedEmptyAssistant {
		t.Errorf("omitted prefix item not preserved: %v", items[1].Outcome)
	}
	// Message count: 2 decoded (a, c), not 3
	if len(resumed.Call.Items) != 2 {
		t.Errorf("message count: %d want 2", len(resumed.Call.Items))
	}
}

func TestDecodeResumed_ExtraBodyFieldsPassthroughUnchanged(t *testing.T) {
	t.Parallel()
	body := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}],"custom_ext":{"x":1}}`
	cold := mustColdDecode(t, body)
	resumed, _ := mustResumeDecode(t, body, emptyPrefix())
	assertDecodedChatEqual(t, cold, resumed)
}

func TestDecodeResumed_DuplicateAndUnknownFieldsMatchColdBehavior(t *testing.T) {
	t.Parallel()
	// duplicate model field: JSON last-wins, but outer envelope is still processed
	body := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}],"model":"gpt-4o-mini"}`
	cold, coldErr := openailegacy.DecodeChatRequest([]byte(body), resumeOpts())
	_, _, resumeErr := openailegacy.DecodeChatRequestResume([]byte(body), resumeOpts(), emptyPrefix())
	if (coldErr != nil) != (resumeErr != nil) {
		t.Errorf("error parity: cold=%v resume=%v", coldErr, resumeErr)
	}
	if coldErr == nil {
		resumed, _ := mustResumeDecode(t, body, emptyPrefix())
		assertDecodedChatEqual(t, cold, resumed)
	}
}

func TestDecodeResumed_NilItemsOnDecodeError(t *testing.T) {
	t.Parallel()
	// Error case must return nil items.
	_, items, err := openailegacy.DecodeChatRequestResume(
		[]byte(`{"model":"gpt-4o-mini","messages":[{"role":"function","content":"bad"}]}`),
		resumeOpts(), emptyPrefix())
	if err == nil {
		t.Fatal("expected error")
	}
	if items != nil {
		t.Errorf("items should be nil on error, got %v", items)
	}
}

func TestDecodeChatRequest_ColdSkipsCoverageAllocation(t *testing.T) {
	testkit.SkipIfRace(t)
	body := []byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hello"}]}`)
	opts := resumeOpts()
	coldAllocs := testing.AllocsPerRun(20, func() {
		if _, err := openailegacy.DecodeChatRequest(body, opts); err != nil {
			t.Fatal(err)
		}
	})
	captureAllocs := testing.AllocsPerRun(20, func() {
		if _, _, err := openailegacy.DecodeChatRequestResume(body, opts, emptyPrefix()); err != nil {
			t.Fatal(err)
		}
	})
	t.Logf("cold allocations: %g; with source coverage: %g", coldAllocs, captureAllocs)
	if captureAllocs <= coldAllocs {
		t.Errorf("cold decoding should omit source coverage allocation: cold=%g capture=%g", coldAllocs, captureAllocs)
	}
}
