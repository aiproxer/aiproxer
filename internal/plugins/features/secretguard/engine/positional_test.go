package engine

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/secretguard"
)

func TestMatcher_ScanOccurrencesReturnsDeterministicSafeSpans(t *testing.T) {
	t.Parallel()

	cat, err := BuildCatalog([]CatalogInput{{
		Name:           "OPENAI_API_KEY",
		Aliases:        []string{"API_KEY"},
		Value:          testkit.SyntheticOpenAIAPIKey,
		SourceCategory: sdk.SourceCategoryProxyEnv,
	}}, 8)
	if err != nil {
		t.Fatal(err)
	}
	matcher := NewMatcher(cat)
	prefix := "before "
	input := []byte(prefix + testkit.SyntheticOpenAIAPIKey + " after")
	got := matcher.ScanOccurrences(input)
	if len(got) != 1 {
		t.Fatalf("occurrences = %d, want one", len(got))
	}
	if got[0].Start != len(prefix) || got[0].End != len(prefix)+len(testkit.SyntheticOpenAIAPIKey) {
		t.Fatalf("span = %d..%d, want %d..%d", got[0].Start, got[0].End, len(prefix), len(prefix)+len(testkit.SyntheticOpenAIAPIKey))
	}
	if got[0].SecretRefName != "API_KEY" || got[0].SourceCategory != sdk.SourceCategoryProxyEnv {
		t.Fatalf("safe attribution = %#v", got[0])
	}
	if len(got[0].Aliases) != 1 || got[0].Aliases[0] != "OPENAI_API_KEY" {
		t.Fatalf("safe aliases = %#v", got[0].Aliases)
	}
}

// Claim: occurrences returned by ScanOccurrencesAndFindings do not alias the
// immutable catalog — mutating a returned Aliases slice cannot pollute
// later scans, matching the ScanOccurrences clone guarantee.
func TestMatcher_ScanOccurrencesAndFindingsOccurrenceAliasesDoNotAliasCatalog(t *testing.T) {
	t.Parallel()

	cat, err := BuildCatalog([]CatalogInput{{
		Name:           "OPENAI_API_KEY",
		Aliases:        []string{"API_KEY"},
		Value:          testkit.SyntheticOpenAIAPIKey,
		SourceCategory: sdk.SourceCategoryProxyEnv,
	}}, 8)
	if err != nil {
		t.Fatal(err)
	}
	matcher := NewMatcher(cat)
	input := "before " + testkit.SyntheticOpenAIAPIKey + " after"
	occurrences, findings := matcher.ScanOccurrencesAndFindings(input)
	if len(occurrences) != 1 || len(findings) != 1 {
		t.Fatalf("occurrences=%d findings=%d, want 1 and 1", len(occurrences), len(findings))
	}
	if len(occurrences[0].Aliases) != 1 || occurrences[0].Aliases[0] != "OPENAI_API_KEY" {
		t.Fatalf("occurrence aliases = %#v", occurrences[0].Aliases)
	}
	occurrences[0].Aliases[0] = "mutated-alias"
	if got := matcher.ScanString(input); len(got) != 1 || len(got[0].Aliases) != 1 || got[0].Aliases[0] != "OPENAI_API_KEY" {
		t.Fatalf("catalog polluted via occurrence aliases: findings = %#v", got)
	}
	again, _ := matcher.ScanOccurrencesAndFindings(input)
	if len(again) != 1 || len(again[0].Aliases) != 1 || again[0].Aliases[0] != "OPENAI_API_KEY" {
		t.Fatalf("catalog polluted via occurrence aliases: occurrences = %#v", again)
	}
}

// Claim: when two catalog entries share a primary name, ScanString and
// ScanOccurrencesAndFindings return findings in the same deterministic
// order (primary name, then catalog entry order), on every call.
func TestMatcher_ScanOccurrencesAndFindingsDuplicatePrimaryNameOrderMatchesScanString(t *testing.T) {
	t.Parallel()

	cat, err := BuildCatalog([]CatalogInput{
		{Name: "dup", Aliases: []string{"z-one"}, Value: "value-one-111"},
		{Name: "dup", Aliases: []string{"z-two"}, Value: "value-two-2222"},
	}, 8)
	if err != nil {
		t.Fatal(err)
	}
	matcher := NewMatcher(cat)
	// Catalog order is value-length descending, so the z-two entry (14 bytes)
	// precedes the z-one entry (13 bytes); equal primary names tie-break on it.
	input := "value-one-111 then value-two-2222 then value-two-2222"
	wantAliases := []string{"z-two", "z-one"}
	wantCounts := []int{2, 1}
	for trial := 0; trial < 8; trial++ {
		_, fused := matcher.ScanOccurrencesAndFindings(input)
		for name, findings := range map[string][]sdk.Finding{"fused": fused, "scan": matcher.ScanString(input)} {
			if len(findings) != 2 {
				t.Fatalf("trial %d %s findings = %d, want 2", trial, name, len(findings))
			}
			for i, finding := range findings {
				if len(finding.Aliases) != 1 || finding.Aliases[0] != wantAliases[i] || finding.OccurrenceCount != wantCounts[i] {
					t.Fatalf("trial %d %s finding %d = %+v, want alias %q count %d", trial, name, i, finding, wantAliases[i], wantCounts[i])
				}
			}
		}
	}
}
