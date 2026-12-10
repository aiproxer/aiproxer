package openairesponses_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func responsesPrefixOpts() openairesponses.DecodeOptions {
	return openairesponses.DecodeOptions{RouteSelector: "stub:gpt-4o-mini"}
}

func responsesPrefixOptsWith(policy string, allowContinuation bool) openairesponses.DecodeOptions {
	opts := responsesPrefixOpts()
	opts.NamespaceTools = policy
	opts.AllowContinuation = allowContinuation
	return opts
}

func responsesMustCold(t *testing.T, body string, opts openairesponses.DecodeOptions) *openairesponses.DecodedCreate {
	t.Helper()
	d, err := openairesponses.DecodeCreateRequest([]byte(body), opts)
	if err != nil {
		t.Fatalf("cold decode: %v", err)
	}
	return d
}

func responsesMustResume(t *testing.T, body string, opts openairesponses.DecodeOptions, prefix prefixreuse.VerifiedPrefix) (*openairesponses.DecodedCreate, []prefixreuse.DecodedItem) {
	t.Helper()
	d, items, err := openairesponses.DecodeCreateRequestResume([]byte(body), opts, prefix)
	if err != nil {
		t.Fatalf("resume decode: %v", err)
	}
	return d, items
}

func responsesColdItems(t *testing.T, body string, opts openairesponses.DecodeOptions) []prefixreuse.DecodedItem {
	t.Helper()
	_, items, err := openairesponses.DecodeCreateRequestResume([]byte(body), opts, prefixreuse.VerifiedPrefix{})
	if err != nil {
		t.Fatalf("cold coverage decode: %v", err)
	}
	return items
}

func assertResponsesParity(t *testing.T, want, got *openairesponses.DecodedCreate) {
	t.Helper()
	if want.Stream != got.Stream || want.Model != got.Model || want.DirectiveSourceMappingComplete != got.DirectiveSourceMappingComplete {
		t.Fatalf("envelope mismatch: cold=%+v resumed stream=%v model=%q complete=%v",
			want.Stream, got.Stream, got.Model, got.DirectiveSourceMappingComplete)
	}
	if !reflect.DeepEqual(want.Call, got.Call) {
		t.Fatalf("Call parity mismatch:\ncold:    %+v\nresumed: %+v", want.Call.Items, got.Call.Items)
	}
}

func responsesVerifiedPrefix(items []prefixreuse.DecodedItem, sourceCount int) prefixreuse.VerifiedPrefix {
	return prefixreuse.VerifiedPrefix{
		Present:             true,
		SourceCount:         sourceCount,
		RetainedSourceCount: len(items),
		Items:               items,
	}
}

const (
	responsesMsgA = `{"type":"message","role":"user","content":"first"}`
	responsesMsgB = `{"type":"message","role":"user","content":"second"}`
	responsesMsgC = `{"type":"message","role":"user","content":"third"}`

	responsesFCFlat = `{"type":"function_call","call_id":"c1","name":"read","arguments":"{\"path\":\"x\"}"}`
	responsesFCOut  = `{"type":"function_call_output","call_id":"c1","output":"ok"}`
	// Non-string JSON output is a raw result: exact bytes with RawOutput set.
	responsesFCOutRaw = `{"type":"function_call_output","call_id":"c1","output":{"result":42}}`

	responsesFCNS    = `{"type":"function_call","call_id":"c2","name":"close_agent","namespace":"multi_agent_v1","arguments":"{}"}`
	responsesFCNSOut = `{"type":"function_call_output","call_id":"c2","namespace":"multi_agent_v1","output":"err"}`

	responsesSkipFC  = `{"type":"function_call","call_id":"c9","arguments":"{}"}`
	responsesSkipOut = `{"type":"function_call_output","call_id":"","output":"x"}`

	responsesNSDecl = `[{"type":"namespace","name":"multi_agent_v1","tools":[{"type":"function","name":"close_agent","parameters":{"type":"object"}}]}]`
)

func responsesBody(inputItems ...string) string {
	return `{"model":"gpt-4o-mini","input":[` + strings.Join(inputItems, ",") + `]}`
}

