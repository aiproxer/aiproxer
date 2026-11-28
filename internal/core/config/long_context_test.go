package config

import (
	"strings"
	"testing"
)

func TestLongContextValidation(t *testing.T) {
	valid := LongContextRule{
		ID: "api-rule", Backend: "api", Model: "logical", Tokens: 100, Boundary: LongContextAbove,
		Source: LongContextSource{URL: "https://example.com/pricing", RetrievedOn: "2026-11-20", EffectiveModel: "native"},
	}
	for _, tc := range []struct {
		name  string
		alter func(*LongContextRule)
		field string
	}{
		{"valid", nil, ""},
		{"invalid ID", func(r *LongContextRule) { r.ID = "has spaces" }, ".id"},
		{"empty model", func(r *LongContextRule) { r.Model = "" }, "model"},
		{"missing threshold", func(r *LongContextRule) { r.Tokens = 0 }, ".tokens"},
		{"unknown comparator", func(r *LongContextRule) { r.Boundary = ">" }, ".boundary"},
		{"missing provenance", func(r *LongContextRule) { r.Source.EffectiveModel = "" }, "effective_model"},
		{"non-HTTPS URL", func(r *LongContextRule) { r.Source.URL = "ftp://example.com/pricing" }, ".source.url"},
		{"invalid retrieval date", func(r *LongContextRule) { r.Source.RetrievedOn = "2026-02-30" }, ".source.retrieved_on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := valid
			if tc.alter != nil {
				tc.alter(&rule)
			}
			cfg := Config{}
			cfg.Observability.Metrics.LongContext.Rules = []LongContextRule{rule}
			err := validateObservability(&cfg)
			if tc.field == "" && err != nil || tc.field != "" && (err == nil || !strings.Contains(err.Error(), tc.field)) {
				t.Fatalf("got %v, want field %q", err, tc.field)
			}
		})
	}
	for _, tc := range []struct {
		other LongContextRule
		field string
	}{
		{valid, ".id"},
		{func() LongContextRule { r := valid; r.ID = "other"; return r }(), "duplicate backend/model"},
	} {
		err := (LongContextConfig{Rules: []LongContextRule{valid, tc.other}}).Validate()
		if err == nil || !strings.Contains(err.Error(), tc.field) {
			t.Fatalf("got %v, want %q", err, tc.field)
		}
	}
}
