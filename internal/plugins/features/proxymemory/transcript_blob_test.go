package proxymemory

import (
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestRenderHistoryOwnsSpillTextAfterSessionCloses(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	text := strings.Repeat("sample text ", 6000)
	src, err := session.Store(strings.NewReader(text), int64(len(text)))
	require.NoError(t, err)
	blob, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)
	inline := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}}}
	spilled := aipapi.CloneCall(inline)
	spilled.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
	got := RenderHistory(&spilled)
	session.Close()
	require.True(t, len(got) == 1 && got[0].Text == text, "capture must own the complete budgeted text")
	require.Equal(t, RenderHistory(&inline), got)

	refused, err := renderHistory(&spilled, len(text)-1)
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.Empty(t, refused.entries)
}

func TestSpillHistoryUsesConfiguredTranscriptTruncation(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	older := strings.Repeat("earlier work ", 32000)
	newer := strings.Repeat("newer work ", 6000)
	inline := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: older}}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: newer}}},
		{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "latest decision"}}},
	}}
	spilled := aipapi.CloneCall(inline)
	for i, text := range []string{older, newer} {
		src, err := session.Store(strings.NewReader(text), int64(len(text)))
		require.NoError(t, err)
		blob, err := aipapi.NewContentBlob(src)
		require.NoError(t, err)
		spilled.Items[i].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
	}
	for _, budget := range []int{200 << 10, defaultMaxTranscriptBytes} {
		want, truncated, err := EncodeTranscript(RenderHistory(&inline), budget)
		require.NoError(t, err)
		captured, err := renderHistory(&spilled, budget)
		require.NoError(t, err)
		got, spillTruncated, err := encodeTranscript(captured.entries, budget, len(captured.entries))
		require.NoError(t, err)
		require.True(t, got == want, "transcript differed under budget %d", budget)
		require.Equal(t, truncated, spillTruncated || captured.truncated)
		require.Contains(t, got, "latest decision")
	}
}

func TestSpilledNewestEntryKeepsOnlyTheConfiguredCaptureBudget(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	text := strings.Repeat("ordinary fixture text ", 5000)
	src, err := session.Store(strings.NewReader(text), int64(len(text)))
	require.NoError(t, err)
	blob, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)
	spilled := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}}}
	const budget = 1024
	history, err := renderHistory(&spilled, budget)
	entries := history.entries
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Less(t, len(entries[0].Text), budget, "capture retained oversized history")
	require.True(t, history.oversizedNewest)
	inline := aipapi.CloneCall(spilled)
	inline.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: text}
	want, _, err := EncodeTranscript(RenderHistory(&inline), budget)
	require.NoError(t, err)
	got, _, err := encodeTranscript(entries, budget, len(entries))
	require.NoError(t, err)
	require.Equal(t, want, got)
}