func TestDecodeCreateRequestResume_ColdMatchesDecodeCreateRequest(t *testing.T) {
	t.Parallel()
	bodies := []string{
		responsesBody(responsesMsgA),
		responsesBody(responsesMsgA, responsesFCFlat, responsesFCOut, responsesMsgB),
		`{"model":"gpt-4o-mini","input":"hi","temperature":0.5,"stream":true}`,
		responsesBody(`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"thinking"}]}`, responsesMsgA),
		responsesBody(`{"type":"custom_tool_call","id":"ctc1","call_id":"cc1","name":"tool1","input":"abc","status":"completed"}`,
			`{"type":"custom_tool_call_output","id":"ctc2","call_id":"cc1","output":"done"}`, responsesMsgA),
		`{"model":"gpt-4o-mini","tools":` + responsesNSDecl + `,"input":[` + responsesFCNS + `,` + responsesFCNSOut + `]}`,
	}
	for _, body := range bodies {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			opts := responsesPrefixOpts()
			cold := responsesMustCold(t, body, opts)
			resumed, items := responsesMustResume(t, body, opts, prefixreuse.VerifiedPrefix{})
			assertResponsesParity(t, cold, resumed)
			if strings.Contains(body, `"input":[`) && len(items) == 0 {
				t.Error("array input must return source coverage items for staging")
			}
		})
	}
}

func TestDecodeCreateRequestResume_ColdCoverageOutcomesAndIndices(t *testing.T) {
	t.Parallel()
	body := responsesBody(responsesMsgA, responsesSkipFC, responsesFCFlat, responsesSkipOut, responsesMsgB)
	opts := responsesPrefixOpts()
	items := responsesColdItems(t, body, opts)
	if len(items) != 5 {
		t.Fatalf("items=%d want 5 source items", len(items))
	}
	wantOutcomes := []prefixreuse.DecodeOutcome{
		prefixreuse.DecodedItems, prefixreuse.OmittedMalformedHistory,
		prefixreuse.DecodedItems, prefixreuse.OmittedMalformedHistory,
		prefixreuse.DecodedItems,
	}
	for i, item := range items {
		if item.SourceIndex != i || item.Outcome != wantOutcomes[i] {
			t.Fatalf("items[%d]=%+v outcome=%v want source=%d outcome=%v", i, item, item.Outcome, i, wantOutcomes[i])
		}
	}
	cold := responsesMustCold(t, body, opts)
	if cold.DirectiveSourceMappingComplete {
		t.Fatal("skipped malformed history must mark source mapping incomplete")
	}
	if len(cold.Call.Items) != 3 {
		t.Fatalf("canonical items=%d want 3", len(cold.Call.Items))
	}
	wantIDs := []string{"msg-0", "tool_call-1", "msg-2"}
	for i, want := range wantIDs {
		if got := cold.Call.Items[i].ID; got != want {
			t.Fatalf("items[%d].ID=%q want %q", i, got, want)
		}
	}
	if !reflect.DeepEqual(items[0].Items, cold.Call.Items[:1]) || !reflect.DeepEqual(items[2].Items, cold.Call.Items[1:2]) {
		t.Fatalf("coverage items diverge from canonical items: %+v", items)
	}
}

func TestDecodeCreateRequestResume_RecordsNamespaceOperations(t *testing.T) {
	t.Parallel()
	body := `{"model":"gpt-4o-mini","tools":` + responsesNSDecl + `,"input":[` +
		responsesFCNS + "," + responsesFCNSOut + "," + responsesFCFlat + "," + responsesMsgA + `]}`
	items := responsesColdItems(t, body, responsesPrefixOpts())
	want := []prefixreuse.NamespaceReplay{
		{Kind: prefixreuse.NamespaceReplayProjected, Namespace: "multi_agent_v1", Name: "close_agent"},
		{Kind: prefixreuse.NamespaceReplayResult, Namespace: "multi_agent_v1"},
		{Kind: prefixreuse.NamespaceReplayFlat, Name: "read"},
		{Kind: prefixreuse.NamespaceReplayNone},
	}
	for i, w := range want {
		if items[i].Namespace != w {
			t.Fatalf("items[%d].Namespace=%+v want %+v", i, items[i].Namespace, w)
		}
	}
}

