package engine_test

import (
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/secretguard/engine"
	"github.com/aiproxer/aiproxer/internal/testkit"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/secretguard"
)

func TestBuildCatalog_MinSecretBytesDropsShort(t *testing.T) {
	t.Parallel()
	cat, err := engine.BuildCatalog([]engine.CatalogInput{
		{
			Name:           "OPENAI_API_KEY",
			Value:          testkit.SyntheticOpenAIAPIKey,
			SourceCategory: sdk.SourceCategoryProxyEnv,
		},
		{
			Name:           "AIP_TEST_SECRETGUARD_SHORT",
			Value:          testkit.SyntheticShortSecret,
			SourceCategory: sdk.SourceCategoryOperatorEnv,
		},
	}, 8)
	if err != nil {
		t.Fatal(err)
	}
	if cat.EntryCount() != 1 {
		t.Fatalf("EntryCount=%d want 1 (short secret dropped)", cat.EntryCount())
	}
}

func TestBuildCatalog_MinSecretBytesDefaultEight(t *testing.T) {
	t.Parallel()
	cat, err := engine.BuildCatalog([]engine.CatalogInput{
		{
			Name:           "AIP_TEST_SECRETGUARD_SHORT",
			Value:          testkit.SyntheticShortSecret,
			SourceCategory: sdk.SourceCategoryOperatorEnv,
		},
		{
			Name:           "OPENAI_API_KEY",
			Value:          testkit.SyntheticOpenAIAPIKey,
			SourceCategory: sdk.SourceCategoryProxyEnv,
		},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if cat.EntryCount() != 1 {
		t.Fatalf("EntryCount=%d want 1 when minSecretBytes defaults to 8", cat.EntryCount())
	}
}

func TestBuildCatalog_DedupeIdenticalValuesAliases(t *testing.T) {
	t.Parallel()
	cat, err := engine.BuildCatalog([]engine.CatalogInput{
		{
			Name:           "ZZZ_SHARED",
			Value:          testkit.SyntheticDuplicateValueAliasA,
			SourceCategory: sdk.SourceCategoryProxyEnv,
		},
		{
			Name:           "AAA_SHARED",
			Value:          testkit.SyntheticDuplicateValueAliasB,
			SourceCategory: sdk.SourceCategoryPopularEnv,
		},
	}, 8)
	if err != nil {
		t.Fatal(err)
	}
	if cat.EntryCount() != 1 {
		t.Fatalf("EntryCount=%d want 1 after value dedupe", cat.EntryCount())
	}

	m := engine.NewMatcher(cat)
	findings := m.ScanString("prefix " + testkit.SyntheticDuplicateValueAliasA + " suffix")
	assertFindingsNeverContainSecretValues(t, findings)
	if len(findings) != 1 {
		t.Fatalf("findings len=%d want 1", len(findings))
	}
	if findings[0].SecretRefName != "AAA_SHARED" {
		t.Fatalf("primary ref=%q want AAA_SHARED (lexicographically first)", findings[0].SecretRefName)
	}
	if len(findings[0].Aliases) != 1 || findings[0].Aliases[0] != "ZZZ_SHARED" {
		t.Fatalf("aliases=%v want [ZZZ_SHARED]", findings[0].Aliases)
	}
}

func TestBuildCatalog_EntryCountEmpty(t *testing.T) {
	t.Parallel()
	cat, err := engine.BuildCatalog(nil, 8)
	if err != nil {
		t.Fatal(err)
	}
	if cat.EntryCount() != 0 {
		t.Fatalf("EntryCount=%d want 0", cat.EntryCount())
	}
	if (*engine.Catalog)(nil).EntryCount() != 0 {
		t.Fatal("nil Catalog EntryCount must be 0")
	}
}

func TestCatalog_hasNoValuesOrSecretsMethods(t *testing.T) {
	t.Parallel()
	rt := reflect.TypeFor[*engine.Catalog]()
	for m := range rt.Methods() {
		switch m.Name {
		case "Values", "Secrets", "Env", "RawSecrets", "Catalog":
			t.Fatalf("Catalog must not expose raw accessor method %q", m.Name)
		}
	}
	elem := rt.Elem()
	for m := range elem.Methods() {
		switch m.Name {
		case "Values", "Secrets", "Env", "RawSecrets", "Catalog":
			t.Fatalf("Catalog must not expose raw accessor method %q", m.Name)
		}
	}
}

func TestBuildCatalog_MinSecretBytesBoundaryExactlyMinKeptBelowDropped(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		minBytes int
		atMin    string
		belowMin string
	}{
		{name: "default_eight", minBytes: 0, atMin: "12345678", belowMin: "1234567"},
		{name: "explicit_eight", minBytes: 8, atMin: "12345678", belowMin: "1234567"},
		{name: "custom_five", minBytes: 5, atMin: "abcde", belowMin: "abcd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cat, err := engine.BuildCatalog([]engine.CatalogInput{
				{Name: "AT_MIN", Value: tc.atMin, SourceCategory: sdk.SourceCategoryOperatorEnv},
				{Name: "BELOW_MIN", Value: tc.belowMin, SourceCategory: sdk.SourceCategoryOperatorEnv},
			}, tc.minBytes)
			if err != nil {
				t.Fatal(err)
			}
			if cat.EntryCount() != 1 {
				t.Fatalf("EntryCount=%d want 1: value of exactly min bytes kept, shorter dropped", cat.EntryCount())
			}
			m := engine.NewMatcher(cat)
			findings := m.ScanString("x" + tc.atMin + "y")
			if len(findings) != 1 || findings[0].SecretRefName != "AT_MIN" {
				t.Fatalf("at-min value must be scanned: %+v", findings)
			}
			if findings := m.ScanString("x" + tc.belowMin + "y"); len(findings) != 0 {
				t.Fatalf("below-min value must not be scanned: %+v", findings)
			}
		})
	}
}

func TestBuildCatalog_MultiAliasDedupeSortedPrimaryAndAliases(t *testing.T) {
	t.Parallel()
	cat, err := engine.BuildCatalog([]engine.CatalogInput{
		{
			Name:           "ZZZ_PRIMARY",
			Aliases:        []string{"MMM_ALIAS", "AAA_ALIAS"},
			Value:          testkit.SyntheticDuplicateValueAliasA,
			SourceCategory: sdk.SourceCategoryProxyEnv,
		},
		{
			Name:           "QQQ_OTHER",
			Value:          testkit.SyntheticDuplicateValueAliasB,
			SourceCategory: sdk.SourceCategoryPopularEnv,
		},
	}, 8)
	if err != nil {
		t.Fatal(err)
	}
	if cat.EntryCount() != 1 {
		t.Fatalf("EntryCount=%d want 1 after multi-name dedupe", cat.EntryCount())
	}
	m := engine.NewMatcher(cat)
	findings := m.ScanString("prefix " + testkit.SyntheticDuplicateValueAliasA + " suffix")
	assertFindingsNeverContainSecretValues(t, findings)
	if len(findings) != 1 {
		t.Fatalf("findings len=%d want 1", len(findings))
	}
	if findings[0].SecretRefName != "AAA_ALIAS" {
		t.Fatalf("primary ref=%q want AAA_ALIAS (lexicographically first of all names)", findings[0].SecretRefName)
	}
	wantAliases := []string{"MMM_ALIAS", "QQQ_OTHER", "ZZZ_PRIMARY"}
	if !reflect.DeepEqual(findings[0].Aliases, wantAliases) {
		t.Fatalf("aliases=%v want %v (all remaining names, sorted)", findings[0].Aliases, wantAliases)
	}
}
