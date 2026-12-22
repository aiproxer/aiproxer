package openresponses

import (
	"errors"
	"strings"
	"testing"
)

// Claim: a reasoning item whose legacy reasoning plaintext diverges
// from its official summary/content plaintext is a malformed hybrid:
// downstream, the legacy Text and the official carriers are independent
// plaintext sources and only one can cross a dialect bridge, so one
// would be silently dropped. Decoding fails closed instead.
// Source: external protocol review delta follow-up (hybrid
// summary+legacy reasoning dropped LEGACY text under lossless).
// Mutant: accept divergent carriers -> downstream silent drop -> FAIL.
func TestDecodeRequest_HybridLegacyAndOfficialReasoningFailsClosed(t *testing.T) {
	t.Parallel()
	bodies := map[string]string{
		"summary plus legacy string":    `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"reasoning","id":"rs_1","status":"completed","summary":[{"type":"summary_text","text":"SUM"}],"reasoning":"LEGACY-TEXT"}]}`,
		"content plus legacy object":    `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"reasoning","id":"rs_1","status":"completed","content":[{"type":"output_text","text":"TRACE"}],"reasoning":{"text":"LEGACY-TEXT"}}]}`,
		"content string plus legacy":    `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"reasoning","id":"rs_1","status":"completed","content":"TRACE","reasoning":"LEGACY-TEXT"}]}`,
		"padded summary plus legacy":    `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"reasoning","id":"rs_1","status":"completed","summary":[ {"type":"summary_text","text":"SUM"} ],"reasoning":"LEGACY-TEXT"}]}`,
		"padded content plus legacyobj": `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"reasoning","id":"rs_1","status":"completed","content":[ {"type":"output_text","text":"TRACE"} ],"reasoning":{"text":"LEGACY-TEXT"}}]}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, _, err := DecodeRequest([]byte(body)); !errors.Is(err, ErrDecodeFailed) {
				t.Fatalf("%s: hybrid legacy+official reasoning must fail with ErrDecodeFailed, got %v", name, err)
			}
		})
	}
}

// Claim: single-carrier shapes still decode with their plaintext and
// carriers intact, including empty official carriers (any JSON
// whitespace form), derived-equal dual carriers, and empty legacy
// placeholders beside official carriers.
// Source: external protocol review delta follow-up; encoder dual-emit
// of derived Text beside exact carriers (#2886) must re-decode.
// Mutant: guard fires on these shapes -> FAIL.
func TestDecodeRequest_SingleCarrierReasoningDecodes(t *testing.T) {
	t.Parallel()
	prefix := `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"reasoning","id":"rs_1","status":"completed"`
	suffix := `}]}`
	cases := []struct {
		name           string
		item           string
		wantText       string
		wantSignature  string
		wantSummaryHas string
		wantContentHas string
	}{
		{name: "legacy only", item: `,"reasoning":"LEGACY-TEXT"`, wantText: "LEGACY-TEXT"},
		{name: "legacy object only", item: `,"reasoning":{"text":"LEGACY-TEXT"}`, wantText: "LEGACY-TEXT"},
		{name: "official only", item: `,"summary":[{"type":"summary_text","text":"SUM"}],"content":[{"type":"output_text","text":"TRACE"}],"encrypted_content":null`, wantText: "TRACE", wantSummaryHas: "SUM", wantContentHas: "TRACE"},
		{name: "empty array official plus legacy", item: `,"summary":[],"reasoning":"LEGACY-TEXT"`, wantText: "LEGACY-TEXT"},
		{name: "whitespace summary plus legacy", item: `,"summary":[ ],"reasoning":"LEGACY-TEXT"`, wantText: "LEGACY-TEXT"},
		{name: "whitespace content plus legacy", item: ",\"content\":[\n\t ],\"reasoning\":\"LEGACY-TEXT\"", wantText: "LEGACY-TEXT"},
		{name: "empty string content plus legacy", item: `,"content":"","reasoning":"LEGACY-TEXT"`, wantText: "LEGACY-TEXT", wantContentHas: `""`},
		{name: "derived equal summary object", item: `,"summary":[{"type":"summary_text","text":"SUM"}],"reasoning":{"text":"SUM"}`, wantText: "SUM", wantSummaryHas: "SUM"},
		{name: "derived equal content object", item: `,"content":[{"type":"output_text","text":"TRACE"}],"reasoning":{"text":"TRACE"}`, wantText: "TRACE", wantContentHas: "TRACE"},
		{name: "derived equal content string", item: `,"content":"TRACE","reasoning":"TRACE"`, wantText: "TRACE", wantContentHas: "TRACE"},
		{name: "derived whitespace variant", item: `,"summary":[{"type":"summary_text","text":"SU"},{"type":"summary_text","text":"M"}],"reasoning":{"text":"SUM"}`, wantText: "SUM", wantSummaryHas: "SU"},
		{name: "empty legacy string plus official", item: `,"summary":[{"type":"summary_text","text":"SUM"}],"reasoning":""`, wantText: "", wantSummaryHas: "SUM"},
		{name: "signature only legacy plus official", item: `,"summary":[{"type":"summary_text","text":"SUM"}],"reasoning":{"signature":"sig"}`, wantText: "", wantSignature: "sig", wantSummaryHas: "SUM"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, call, err := DecodeRequest([]byte(prefix + tc.item + suffix))
			if err != nil {
				t.Fatalf("%s: single-carrier reasoning must decode: %v", tc.name, err)
			}
			if len(call.Items) != 2 || call.Items[1].Reasoning == nil || call.Items[1].Reasoning.Reasoning == nil {
				t.Fatalf("%s: decoded call must carry the reasoning item at [1], got %+v", tc.name, call.Items)
			}
			rp := call.Items[1].Reasoning.Reasoning
			if rp.Text != tc.wantText {
				t.Errorf("%s: Text = %q, want %q", tc.name, rp.Text, tc.wantText)
			}
			if rp.Signature != tc.wantSignature {
				t.Errorf("%s: Signature = %q, want %q", tc.name, rp.Signature, tc.wantSignature)
			}
			if tc.wantSummaryHas != "" && !strings.Contains(string(rp.Summary), tc.wantSummaryHas) {
				t.Errorf("%s: Summary = %q, want containing %q", tc.name, string(rp.Summary), tc.wantSummaryHas)
			}
			if tc.wantContentHas != "" && !strings.Contains(string(rp.Content), tc.wantContentHas) {
				t.Errorf("%s: Content = %q, want containing %q", tc.name, string(rp.Content), tc.wantContentHas)
			}
		})
	}
}

// Claim: an official-only reasoning item survives EncodeRequest and
// re-decodes, even though the encoder dual-emits the derived Text as
// a legacy reasoning object beside the exact carriers.
// Source: encoder exact-fields dual-emit (#2886) crossed with the
// hybrid guard (#3424 follow-up).
// Mutant: presence-based hybrid guard -> own encoder output fails -> FAIL.
func TestEncodeDecode_OfficialReasoningRoundTrips(t *testing.T) {
	t.Parallel()
	body := `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},{"type":"reasoning","id":"rs_1","status":"completed","summary":[{"type":"summary_text","text":"SUM"}],"content":[{"type":"output_text","text":"TRACE"}]}]}`
	_, call, err := DecodeRequest([]byte(body))
	if err != nil {
		t.Fatalf("decode official-only: %v", err)
	}
	encoded, err := EncodeRequest(call)
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	_, reDecoded, err := DecodeRequest(encoded)
	if err != nil {
		t.Fatalf("encoded output must re-decode: %v (%s)", err, encoded)
	}
	if len(reDecoded.Items) != 2 || reDecoded.Items[1].Reasoning == nil || reDecoded.Items[1].Reasoning.Reasoning == nil {
		t.Fatalf("re-decoded call must carry the reasoning item, got %+v", reDecoded.Items)
	}
	rp := reDecoded.Items[1].Reasoning.Reasoning
	if rp.Text != "TRACE" || !strings.Contains(string(rp.Summary), "SUM") || !strings.Contains(string(rp.Content), "TRACE") {
		t.Fatalf("round-tripped reasoning = Text %q Summary %q Content %q, want TRACE/SUM/TRACE", rp.Text, string(rp.Summary), string(rp.Content))
	}
}
