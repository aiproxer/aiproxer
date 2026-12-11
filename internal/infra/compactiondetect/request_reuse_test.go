package compactiondetect

import (
	"crypto/sha256"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

type countedFactsBlob struct {
	text  string
	opens int
}

func (s *countedFactsBlob) Len() int64       { return int64(len(s.text)) }
func (s *countedFactsBlob) SHA256() [32]byte { return sha256.Sum256([]byte(s.text)) }
func (s *countedFactsBlob) Open() (io.ReadCloser, error) {
	s.opens++
	return io.NopCloser(strings.NewReader(s.text)), nil
}

func TestRequestPreviewReuse(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mutate     func(*aipapi.Call)
		wantOpens  int
		wantEvents int
	}{
		{"unchanged", func(*aipapi.Call) {}, 1, 0},
		{"operation change", func(c *aipapi.Call) { c.Invocation.Operation = aipapi.OperationContextCompaction }, 2, 1},
		{"tool count change", func(c *aipapi.Call) { c.Tools = append(c.Tools, aipapi.ToolDef{}) }, 2, 0},
		{"in-place text edit", func(c *aipapi.Call) { c.Items[1].Content[0].Text = "CONTEXT CHECKPOINT COMPACTION" }, 2, 1},
		{"appended item", func(c *aipapi.Call) {
			c.Items = append(c.Items, aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "CONTEXT CHECKPOINT COMPACTION"}}})
		}, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &countedFactsBlob{text: "ordinary history"}
			blob, err := aipapi.NewContentBlob(src)
			require.NoError(t, err)
			call := aipapi.Call{Items: []aipapi.Item{
				{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}},
				{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "ordinary turn"}}},
			}}
			cfg := Config{Now: func() time.Time { return time.Unix(1000, 0) }}
			d := New(cfg)
			baseline := New(cfg)
			meta := reqMeta("preview-reuse")
			preview, open := d.PreviewRequestWithReuse(meta, call)
			require.NotNil(t, open)
			tc.mutate(&call)
			events := open(meta, call)
			require.Equal(t, tc.wantOpens, src.opens)
			require.Len(t, events, tc.wantEvents)
			require.Equal(t, baseline.RequestOpened(meta, call), events)
			if tc.wantOpens == 1 {
				require.Equal(t, New(cfg).PreviewRequest(meta, call), preview)
			}
		})
	}
}

func TestRequestPreviewReuseRequiresSameBlobHandle(t *testing.T) {
	src := &countedFactsBlob{text: "ordinary history"}
	a, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)
	b, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: a}}}}}
	d := New(Config{})
	meta := reqMeta("distinct-blob")
	_, open := d.PreviewRequestWithReuse(meta, call)
	require.NotNil(t, open)
	call.Items[0].Content[0].TextBlob = b
	require.Empty(t, open(meta, call))
	require.Equal(t, 2, src.opens)
}
