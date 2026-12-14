package tiktoken

import (
	"crypto/sha256"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

type boundaryReadErrorSource string

func (s boundaryReadErrorSource) Len() int64       { return int64(len(s)) }
func (s boundaryReadErrorSource) SHA256() [32]byte { return sha256.Sum256([]byte(s)) }
func (s boundaryReadErrorSource) Open() (io.ReadCloser, error) {
	return io.NopCloser(&boundaryReadError{Reader: strings.NewReader(string(s))}), nil
}

type boundaryReadError struct {
	*strings.Reader
	failed bool
}

func (r *boundaryReadError) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if !r.failed {
		r.failed = true
		return n, errors.New("fixture read error")
	}
	return n, err
}

func TestBlobReadErrorAtWindowBoundary(t *testing.T) {
	counter, err := NewCounter(Config{})
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		size int
	}{
		{"declared end", len("sample text")},
		{"interior window", countWindow + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := strings.Repeat("sample text ", tc.size/12+1)[:tc.size]
			blob, err := aipapi.NewContentBlob(boundaryReadErrorSource(text))
			require.NoError(t, err)
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "earlier text"}, {Kind: aipapi.ContentPartText, TextBlob: blob}}}}}
			require.NoError(t, call.Validate())
			got, err := counter.CountCall(t.Context(), app.CountCallInput{Model: encodingCL100KBase, Call: call})
			require.ErrorIs(t, err, app.ErrLocalUnavailable)
			require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
			require.Zero(t, got)
		})
	}
}

func TestBlobCountMatchesInlineAcrossChunks(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	text := strings.Repeat("sample WORD 123!\nUnicode café 字 sample another word. ", 2500)
	source, err := session.Store(strings.NewReader(text), int64(len(text)))
	require.NoError(t, err)
	blob, err := aipapi.NewContentBlob(source)
	require.NoError(t, err)
	inline := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}}}
	spilled := aipapi.CloneCall(inline)
	spilled.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
	counter, err := NewCounter(Config{})
	require.NoError(t, err)
	for _, model := range []string{encodingCL100KBase, encodingO200KBase} {
		t.Run(model, func(t *testing.T) {
			want, err := counter.CountCall(t.Context(), app.CountCallInput{Model: model, Call: inline})
			require.NoError(t, err)
			got, err := counter.CountCall(t.Context(), app.CountCallInput{Model: model, Call: spilled})
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func TestBlobCountMatchesInlineWithoutASCIIChunkBoundary(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	counter, err := NewCounter(Config{})
	require.NoError(t, err)
	for name, text := range map[string]string{
		"unbroken Latin": strings.Repeat("sample", 2*countWindow/len("sample")+1),
		"Unicode":        strings.Repeat("字 café ", 8000),
	} {
		t.Run(name, func(t *testing.T) {
			src, err := session.Store(strings.NewReader(text), int64(len(text)))
			require.NoError(t, err)
			blob, err := aipapi.NewContentBlob(src)
			require.NoError(t, err)
			inline := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}}}
			spilled := aipapi.CloneCall(inline)
			spilled.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
			for _, model := range []string{encodingCL100KBase, encodingO200KBase} {
				t.Run(model, func(t *testing.T) {
					want, err := counter.CountCall(t.Context(), app.CountCallInput{Model: model, Call: inline})
					require.NoError(t, err)
					got, err := counter.CountCall(t.Context(), app.CountCallInput{Model: model, Call: spilled})
					require.NoError(t, err)
					require.Equal(t, want, got)
				})
			}
		})
	}
}