func TestDecodeCreateRequestResume_AppendedSuffixParity(t *testing.T) {
	t.Parallel()
	opts := responsesPrefixOpts()
	turn1 := responsesBody(responsesMsgA, responsesFCFlat, responsesFCOutRaw)
	seed := responsesColdItems(t, turn1, opts)
	turn2 := responsesBody(responsesMsgA, responsesFCFlat, responsesFCOutRaw, responsesFCOut, responsesMsgB)
	prefix := responsesVerifiedPrefix(seed, 5)
	cold := responsesMustCold(t, turn2, opts)
	if raw := cold.Call.Items[2].ToolResult; raw == nil || !raw.RawOutput || raw.Output != `{"result":42}` {
		t.Fatalf("raw prefix result = %+v, want exact raw JSON output", raw)
	}
	if text := cold.Call.Items[3].ToolResult; text == nil || text.RawOutput || text.Output != "ok" {
		t.Fatalf("string suffix result = %+v, want plain text output", text)
	}
	resumed, items := responsesMustResume(t, turn2, opts, prefix)
	assertResponsesParity(t, cold, resumed)
	if len(items) != 5 {
		t.Fatalf("items=%d want 5", len(items))
	}
	if !reflect.DeepEqual(items[:3], seed) {
		t.Fatalf("prefix coverage was rewritten: %+v", items[:2])
	}
	for i, item := range items {
		if item.SourceIndex != i || item.Outcome != prefixreuse.DecodedItems {
			t.Fatalf("items[%d]=%+v", i, item)
		}
	}
}

func TestDecodeCreateRequestResume_PrefixItemsUsedDirectlyNotReparsed(t *testing.T) {
	t.Parallel()
	opts := responsesPrefixOpts()
	injected := responsesColdItems(t, responsesBody(`{"type":"message","role":"assistant","content":"injected"}`), opts)
	body := responsesBody(responsesMsgA)
	prefix := responsesVerifiedPrefix(injected, 1)
	resumed, items := responsesMustResume(t, body, opts, prefix)
	if len(resumed.Call.Items) != 1 || len(resumed.Call.Items[0].Content) != 1 ||
		resumed.Call.Items[0].Content[0].Text != "injected" {
		t.Fatalf("prefix item was reparsed instead of reused: %+v", resumed.Call.Items)
	}
	if !reflect.DeepEqual(items, injected) {
		t.Fatalf("returned coverage differs from prefix: %+v", items)
	}
}

func TestDecodeCreateRequestResume_EditReorderTruncateSimulation(t *testing.T) {
	t.Parallel()
	opts := responsesPrefixOpts()
	// The store verifier truncates the prefix at the first mismatching item;
	// simulate exactly the prefixes it would return for each turn-2 shape.
	seed := responsesColdItems(t, responsesBody(responsesMsgA, responsesMsgB, responsesMsgC), opts)

	cases := []struct {
		name        string
		body        string
		matched     int
		sourceCount int
	}{
		{"edited second", responsesBody(responsesMsgA, `{"type":"message","role":"user","content":"edited"}`), 1, 2},
		{"reordered first", responsesBody(responsesMsgB, responsesMsgA, responsesMsgC), 0, 3},
		{"truncated", responsesBody(responsesMsgA), 1, 1},
		{"identical replay", responsesBody(responsesMsgA, responsesMsgB, responsesMsgC), 3, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prefix := responsesVerifiedPrefix(seed[:tc.matched], tc.sourceCount)
			cold := responsesMustCold(t, tc.body, opts)
			resumed, items := responsesMustResume(t, tc.body, opts, prefix)
			assertResponsesParity(t, cold, resumed)
			if len(items) != tc.sourceCount {
				t.Fatalf("items=%d want %d", len(items), tc.sourceCount)
			}
		})
	}
}

