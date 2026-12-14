package secretguard

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/features/secretguard/engine"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/secretguard"
	"github.com/stretchr/testify/require"
)

func TestSpillScanMatchesInlineAtBudget(t *testing.T) {
	t.Parallel()
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	text := strings.Repeat("x", (32<<10)-5) + "fixture-label" + strings.Repeat("sample text ", 6000)
	src, err := session.Store(strings.NewReader(text), int64(len(text)))
	require.NoError(t, err)
	blob, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)
	catalog, err := engine.BuildCatalog([]engine.CatalogInput{{Value: "fixture-label", Name: "test", SourceCategory: sdk.SourceCategoryProxyEnv}}, 8)
	require.NoError(t, err)
	m := engine.AsMatcher(engine.NewMatcher(catalog))
	for _, action := range []string{ActionBlock, ActionRedact} {
		t.Run(action, func(t *testing.T) {
			inline := guardBlobCall(text, nil)
			spilled := guardBlobCall("", blob)
			cfg := mustCfg(t, action)
			cfg.ScanMaxBytes = len("prefix") + len(text)
			g := NewGuard(cfg)
			want, err := g.Evaluate(t.Context(), &inline, sdk.Meta{}, servicesWith(m))
			require.NoError(t, err)
			got, err := g.Evaluate(t.Context(), &spilled, sdk.Meta{}, servicesWith(m))
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.False(t, got.ScanLimitHit)
			require.NotEmpty(t, got.Findings)
			if action == ActionRedact {
				require.Equal(t, sdk.OutcomeRedacted, got.Outcome)
				require.Equal(t, inline, spilled)
			} else {
				require.Equal(t, sdk.OutcomeBlock, got.Outcome)
				require.Same(t, blob, spilled.Items[0].Content[1].TextBlob)
			}
		})
	}
}

func TestUnscannableBlobNeverPassesEnforcement(t *testing.T) {
	t.Parallel()
	m := newExactStub("fixture-label", "test", sdk.SourceCategoryProxyEnv)
	for _, action := range []string{ActionBlock, ActionRedact} {
		t.Run(action, func(t *testing.T) {
			cfg := mustCfg(t, action)
			cfg.ScanMaxBytes = len("prefix") + len("fixture-label") - 1
			g := NewGuard(cfg)
			src := &unreadableGuardBlob{}
			blob, err := aipapi.NewContentBlob(src)
			require.NoError(t, err)
			inline := guardBlobCall("fixture-label", nil)
			spilled := guardBlobCall("", blob)
			want, err := g.Evaluate(t.Context(), &inline, sdk.Meta{}, servicesWith(m))
			require.NoError(t, err)
			got, err := g.Evaluate(t.Context(), &spilled, sdk.Meta{}, servicesWith(m))
			require.NoError(t, err)
			require.Equal(t, want, got)
			require.Equal(t, sdk.OutcomeBlock, got.Outcome)
			require.True(t, got.ScanLimitHit)
			require.Empty(t, got.Findings)
			require.Zero(t, src.opens)
			require.Same(t, blob, spilled.Items[0].Content[1].TextBlob)

			cfg.ScanMaxBytes++
			_, err = NewGuard(cfg).Evaluate(t.Context(), &spilled, sdk.Meta{}, servicesWith(m))
			require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
			require.Equal(t, 1, src.opens)
			require.Same(t, blob, spilled.Items[0].Content[1].TextBlob)
		})
	}
}

func TestSpillJSONRedactionUpdatesMirror(t *testing.T) {
	t.Parallel()
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	raw := `{"label":"fixture-label","text":"` + strings.Repeat("sample ", 10000) + `"}`
	src, err := session.Store(strings.NewReader(raw), int64(len(raw)))
	require.NoError(t, err)
	blob, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)
	inline := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{
		Kind: aipapi.ContentPartJSON, Text: raw, Annotation: &aipapi.AnnotationPart{Type: "json_content", Data: json.RawMessage(raw)},
	}}}}}
	spilled := aipapi.CloneCall(inline)
	part := &spilled.Items[0].Content[0]
	part.Text, part.TextBlob = "", blob
	m := newExactStub("fixture-label", "test", sdk.SourceCategoryProxyEnv)
	g := NewGuard(mustCfg(t, ActionRedact))
	want, err := g.Evaluate(t.Context(), &inline, sdk.Meta{}, servicesWith(m))
	require.NoError(t, err)
	require.Equal(t, sdk.OutcomeRedacted, want.Outcome)
	got, err := g.Evaluate(t.Context(), &spilled, sdk.Meta{}, servicesWith(m))
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, inline, spilled)
}

func guardBlobCall(text string, blob *aipapi.ContentBlob) aipapi.Call {
	return aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
		{Kind: aipapi.ContentPartText, Text: "prefix"},
		{Kind: aipapi.ContentPartText, Text: text, TextBlob: blob},
	}}}}
}

type unreadableGuardBlob struct{ opens int }

func (*unreadableGuardBlob) Len() int64       { return int64(len("fixture-label")) }
func (*unreadableGuardBlob) SHA256() [32]byte { return sha256.Sum256([]byte("fixture-label")) }
func (b *unreadableGuardBlob) Open() (io.ReadCloser, error) {
	b.opens++
	return nil, aipapi.ErrContentBlobRead
}

