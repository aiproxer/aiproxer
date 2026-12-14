package secretguard

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestScanFragmentsBatchAttributesFindingsAndOffsets(t *testing.T) {
	t.Parallel()
	scanner := newTestBetterLeaksScanner(t)
	first := strings.Repeat("a", 40) + " GITHUB_TOKEN=" + adapterGitHubToken + " tail"
	second := strings.Repeat("b", 7) + "\nsecond line GITHUB_TOKEN=" + adapterGitHubToken
	fragments := []LogicalFragment{
		{Location: "items[0].content[0]", Kind: FragmentText, Text: ""},
		{Location: "items[1].content[0]", Kind: FragmentText, Text: strings.Repeat("c", 128), privateID: "fragment[1]"},
		{Location: "items[2].content[0]", Kind: FragmentText, Text: first, privateID: "fragment[2]"},
		{Location: "items[3].content[0]", Kind: FragmentText, Text: second, privateID: "fragment[3]"},
	}

	result, err := scanner.scanFragments(context.Background(), "", fragments)
	require.NoError(t, err)
	require.Len(t, result.Findings, 2)
	for _, finding := range result.Findings {
		require.Equal(t, "github-pat", finding.RuleID)
		var wantText, wantFieldID string
		switch finding.Location {
		case "items[2].content[0]":
			wantText, wantFieldID = first, "fragment[2]"
		case "items[3].content[0]":
			wantText, wantFieldID = second, "fragment[3]"
		default:
			t.Fatalf("finding at unexpected location %q", finding.Location)
		}
		require.NotEmpty(t, finding.occurrences)
		for _, occurrence := range finding.occurrences {
			require.Equal(t, wantFieldID, occurrence.fieldID)
			require.True(t, occurrence.offsetsValid)
			require.Equal(t, adapterGitHubToken, string(occurrence.value))
			start := strings.Index(wantText, adapterGitHubToken)
			require.Equal(t, start, occurrence.start, "occurrence offset must index its own fragment")
			require.Equal(t, adapterGitHubToken, wantText[occurrence.start:occurrence.end])
		}
	}
}

func TestScanFragmentsBatchMemoizesCleanEntriesOnly(t *testing.T) {
	t.Parallel()
	scanner := newTestBetterLeaksScanner(t)
	cleanA := memoFragment("items[0].content[0]", strings.Repeat("d", 256))
	dirty := memoFragment("items[1].content[0]", "token = "+adapterGitHubToken+" end")
	cleanB := memoFragment("items[2].content[0]", strings.Repeat("e", 256))
	fragments := []LogicalFragment{cleanA, dirty, cleanB}

	first, err := scanner.scanFragments(context.Background(), "session-batch", fragments)
	require.NoError(t, err)
	require.NotEmpty(t, first.Findings)

	hitsBefore, _ := scanner.cache.stats()
	second, err := scanner.scanFragments(context.Background(), "session-batch", fragments)
	require.NoError(t, err)
	require.Len(t, second.Findings, len(first.Findings))
	hitsAfter, _ := scanner.cache.stats()
	require.EqualValues(t, 2, hitsAfter-hitsBefore, "only the two clean batched entries may be memoized")
}

func TestScanFragmentsBatchCapErrorMemoizesNothing(t *testing.T) {
	t.Parallel()
	scanner := newTestBetterLeaksScanner(t)
	scanner.maxFindings = 1
	clean := memoFragment("items[0].content[0]", strings.Repeat("f", 128))
	secretA := memoFragment("items[1].content[0]", "a token = "+adapterGitHubToken)
	secretB := memoFragment("items[2].content[0]", "b token = "+adapterGitHubToken)

	result, err := scanner.scanFragments(context.Background(), "session-cap", []LogicalFragment{clean, secretA, secretB})
	require.True(t, errors.Is(err, errBetterLeaksFindingCap), "err = %v, want finding-cap error", err)
	require.Len(t, result.Findings, 1)

	// The failed batch may not have detected every entry, so the clean
	// entry must not have been memoized: its next scan is a miss.
	hitsBefore, _ := scanner.cache.stats()
	_, err = scanner.scanFragments(context.Background(), "session-cap", []LogicalFragment{clean})
	require.NoError(t, err)
	hitsAfter, _ := scanner.cache.stats()
	require.Equal(t, hitsBefore, hitsAfter, "clean entry was memoized by a failed batch")

	// That successful scan does memoize it.
	_, err = scanner.scanFragments(context.Background(), "session-cap", []LogicalFragment{clean})
	require.NoError(t, err)
	hitsFinal, _ := scanner.cache.stats()
	require.EqualValues(t, 1, hitsFinal-hitsAfter)
}

func TestScanFragmentsBatchFlushesBeforeBlobFragment(t *testing.T) {
	t.Parallel()
	scanner := newTestBetterLeaksScanner(t)
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	blobText := strings.Repeat("x", 70<<10) + " blob token = " + adapterGitHubToken + " end"
	src, err := session.Store(strings.NewReader(blobText), int64(len(blobText)))
	require.NoError(t, err)
	blob, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)

	fragments := []LogicalFragment{
		{Location: "items[0].content[0]", Kind: FragmentText, Text: "inline token = " + adapterGitHubToken, privateID: "fragment[0]"},
		{Location: "items[1].content[0]", Kind: FragmentText, blob: blob, privateID: "fragment[1]"},
		{Location: "items[2].content[0]", Kind: FragmentText, Text: "later token = " + adapterGitHubToken, privateID: "fragment[2]"},
	}

	result, err := scanner.scanFragments(context.Background(), "", fragments)
	require.NoError(t, err)
	require.Len(t, result.Findings, 3)
	locations := make(map[string]bool, len(result.Findings))
	for _, finding := range result.Findings {
		locations[finding.Location] = true
		require.Equal(t, "github-pat", finding.RuleID)
		require.NotEmpty(t, finding.occurrences)
		require.True(t, finding.occurrences[0].offsetsValid)
	}
	require.True(t, locations["items[0].content[0]"])
	require.True(t, locations["items[1].content[0]"])
	require.True(t, locations["items[2].content[0]"])
}