func TestDecodeCreateRequestResume_NamespaceDeclarationChanges(t *testing.T) {
	t.Parallel()
	seedOpts := responsesPrefixOpts()
	seed := responsesColdItems(t, `{"model":"gpt-4o-mini","tools":`+responsesNSDecl+`,"input":[`+responsesFCNS+`,`+responsesFCNSOut+`]}`, seedOpts)

	cases := []struct {
		name string
		body string
	}{
		{"same declarations", `{"model":"gpt-4o-mini","tools":` + responsesNSDecl + `,"input":[` + responsesFCNS + `,` + responsesFCNSOut + `,` + responsesMsgA + `]}`},
		{"declaration removed", `{"model":"gpt-4o-mini","input":[` + responsesFCNS + `,` + responsesFCNSOut + `,` + responsesMsgA + `]}`},
		{"member renamed", `{"model":"gpt-4o-mini","tools":[{"type":"namespace","name":"multi_agent_v1","tools":[{"type":"function","name":"resume_agent","parameters":{"type":"object"}}]}],"input":[` + responsesFCNS + `,` + responsesFCNSOut + `,` + responsesMsgA + `]}`},
		{"tools added", `{"model":"gpt-4o-mini","tools":[{"type":"function","name":"extra","parameters":{"type":"object"}}],"input":[` + responsesFCNS + `,` + responsesFCNSOut + `,` + responsesMsgA + `]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prefix := responsesVerifiedPrefix(seed, 3)
			cold := responsesMustCold(t, tc.body, responsesPrefixOpts())
			resumed, items := responsesMustResume(t, tc.body, responsesPrefixOpts(), prefix)
			assertResponsesParity(t, cold, resumed)
			if len(items) != 3 {
				t.Fatalf("items=%d want 3", len(items))
			}
			if resumed.Call.Items[0].ToolCall == nil || resumed.Call.Items[0].ToolCall.Name != "multi_agent_v1__close_agent" {
				t.Fatalf("projected history name lost: %+v", resumed.Call.Items[0].ToolCall)
			}
		})
	}
}

func TestDecodeCreateRequestResume_NamespaceCollisionsMatchColdErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		seed  string
		count int
		body  string
	}{
		{
			name:  "declared top-level collides with projected history",
			seed:  responsesBody(responsesFCNS),
			count: 1,
			body: `{"model":"gpt-4o-mini","tools":[{"type":"function","name":"multi_agent_v1__close_agent","parameters":{"type":"object"}}],"input":[` +
				responsesFCNS + `]}`,
		},
		{
			name:  "flat history collides with declared projected member",
			seed:  responsesBody(`{"type":"function_call","call_id":"c3","name":"multi_agent_v1__close_agent","arguments":"{}"}`),
			count: 1,
			body: `{"model":"gpt-4o-mini","tools":` + responsesNSDecl + `,"input":[` +
				`{"type":"function_call","call_id":"c3","name":"multi_agent_v1__close_agent","arguments":"{}"}]}`,
		},
		{
			name:  "suffix flat collides with prefix projected history",
			seed:  `{"model":"gpt-4o-mini","tools":` + responsesNSDecl + `,"input":[` + responsesFCNS + `]}`,
			count: 2,
			body: `{"model":"gpt-4o-mini","tools":` + responsesNSDecl + `,"input":[` + responsesFCNS + `,` +
				`{"type":"function_call","call_id":"c3","name":"multi_agent_v1__close_agent","arguments":"{}"}]}`,
		},
		{
			name:  "suffix projected collides with prefix flat history",
			seed:  responsesBody(`{"type":"function_call","call_id":"c3","name":"multi_agent_v1__close_agent","arguments":"{}"}`),
			count: 2,
			body: `{"model":"gpt-4o-mini","tools":` + responsesNSDecl + `,"input":[` +
				`{"type":"function_call","call_id":"c3","name":"multi_agent_v1__close_agent","arguments":"{}"},` + responsesFCNS + `]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			seed := responsesColdItems(t, tc.seed, responsesPrefixOpts())
			prefix := responsesVerifiedPrefix(seed, tc.count)
			_, coldErr := openairesponses.DecodeCreateRequest([]byte(tc.body), responsesPrefixOpts())
			if coldErr == nil {
				t.Fatal("cold decode unexpectedly succeeded")
			}
			_, _, resumeErr := openairesponses.DecodeCreateRequestResume([]byte(tc.body), responsesPrefixOpts(), prefix)
			if resumeErr == nil || resumeErr.Error() != coldErr.Error() {
				t.Fatalf("error parity: cold=%v resumed=%v", coldErr, resumeErr)
			}
		})
	}
}

