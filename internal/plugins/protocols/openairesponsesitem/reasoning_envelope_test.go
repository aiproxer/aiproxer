package openairesponsesitem

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestCanonizeReasoningItemOpaque_presenceVariants(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "minimal",
			in:   `{"id":"rs_1","summary":[]}`,
			want: `{"id":"rs_1","type":"reasoning","summary":[]}`,
		},
		{
			name: "with_type_status",
			in:   `{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"s"}],"status":"completed"}`,
			want: `{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"s"}],"status":"completed"}`,
		},
		{
			name: "content_present",
			in:   `{"id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"c"}]}`,
			want: `{"id":"rs_1","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"c"}]}`,
		},
		{
			name: "encrypted_absent",
			in:   `{"id":"rs_1","summary":[]}`,
			want: `{"id":"rs_1","type":"reasoning","summary":[]}`,
		},
		{
			name: "encrypted_null",
			in:   `{"id":"rs_1","summary":[],"encrypted_content":null}`,
			want: `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":null}`,
		},
		{
			name: "encrypted_string",
			in:   `{"id":"rs_1","summary":[],"encrypted_content":"enc"}`,
			want: `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"enc"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := CanonizeReasoningItemOpaque([]byte(tc.in))
			if err != nil {
				t.Fatalf("CanonizeReasoningItemOpaque: %v", err)
			}
			assertJSONEqual(t, tc.want, string(got))
		})
	}
}

func TestCanonizeReasoningItemOpaque_rejects(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
	}{
		{name: "missing_id", in: `{"summary":[]}`},
		{name: "empty_id", in: `{"id":"","summary":[]}`},
		{name: "whitespace_id", in: `{"id":"  ","summary":[]}`},
		{name: "missing_summary", in: `{"id":"rs_1"}`},
		{name: "summary_null", in: `{"id":"rs_1","summary":null}`},
		{name: "summary_object", in: `{"id":"rs_1","summary":{}}`},
		{name: "summary_string", in: `{"id":"rs_1","summary":"x"}`},
		{name: "content_null", in: `{"id":"rs_1","summary":[],"content":null}`},
		{name: "content_string", in: `{"id":"rs_1","summary":[],"content":"x"}`},
		{name: "encrypted_number", in: `{"id":"rs_1","summary":[],"encrypted_content":1}`},
		{name: "bad_type", in: `{"id":"rs_1","type":"message","summary":[]}`},
		{name: "bad_status", in: `{"id":"rs_1","summary":[],"status":"failed"}`},
		{name: "null_status", in: `{"id":"rs_1","summary":[],"status":null}`},
		{name: "numeric_id", in: `{"id":123,"summary":[]}`},
		{name: "unknown_field", in: `{"id":"rs_1","summary":[],"extra":1}`},
		{name: "malformed", in: `{`},
		{name: "trailing_garbage_syntax", in: `{"id":"rs_1","summary":[]}garbage`},
		{name: "trailing_second_value", in: `{"id":"rs_1","summary":[]}{"id":"rs_2"}`},
		{name: "duplicate_top_level_id", in: `{"id":"rs_1","summary":[],"id":"rs_2"}`},
		{name: "duplicate_nested_summary_key", in: `{"id":"rs_1","summary":[{"type":"summary_text","text":"a","text":"b"}]}`},
		{name: "summary_wrong_type", in: `{"id":"rs_1","summary":[{"type":"reasoning_text","text":"SECRET_SUM"}]}`},
		{name: "summary_missing_type", in: `{"id":"rs_1","summary":[{"text":"SECRET_SUM"}]}`},
		{name: "summary_missing_text", in: `{"id":"rs_1","summary":[{"type":"summary_text"}]}`},
		{name: "summary_unknown_field", in: `{"id":"rs_1","summary":[{"type":"summary_text","text":"SECRET_SUM","extra":1}]}`},
		{name: "summary_non_object", in: `{"id":"rs_1","summary":["SECRET_SUM"]}`},
		{name: "content_wrong_type", in: `{"id":"rs_1","summary":[],"content":[{"type":"summary_text","text":"SECRET_BODY"}]}`},
		{name: "content_missing_type", in: `{"id":"rs_1","summary":[],"content":[{"text":"SECRET_BODY"}]}`},
		{name: "content_unknown_field", in: `{"id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"SECRET_BODY","extra":true}]}`},
		{name: "content_non_object", in: `{"id":"rs_1","summary":[],"content":[1]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := CanonizeReasoningItemOpaque([]byte(tc.in))
			if err == nil {
				t.Fatalf("expected error, got %s", got)
			}
			msg := err.Error()
			for _, leak := range []string{"rs_1", "rs_2", `"enc"`, `[{"`, "garbage", "SECRET_SUM", "SECRET_BODY"} {
				if strings.Contains(msg, leak) {
					t.Fatalf("error must be content-safe, got %v", err)
				}
			}
			if got != nil {
				t.Fatalf("opaque must be nil on error")
			}
		})
	}
}

func TestCanonizeReasoningItemOpaque_nestedElementsCanonical(t *testing.T) {
	t.Parallel()
	got, err := CanonizeReasoningItemOpaque([]byte(`{"id":"rs_1","summary":[{"text":"s","type":"summary_text"}],"content":[{"text":"c","type":"reasoning_text"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, `{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"s"}],"content":[{"type":"reasoning_text","text":"c"}]}`, string(got))
}

func TestCanonizeReasoningItemOpaque_typeAbsentCanonicalizesToReasoning(t *testing.T) {
	t.Parallel()
	got, err := CanonizeReasoningItemOpaque([]byte(`{"id":"rs_1","summary":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, `{"id":"rs_1","type":"reasoning","summary":[]}`, string(got))
}

func TestCanonizeReasoningItemOpaque_emptyArraysAccepted(t *testing.T) {
	t.Parallel()
	got, err := CanonizeReasoningItemOpaque([]byte(`{"id":"rs_1","summary":[],"content":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, `{"id":"rs_1","type":"reasoning","summary":[],"content":[]}`, string(got))
}

func TestCanonizeReasoningItemOpaque_whitespaceEquivalentDedupeForm(t *testing.T) {
	t.Parallel()
	a, err := CanonizeReasoningItemOpaque([]byte(`{"id":"rs_1","summary":[],"status":"completed"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := CanonizeReasoningItemOpaque([]byte(`{ "status" : "completed" , "summary" : [] , "id" : "rs_1" }`))
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatalf("canonical forms differ\n%s\n%s", a, b)
	}
}

func TestCanonizeReasoningItemOpaque_oversize(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat("x", aipapi.MaxReasoningOpaqueBytes)
	in := `{"id":"rs_1","summary":[],"encrypted_content":"` + pad + `"}`
	_, err := CanonizeReasoningItemOpaque([]byte(in))
	if err == nil {
		t.Fatal("expected oversize error")
	}
}

func assertJSONEqual(t *testing.T, want, got string) {
	t.Helper()
	var w, g any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("want json: %v", err)
	}
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("got json: %v", err)
	}
	wb, _ := json.Marshal(w)
	gb, _ := json.Marshal(g)
	if string(wb) != string(gb) {
		t.Fatalf("json mismatch\nwant %s\ngot  %s", wb, gb)
	}
}

// Claim: CanonizeReasoningItemOpaqueWithCarriers returns the canonical
// envelope and the carriers extracted from it in one pass, matching what
// producers previously obtained by canonizing and then re-parsing (#2886).
// Source: dual-carrying producers (frontend decode, plugin adapter) share
// this single-pass extraction.
// Mutant: carriers derived from the raw input instead of the canonical
// form -> canonized summary/presence silently differs -> FAIL.
func TestCanonizeWithCarriers2886(t *testing.T) {
	t.Parallel()
	canon, carriers, err := CanonizeReasoningItemOpaqueWithCarriers([]byte(`{"id":"rs_1","summary":[{"type":"summary_text","text":"plan"}],"content":[{"type":"reasoning_text","text":"body"}],"encrypted_content":"enc","status":"incomplete"}`))
	if err != nil {
		t.Fatalf("canonize with carriers: %v", err)
	}
	if carriers.ID != "rs_1" || carriers.Status != aipapi.ItemStatusIncomplete {
		t.Fatalf("identity carriers = %q/%q, want rs_1/incomplete", carriers.ID, carriers.Status)
	}
	if !carriers.SummaryPresent || !carriers.EncryptedContentPresent || !carriers.ContentPresent || !strings.Contains(string(carriers.Content), "body") {
		t.Fatalf("presence flags = %v/%v/%v, want all true with body content", carriers.SummaryPresent, carriers.EncryptedContentPresent, carriers.ContentPresent)
	}
	_, again, err := CanonizeReasoningItemOpaqueWithCarriers(canon)
	if err != nil {
		t.Fatalf("re-canonize: %v", err)
	}
	if again.ID != carriers.ID || string(again.Summary) != string(carriers.Summary) || string(again.Content) != string(carriers.Content) || string(again.EncryptedContent) != string(carriers.EncryptedContent) {
		t.Fatalf("single-pass carriers = %+v, re-parsed = %+v", carriers, again)
	}
	// ApplyTo overwrites present fields and clears fields absent from the
	// envelope, so a part (or DTO-seeded part) shows exactly the envelope's
	// history.
	part := &aipapi.ReasoningPart{
		Content:                 json.RawMessage(`[]`),
		ContentPresent:          true,
		EncryptedContent:        json.RawMessage(`"stale"`),
		EncryptedContentPresent: true,
	}
	carriers.ApplyTo(part)
	if part.ID != "rs_1" || part.Status != aipapi.ItemStatusIncomplete || !part.ContentPresent || !strings.Contains(string(part.Content), "body") || string(part.EncryptedContent) != `"enc"` {
		t.Fatalf("applied part = %+v, want envelope carriers applied", part)
	}
	sparse := EnvelopeCarriers{ID: "rs_2"}
	sparse.ApplyTo(part)
	if part.ID != "rs_2" || part.SummaryPresent || part.EncryptedContentPresent || len(part.EncryptedContent) != 0 {
		t.Fatalf("sparse-applied part = %+v, want id-only carriers", part)
	}

	// Carrier extraction is strict: envelopes missing summary or carrying
	// null/non-string id/status are canonization errors, never sparse
	// carriers (presence fidelity: absent, null, and invalid stay distinct).
	for name, raw := range map[string]string{
		"missing summary":   `{"id":"rs_2"}`,
		"numeric id":        `{"id":123,"summary":[]}`,
		"null id":           `{"id":null,"summary":[]}`,
		"numeric status":    `{"id":"rs_1","summary":[],"status":7}`,
		"null status":       `{"id":"rs_1","summary":[],"status":null}`,
		"malformed":         `{`,
		"unknown field":     `{"id":"rs_1","extra":1}`,
		"invalid type":      `{"id":"rs_1","type":"other","summary":[]}`,
		"null content":      `{"id":"rs_1","summary":[],"content":null}`,
		"numeric encrypted": `{"id":"rs_1","summary":[],"encrypted_content":42}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, _, err := CanonizeReasoningItemOpaqueWithCarriers([]byte(raw)); err == nil {
				t.Fatalf("expected canonize error for %s", raw)
			}
		})
	}
}
