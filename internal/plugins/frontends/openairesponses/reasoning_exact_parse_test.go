package openairesponses

import (
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openairesponsesitem"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// TestParseExactReasoningCanon_CanonVariantsMatchGenericObject pins that the
// typed one-parse derivation reproduces the generic object for every
// envelope CanonizeReasoningItemOpaque can produce: the completed item
// recorded for response.completed must carry exactly the canonical keys
// (including encrypted_content: null and empty content/summary arrays),
// the trimmed id, and the summary texts.
func TestParseExactReasoningCanon_CanonVariantsMatchGenericObject(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		in            string
		wantID        string
		wantSummaries []string
	}{
		{name: "minimal empty summary", in: `{"id":"rs_1","summary":[]}`, wantID: "rs_1", wantSummaries: []string{}},
		{name: "summary texts", in: `{"id":"rs_1","summary":[{"type":"summary_text","text":"a"},{"type":"summary_text","text":"b"}]}`, wantID: "rs_1", wantSummaries: []string{"a", "b"}},
		{name: "all fields", in: `{"status":"incomplete","content":[{"type":"reasoning_text","text":"body"}],"encrypted_content":"enc","summary":[{"type":"summary_text","text":"s"}],"type":"reasoning","id":"rs_9"}`, wantID: "rs_9", wantSummaries: []string{"s"}},
		{name: "encrypted null and padded id", in: `{"id":" rs_2 ","summary":[],"encrypted_content":null,"status":"completed"}`, wantID: "rs_2", wantSummaries: []string{}},
		{name: "empty content stays present", in: `{"id":"rs_1","summary":[],"content":[]}`, wantID: "rs_1", wantSummaries: []string{}},
		{name: "absent content stays absent", in: `{"id":"rs_1","summary":[{"type":"summary_text","text":"x"}]}`, wantID: "rs_1", wantSummaries: []string{"x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			canon, err := openairesponsesitem.CanonizeReasoningItemOpaque([]byte(tc.in))
			if err != nil {
				t.Fatalf("canonize fixture: %v", err)
			}
			id, summaries, addedItem, doneObj, err := parseExactReasoningCanon(canon)
			if err != nil {
				t.Fatalf("parseExactReasoningCanon: %v", err)
			}
			if id != tc.wantID {
				t.Fatalf("id = %q, want %q", id, tc.wantID)
			}
			if !reflect.DeepEqual(summaries, tc.wantSummaries) {
				t.Fatalf("summaries = %q, want %q", summaries, tc.wantSummaries)
			}

			var wantObj map[string]any
			if err := jsoncodec.Unmarshal(canon, &wantObj); err != nil {
				t.Fatalf("generic decode of canon: %v", err)
			}
			gotRaw, err := jsoncodec.Marshal(doneObj)
			if err != nil {
				t.Fatalf("marshal done object: %v", err)
			}
			var gotObj map[string]any
			if err := jsoncodec.Unmarshal(gotRaw, &gotObj); err != nil {
				t.Fatalf("generic decode of done object: %v", err)
			}
			if !reflect.DeepEqual(gotObj, wantObj) {
				t.Fatalf("done object differs from canonical object:\n got: %s\nwant: %s", gotRaw, canon)
			}

			var shell map[string]jsoncodec.RawMessage
			if err := jsoncodec.Unmarshal(addedItem, &shell); err != nil {
				t.Fatalf("decode added shell: %v", err)
			}
			if string(shell["summary"]) != "[]" || string(shell["type"]) != `"reasoning"` {
				t.Fatalf("added shell summary/type = %s/%s, want []/reasoning", shell["summary"], shell["type"])
			}
			_, hasStatus := shell["status"]
			_, wantStatus := wantObj["status"]
			if hasStatus != wantStatus {
				t.Fatalf("added shell hasStatus=%v, canonical hasStatus=%v", hasStatus, wantStatus)
			}
		})
	}
}

// TestParseExactReasoningCanon_UnknownFieldPreservedInDoneObject pins that a
// future allowlisted envelope field is not silently dropped from the
// completed reasoning item: the protocol allowlist lives in
// openairesponsesitem, so this parser must not act as a second, silent
// allowlist filter.
func TestParseExactReasoningCanon_UnknownFieldPreservedInDoneObject(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		canon    string
		wantSums []string
	}{
		{name: "unknown string field", canon: `{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"s"}],"future_field":"x"}`, wantSums: []string{"s"}},
		{name: "unknown field after tricky summary text", canon: `{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"a \",b:{c} \"future_field\":1"}],"future_field":1}`, wantSums: []string{`a ",b:{c} "future_field":1`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id, summaries, _, doneObj, err := parseExactReasoningCanon(jsoncodec.RawMessage(tc.canon))
			if err != nil {
				t.Fatalf("parseExactReasoningCanon: %v", err)
			}
			if id != "rs_1" {
				t.Fatalf("id = %q, want rs_1", id)
			}
			if !reflect.DeepEqual(summaries, tc.wantSums) {
				t.Fatalf("summaries = %q, want %q", summaries, tc.wantSums)
			}
			if _, ok := doneObj["future_field"]; !ok {
				t.Fatalf("done object dropped unknown field: %v", doneObj)
			}
		})
	}
}

// TestParseExactReasoningCanon_RejectsNullTypeAndStatus pins the documented
// reject of non-string scalars: JSON null into a string is a no-op in
// encoding/json, so null type/status must be rejected explicitly rather
// than emitted as empty/null shell or done fields.
func TestParseExactReasoningCanon_RejectsNullTypeAndStatus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		canon string
	}{
		{name: "null type", canon: `{"id":"rs_1","type":null,"summary":[]}`},
		{name: "null status", canon: `{"id":"rs_1","type":"reasoning","summary":[],"status":null}`},
		{name: "missing id", canon: `{"type":"reasoning","summary":[]}`},
		{name: "blank id", canon: `{"id":"  ","type":"reasoning","summary":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, _, _, _, err := parseExactReasoningCanon(jsoncodec.RawMessage(tc.canon)); err == nil {
				t.Fatalf("parseExactReasoningCanon(%s) succeeded, want invalid reasoning item", tc.canon)
			}
		})
	}
}