func TestDecodeCreateRequestResume_RejectPolicyMatchesColdErrors(t *testing.T) {
	t.Parallel()
	seedProject := responsesColdItems(t, responsesBody(responsesFCNS, responsesFCNSOut), responsesPrefixOpts())
	seedOut := responsesColdItems(t, responsesBody(responsesFCNSOut), responsesPrefixOpts())
	reject := responsesPrefixOptsWith("reject", false)
	for _, tc := range []struct {
		body        string
		seed        []prefixreuse.DecodedItem
		prefixLen   int
		sourceCount int
	}{
		{responsesBody(responsesFCNS), seedProject, 1, 1},
		{responsesBody(responsesFCNSOut), seedOut, 1, 1},
		{responsesBody(responsesFCNS, responsesFCNSOut, responsesMsgA), seedProject, 2, 3},
	} {
		body := tc.body
		_, coldErr := openairesponses.DecodeCreateRequest([]byte(body), reject)
		if coldErr == nil {
			t.Fatalf("cold reject decode unexpectedly succeeded for %s", body)
		}
		prefix := responsesVerifiedPrefix(tc.seed[:tc.prefixLen], tc.sourceCount)
		_, items, resumeErr := openairesponses.DecodeCreateRequestResume([]byte(body), reject, prefix)
		if resumeErr == nil || resumeErr.Error() != coldErr.Error() {
			t.Fatalf("reject parity for %s: cold=%v resumed=%v", body, coldErr, resumeErr)
		}
		if items != nil {
			t.Fatalf("items must be nil on decode error, got %d", len(items))
		}
	}
}

func TestDecodeCreateRequestResume_SkippedPrefixAndSuffixCoverage(t *testing.T) {
	t.Parallel()
	opts := responsesPrefixOpts()
	turn1 := responsesBody(responsesSkipFC, responsesMsgA)
	seed := responsesColdItems(t, turn1, opts)
	turn2 := responsesBody(responsesSkipFC, responsesMsgA, responsesSkipOut, responsesMsgB)
	prefix := responsesVerifiedPrefix(seed, 4)
	cold := responsesMustCold(t, turn2, opts)
	resumed, items := responsesMustResume(t, turn2, opts, prefix)
	assertResponsesParity(t, cold, resumed)
	if resumed.DirectiveSourceMappingComplete {
		t.Fatal("prefix skip must keep source mapping incomplete")
	}
	if items[0].Outcome != prefixreuse.OmittedMalformedHistory || items[2].Outcome != prefixreuse.OmittedMalformedHistory {
		t.Fatalf("skip outcomes lost: %+v", items)
	}
	if resumed.Call.Items[1].ID != "msg-1" {
		t.Fatalf("suffix ID=%q want msg-1", resumed.Call.Items[1].ID)
	}
}

func TestDecodeCreateRequestResume_ErrorParity(t *testing.T) {
	t.Parallel()
	opts := responsesPrefixOpts()
	seed := responsesColdItems(t, responsesBody(responsesMsgA), opts)
	cases := []struct {
		name string
		body string
		opts openairesponses.DecodeOptions
	}{
		{"malformed suffix type", responsesBody(responsesMsgA, `{"type":"bogus"}`), opts},
		{"malformed suffix json fields", `{"model":"gpt-4o-mini","input":[` + responsesMsgA + `,{"type":"message","role":"nope","content":"x"}]}`, opts},
		{"invalid tool choice", `{"model":"gpt-4o-mini","tools":[{"type":"function","name":"f","parameters":{}}],"tool_choice":{"type":"bogus"},"input":[` + responsesMsgA + `]}`, opts},
		{"invalid tools", `{"model":"gpt-4o-mini","tools":[{"type":"bogus"}],"input":[` + responsesMsgA + `]}`, opts},
		{"invalid instructions", `{"model":"gpt-4o-mini","instructions":{"x":1},"input":[` + responsesMsgA + `]}`, opts},
		{"background unsupported", `{"model":"gpt-4o-mini","background":true,"input":[` + responsesMsgA + `]}`, opts},
		{"previous response unsupported", `{"model":"gpt-4o-mini","previous_response_id":"resp_1","input":[` + responsesMsgA + `]}`, opts},
		{"store unsupported", `{"model":"gpt-4o-mini","store":true,"input":[` + responsesMsgA + `]}`, opts},
		{"truncation invalid", `{"model":"gpt-4o-mini","truncation":"bogus","input":[` + responsesMsgA + `]}`, opts},
		{"invalid json", `{"model":`, opts},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, coldErr := openairesponses.DecodeCreateRequest([]byte(tc.body), tc.opts)
			if coldErr == nil {
				t.Fatal("cold decode unexpectedly succeeded")
			}
			prefix := responsesVerifiedPrefix(seed, 2)
			_, items, resumeErr := openairesponses.DecodeCreateRequestResume([]byte(tc.body), tc.opts, prefix)
			if resumeErr == nil || resumeErr.Error() != coldErr.Error() {
				t.Fatalf("error parity: cold=%v resumed=%v", coldErr, resumeErr)
			}
			if items != nil {
				t.Fatalf("items must be nil on error, got %d", len(items))
			}
		})
	}
}

