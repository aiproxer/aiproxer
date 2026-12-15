package app_test

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

// digestReference is the original generic-unmarshal digest, kept as the
// equivalence oracle for the scanning implementation.
func digestReference(raw string, pol domain.PolicyMetadata) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var top map[string]any
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		return `{"digest":"invalid_json"}`
	}
	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := map[string]any{
		"field_keys": keys,
		"byte_len":   len(raw),
	}
	if strings.EqualFold(strings.TrimSpace(pol.RedactionProfile), "strict") {
		out["strict"] = true
	}
	b, err := json.Marshal(out)
	if err != nil {
		return `{"digest":"marshal_error"}`
	}
	return string(b)
}

func canonicalDigest(t *testing.T, s string) string {
	t.Helper()
	if s == "" {
		return s
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("digest is not JSON object: %q: %v", s, err)
	}
	if fk, ok := v["field_keys"].([]any); ok {
		keys := make([]string, 0, len(fk))
		for _, k := range fk {
			ks, ok := k.(string)
			if !ok {
				t.Fatalf("field_keys element not string: %#v", k)
			}
			keys = append(keys, ks)
		}
		sort.Strings(keys)
		v["field_keys"] = keys
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDigestJSONFields_EquivalentToGenericDigest(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		pol  domain.PolicyMetadata
	}{
		{"typical wire", `{"delta":"0123456789abcdefghijklmnopqrstuvwxyzABCD","kind":"text_delta","message_index":0}`, domain.PolicyMetadata{}},
		{"nested values", `{"a":{"b":[1,2,{"c":"x,y}z"}]},"d":[true,false,null],"e":-1.5e+10}`, domain.PolicyMetadata{}},
		{"escaped key", `{"a\"b":1,"plain":2}`, domain.PolicyMetadata{}},
		{"unicode escape key", `{"\u00e9":1}`, domain.PolicyMetadata{}},
		{"duplicate keys", `{"k":1,"k":2,"j":3}`, domain.PolicyMetadata{}},
		{"empty object", `{}`, domain.PolicyMetadata{}},
		{"empty object spaced", " { } ", domain.PolicyMetadata{}},
		{"html key", `{"a<b>&c":1}`, domain.PolicyMetadata{}},
		{"strict", `{"k":1}`, domain.PolicyMetadata{RedactionProfile: " Strict "}},
		{"padded", "  {\"k\" : \"v\"}  ", domain.PolicyMetadata{}},
		{"invalid trailing", `{"k":1} garbage`, domain.PolicyMetadata{}},
		{"invalid unclosed", `{"k":1`, domain.PolicyMetadata{}},
		{"invalid literal", `{"k":tru}`, domain.PolicyMetadata{}},
		{"invalid escape", `{"k":"a\q"}`, domain.PolicyMetadata{}},
		{"invalid bracket mismatch", `{"k":[1,2}`, domain.PolicyMetadata{}},
		{"invalid missing comma in array", `{"k":[1 2]}`, domain.PolicyMetadata{}},
		{"invalid trailing comma object", `{"k":1,}`, domain.PolicyMetadata{}},
		{"invalid trailing comma array", `{"k":[1,]}`, domain.PolicyMetadata{}},
		{"invalid missing colon nested", `{"k":{"j" 1}}`, domain.PolicyMetadata{}},
		{"deeply nested ok", `{"k":[[[[[[[[[[1]]]]]]]]]]}`, domain.PolicyMetadata{}},
		{"top level array", `[1,2]`, domain.PolicyMetadata{}},
		{"top level string", `"x"`, domain.PolicyMetadata{}},
		{"empty", ``, domain.PolicyMetadata{}},
		{"whitespace only", "  ", domain.PolicyMetadata{}},
		{"string with brackets", `{"k":"}{][","j":"\\"}`, domain.PolicyMetadata{}},
		{"numbers", `{"a":0,"b":-0.5,"c":1E-9,"d":12345678901234567890}`, domain.PolicyMetadata{}},
		{"float overflow", `{"k":1e309}`, domain.PolicyMetadata{}},
		{"float overflow negative", `{"k":-1e309}`, domain.PolicyMetadata{}},
		{"float overflow large exponent", `{"k":1e400}`, domain.PolicyMetadata{}},
		{"float overflow above max finite", `{"k":9e308}`, domain.PolicyMetadata{}},
		{"huge integer overflow", `{"k":` + strings.Repeat("9", 400) + `}`, domain.PolicyMetadata{}},
		{"nested array float overflow", `{"k":[1e309]}`, domain.PolicyMetadata{}},
		{"nested object float overflow", `{"k":{"j":1e309}}`, domain.PolicyMetadata{}},
		{"strict float overflow", `{"k":1e309}`, domain.PolicyMetadata{RedactionProfile: "strict"}},
		{"float underflow accepted", `{"k":1e-9999}`, domain.PolicyMetadata{}},
		{"zero mantissa huge exponent accepted", `{"k":0e9999}`, domain.PolicyMetadata{}},
		{"float max finite accepted", `{"k":1e308,"j":9e307}`, domain.PolicyMetadata{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := app.DigestJSONFields(tc.raw, tc.pol)
			want := digestReference(tc.raw, tc.pol)
			if canonicalDigest(t, got) != canonicalDigest(t, want) {
				t.Fatalf("DigestJSONFields(%q) = %q, want (canonical) %q", tc.raw, got, want)
			}
			if got != "" && !json.Valid([]byte(got)) {
				t.Fatalf("digest not valid JSON: %q", got)
			}
		})
	}
}

// The generic path's nesting limit (10000) counts the top-level object, so
// 9999 containers under the top key are accepted and 10000 are not.
func TestDigestJSONFields_DepthBoundaryMatchesGeneric(t *testing.T) {
	t.Parallel()
	builders := map[string]func(n int) string{
		"empty arrays": func(n int) string {
			return `{"k":` + strings.Repeat("[", n) + strings.Repeat("]", n) + `}`
		},
		"scalar arrays": func(n int) string {
			return `{"k":` + strings.Repeat("[", n) + "1" + strings.Repeat("]", n) + `}`
		},
		"nested objects": func(n int) string {
			return `{"k":` + strings.Repeat(`{"a":`, n) + "1" + strings.Repeat("}", n) + `}`
		},
	}
	for name, build := range builders {
		for _, n := range []int{9999, 10000} {
			raw := build(n)
			got := app.DigestJSONFields(raw, domain.PolicyMetadata{})
			want := digestReference(raw, domain.PolicyMetadata{})
			if canonicalDigest(t, got) != canonicalDigest(t, want) {
				t.Fatalf("%s n=%d: got %q, want (canonical) %q", name, n, got, want)
			}
		}
	}
}

// Scanned plain keys are written byte-identically to the old map marshal,
// including HTML escaping of <, > and &.
func TestDigestJSONFields_HTMLKeyExactBytes(t *testing.T) {
	t.Parallel()
	got := app.DigestJSONFields(`{"a<b>&c":1}`, domain.PolicyMetadata{})
	want := `{"byte_len":12,"field_keys":["a\u003cb\u003e\u0026c"]}`
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestDigestJSONFields_TypicalWireExactForm(t *testing.T) {
	t.Parallel()
	got := app.DigestJSONFields(`{"kind":"text_delta","message_index":0}`, domain.PolicyMetadata{})
	want := `{"byte_len":39,"field_keys":["kind","message_index"]}`
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestRecorder_auditStrictRedactsCorrelation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := memory.New(memory.Options{})
	sid := domain.SessionID("sess-redact")
	fp := domain.TokenFingerprint{}
	fp[7] = 7
	_, err := st.Create(ctx, domain.CreateRecord{
		SessionID: sid, ResumeFingerprint: fp, Owner: domain.PrincipalRef{ID: "o"},
		Policy: domain.PolicyMetadata{TranscriptEnabled: false, RedactionProfile: "strict"},
		ALegID: "a", ResumeEligible: true, CreatedAt: time.Unix(1, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := app.NewRecorder(st, app.WithStreamRecordingMode(app.StreamRecordingPerDelta))
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.RecordPostHookStreamEvent(ctx, app.StreamEventRecordInput{
		Now: time.Unix(2, 0), SessionID: sid, TurnID: "t1", BLegID: "b", BackendID: "bk",
		Policy: domain.PolicyMetadata{
			TranscriptEnabled: false,
			RedactionProfile:  "strict",
		},
		EventKind:               "response_started",
		ProviderCorrelationJSON: `{"secret":"x"}`,
	}); err != nil {
		t.Fatal(err)
	}
	aud, err := st.Audit(ctx, sid, domain.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var sawRedacted bool
	for _, a := range aud {
		if a.Action != "stream_post_hook" {
			continue
		}
		if !strings.Contains(a.Result, "provider_correlation") {
			continue
		}
		if strings.Contains(a.Result, "secret") {
			t.Fatalf("leaked secret: %s", a.Result)
		}
		var env map[string]any
		_ = json.Unmarshal([]byte(a.Result), &env)
		pc, ok := env["provider_correlation"].(map[string]any)
		if ok && pc["redacted"] == true {
			sawRedacted = true
		}
	}
	if !sawRedacted {
		t.Fatalf("expected redacted provider correlation in audit: %#v", aud)
	}
}

func TestRecorder_auditRawDeniedByDefault(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := memory.New(memory.Options{})
	sid := domain.SessionID("sess-raw-deny")
	fp := domain.TokenFingerprint{}
	fp[8] = 8
	_, err := st.Create(ctx, domain.CreateRecord{
		SessionID: sid, ResumeFingerprint: fp, Owner: domain.PrincipalRef{ID: "o"},
		Policy: domain.PolicyMetadata{TranscriptEnabled: false, AuditMode: "best_effort"},
		ALegID: "a", ResumeEligible: true, CreatedAt: time.Unix(1, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := app.NewRecorder(st, app.WithStreamRecordingMode(app.StreamRecordingPerDelta))
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.RecordPostHookStreamEvent(ctx, app.StreamEventRecordInput{
		Now: time.Unix(2, 0), SessionID: sid, TurnID: "t1", BLegID: "b", BackendID: "bk",
		Policy:           domain.PolicyMetadata{TranscriptEnabled: false, AuditMode: "best_effort"},
		EventKind:        "text_delta",
		EventPayloadJSON: `{"delta":"hello"}`,
	}); err != nil {
		t.Fatal(err)
	}
	aud, err := st.Audit(ctx, sid, domain.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range aud {
		if a.Action != "stream_post_hook" {
			continue
		}
		if !strings.Contains(a.Result, `"raw_payload_denied":true`) {
			t.Fatalf("expected raw denial: %s", a.Result)
		}
		if strings.Contains(a.Result, `"delta":"hello"`) {
			t.Fatalf("raw payload leaked: %s", a.Result)
		}
	}
}

func TestRecorder_auditFullModeEmbedsEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := memory.New(memory.Options{})
	sid := domain.SessionID("sess-full-audit")
	fp := domain.TokenFingerprint{}
	fp[9] = 9
	_, err := st.Create(ctx, domain.CreateRecord{
		SessionID: sid, ResumeFingerprint: fp, Owner: domain.PrincipalRef{ID: "o"},
		Policy: domain.PolicyMetadata{TranscriptEnabled: false, AuditMode: "full"},
		ALegID: "a", ResumeEligible: true, CreatedAt: time.Unix(1, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := app.NewRecorder(st, app.WithStreamRecordingMode(app.StreamRecordingPerDelta))
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.RecordPostHookStreamEvent(ctx, app.StreamEventRecordInput{
		Now: time.Unix(2, 0), SessionID: sid, TurnID: "t1", BLegID: "b", BackendID: "bk",
		Policy:           domain.PolicyMetadata{TranscriptEnabled: false, AuditMode: "full"},
		EventKind:        "text_delta",
		EventPayloadJSON: `{"delta":"visible"}`,
	}); err != nil {
		t.Fatal(err)
	}
	aud, err := st.Audit(ctx, sid, domain.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var saw bool
	for _, a := range aud {
		if a.Action == "stream_post_hook" && strings.Contains(a.Result, "visible") {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("expected full audit payload: %#v", aud)
	}
}
