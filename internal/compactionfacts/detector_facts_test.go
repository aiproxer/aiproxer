package compactionfacts_test

import (
	"crypto/sha256"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/compactionfacts"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

type detectorFactSource struct {
	text  string
	opens int
}

func (s *detectorFactSource) Len() int64       { return int64(len(s.text)) }
func (s *detectorFactSource) SHA256() [32]byte { return sha256.Sum256([]byte(s.text)) }
func (s *detectorFactSource) Open() (io.ReadCloser, error) {
	s.opens++
	return io.NopCloser(strings.NewReader(s.text)), nil
}

func boundedFactCall() aipapi.Call {
	call := aipapi.Call{Items: make([]aipapi.Item, 24)}
	for i := range call.Items {
		call.Items[i] = aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: strings.Repeat("Ordinary Unicode K history. ", i+1)}}}
	}
	call.Items[12].Content[0].Text = "CONTEXT CHECKPOINT COMPACTION"
	call.Items[14].ToolCall = &aipapi.ToolCallItem{Name: "test"}
	return call
}

func TestDetectorFactsMatchExactFacts(t *testing.T) {
	call := boundedFactCall()
	source := &detectorFactSource{text: strings.Repeat("middle blob\n", 100)}
	blob, err := aipapi.NewContentBlob(source)
	require.NoError(t, err)
	call.Items[11].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
	exact, err := compactionfacts.ReadFactsFromCall(call)
	require.NoError(t, err)
	source.opens = 0
	bounded, err := compactionfacts.ReadDetectorFactsFromCall(call)
	require.NoError(t, err)
	summary := bounded.Summary()
	require.Nil(t, summary.ItemHashes)
	wantHashes := exact.ItemHashes
	exact.ItemHashes = nil
	require.Equal(t, exact, summary)
	require.Equal(t, 1, source.opens)
	require.Equal(t, wantHashes, bounded.Hashes())
	require.Equal(t, wantHashes, bounded.Hashes())
	require.Equal(t, 1, source.opens, "completion must not reread the blob")
}

func TestDetectorFactsRejectUnreadableInterior(t *testing.T) {
	call := boundedFactCall()
	blob, err := aipapi.NewContentBlob(boundaryReadErrorSource("failed interior"))
	require.NoError(t, err)
	call.Items[12].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
	_, err = compactionfacts.ReadDetectorFactsFromCall(call)
	require.Error(t, err)
}