func TestDecodeCreateRequestResume_ContinuationAndStringInputNeverResume(t *testing.T) {
	t.Parallel()
	injected := responsesColdItems(t, responsesBody(`{"type":"message","role":"assistant","content":"injected"}`), responsesPrefixOpts())

	contOpts := responsesPrefixOptsWith("", true)
	contBody := `{"model":"gpt-4o-mini","previous_response_id":"resp_1","input":[` + responsesMsgA + `]}`
	cold := responsesMustCold(t, contBody, contOpts)
	resumed, _ := responsesMustResume(t, contBody, contOpts, responsesVerifiedPrefix(injected, 1))
	assertResponsesParity(t, cold, resumed)

	stringBody := `{"model":"gpt-4o-mini","input":"hello"}`
	coldStr := responsesMustCold(t, stringBody, responsesPrefixOpts())
	resumedStr, _ := responsesMustResume(t, stringBody, responsesPrefixOpts(), responsesVerifiedPrefix(injected, 1))
	assertResponsesParity(t, coldStr, resumedStr)
}

func TestDecodeCreateRequestResume_UnusablePrefixFallsBackToCold(t *testing.T) {
	t.Parallel()
	opts := responsesPrefixOpts()
	injected := responsesColdItems(t, responsesBody(`{"type":"message","role":"assistant","content":"injected"}`), opts)
	body := responsesBody(responsesMsgA)
	cold := responsesMustCold(t, body, opts)

	legacyShaped := []prefixreuse.DecodedItem{{
		SourceIndex: 0, Outcome: prefixreuse.DecodedMessage,
		Message: aipapi.Message{Role: aipapi.RoleAssistant, Parts: []aipapi.Part{aipapi.TextPart("injected")}},
	}}
	badIndex := []prefixreuse.DecodedItem{{
		SourceIndex: 7, Outcome: prefixreuse.DecodedItems, Items: injected[0].Items, Namespace: injected[0].Namespace,
	}}

	cases := []struct {
		name   string
		prefix prefixreuse.VerifiedPrefix
	}{
		{"not present", prefixreuse.VerifiedPrefix{SourceCount: 1, Items: injected}},
		{"source count mismatch", responsesVerifiedPrefix(injected, 99)},
		{"more items than source", responsesVerifiedPrefix(append(append([]prefixreuse.DecodedItem{}, injected...), injected...), 1)},
		{"legacy-shaped outcome", responsesVerifiedPrefix(legacyShaped, 1)},
		{"wrong source index", responsesVerifiedPrefix(badIndex, 1)},
		{"empty items slice", prefixreuse.VerifiedPrefix{Present: true, SourceCount: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resumed, items := responsesMustResume(t, body, opts, tc.prefix)
			assertResponsesParity(t, cold, resumed)
			if len(items) != 1 || items[0].Outcome != prefixreuse.DecodedItems {
				t.Fatalf("cold coverage not recorded: %+v", items)
			}
		})
	}
}

func TestDecodeCreateRequestResume_CurrentControlsWin(t *testing.T) {
	t.Parallel()
	opts := responsesPrefixOpts()
	seed := responsesColdItems(t, responsesBody(responsesMsgA), opts)
	body := `{"model":"gpt-4o-mini","input":[` + responsesMsgA + `],"temperature":0.9,"stream":true,"instructions":"be terse"}`
	prefix := responsesVerifiedPrefix(seed, 1)
	cold := responsesMustCold(t, body, opts)
	resumed, _ := responsesMustResume(t, body, opts, prefix)
	assertResponsesParity(t, cold, resumed)
	if resumed.Call.Options.Temperature == nil || *resumed.Call.Options.Temperature != 0.9 {
		t.Fatalf("current temperature not applied: %+v", resumed.Call.Options)
	}
}