func TestSecretGuardScansCleanSpillsWithBoundedAllocations(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	text := strings.Repeat("ordinary fixture data\n", 200000)
	src, err := session.Store(strings.NewReader(text), int64(len(text)))
	require.NoError(t, err)
	blob, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)
	call := guardBlobCall("", blob)
	call.Items[0].Content = append(call.Items[0].Content, aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob})
	cfg := mustCfg(t, ActionBlock)
	cfg.ScanMaxBytes = 2*len(text) + len("prefix")
	g := NewGuard(cfg)
	catalog, err := engine.BuildCatalog([]engine.CatalogInput{{Value: "fixture-label", Name: "test", SourceCategory: sdk.SourceCategoryProxyEnv}}, 8)
	require.NoError(t, err)
	services := servicesWith(engine.AsMatcher(engine.NewMatcher(catalog)))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := g.Evaluate(t.Context(), &call, sdk.Meta{}, services)
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	require.Equal(t, sdk.OutcomePass, got.Outcome)
	require.Same(t, blob, call.Items[0].Content[1].TextBlob)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(3<<20), "guard copied clean spilled text into heap memory")
}

func TestBetterLeaksDiscoveryDoesNotCopyCleanSpillIntoHeap(t *testing.T) {
	const allocationLimit = 2 << 20
	text := strings.Repeat("ordinary fixture data. ", 210000)
	// Discovery borrows the contiguous slab-block view for multi-slab
	// fragments (#2701), so neither fixture materialises a fragment-sized
	// buffer; the bound is the detector's own working set.
	detector := newProvenanceBetterLeaksServices(t)
	guard := NewGuard(Config{Action: ActionBlock, ScanMaxBytes: len(text) + 1024})
	services := sdk.Services{Capability: detector}
	// See docs/operations-limits.md for the borrowed-view contract.
	ledger := spill.NewLedger()
	session := spill.NewSession(ledger, nil)
	t.Cleanup(session.Close)
	for _, tc := range []struct {
		name, body string
		kind       FragmentKind
	}{
		{"text", text, FragmentText},
		{"JSON", `{"output":"` + text + `"}`, FragmentJSON},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, err := session.Store(strings.NewReader(tc.body), int64(len(tc.body)))
			require.NoError(t, err)
			blob, err := aipapi.NewContentBlob(src)
			require.NoError(t, err)
			call := guardBlobCall("", blob)
			if tc.kind == FragmentJSON {
				call = aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{
					Kind: aipapi.ContentPartJSON, TextBlob: blob,
					Annotation: &aipapi.AnnotationPart{Type: "json_content", Data: json.RawMessage(tc.body)},
				}}}}}
			}
			beforeCall := aipapi.CloneCall(call)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			result, err := guard.Evaluate(t.Context(), &call, sdk.Meta{}, services)
			runtime.ReadMemStats(&after)
			require.NoError(t, err)
			require.Equal(t, sdk.OutcomePass, result.Outcome)
			require.Empty(t, result.Findings)
			require.Equal(t, beforeCall, call)
			require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(allocationLimit), "discovery copied the unchanged payload")
		})
	}
}

func TestBetterLeaksBorrowedSpillPreservesMultipartAndDecodedEnforcement(t *testing.T) {
	t.Parallel()
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	preceding := strings.Repeat("q", spill.Threshold+1) + " GITHUB_TOKEN=" + adapterGitHubToken
	_, err := session.Store(strings.NewReader(preceding), int64(len(preceding)))
	require.NoError(t, err)
	for _, tc := range []struct{ name, text, rule string }{
		{"multipart", strings.Repeat("x", 124950) + "\n" + adapterAWSAccessID + "\n\n" + adapterAWSSecretFixture, "aws-access-token"},
		{"decoded", strings.Repeat("x", spill.Threshold) + "\ncredential=" + base64.StdEncoding.EncodeToString([]byte(adapterGitHubToken)), "github-pat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, err := session.Store(strings.NewReader(tc.text), int64(len(tc.text)))
			require.NoError(t, err)
			blob, err := aipapi.NewContentBlob(source)
			require.NoError(t, err)
			for _, action := range []string{ActionBlock, ActionRedact} {
				guard, services := newBetterLeaksActionGuard(t, action, len(tc.text)+1024, 0)
				inline, spilled := guardBlobCall(tc.text, nil), guardBlobCall("", blob)
				want, err := guard.Evaluate(t.Context(), &inline, sdk.Meta{}, services)
				require.NoError(t, err)
				got, err := guard.Evaluate(t.Context(), &spilled, sdk.Meta{}, services)
				require.NoError(t, err)
				require.Equal(t, want, got)
				require.True(t, slices.ContainsFunc(got.Findings, func(f sdk.Finding) bool { return f.RuleID == tc.rule }), "expected discovery rule %s", tc.rule)
				part := spilled.Items[0].Content[1]
				if want.Outcome == sdk.OutcomeRedacted {
					require.Equal(t, inline.Items[0].Content[1], part)
				} else {
					require.Same(t, blob, part.TextBlob)
				}
			}
		})
	}
}
