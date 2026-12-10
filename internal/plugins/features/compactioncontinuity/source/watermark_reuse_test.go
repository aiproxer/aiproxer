package source

import (
	"crypto/sha256"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

type countedWatermarkBlob struct {
	fixtureTextSpill
	opens int
}

func (s *countedWatermarkBlob) Open() (io.ReadCloser, error) {
	s.opens++
	return s.fixtureTextSpill.Open()
}

func TestPrepareVerifiesPrefixOnlyOnce(t *testing.T) {
	src := &countedWatermarkBlob{fixtureTextSpill: fixtureTextSpill(strings.Repeat("history ", 10000))}
	blob, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)
	call := prepareCall(textItem("user", aipapi.RoleUser, "Decision: retain the fixture."), aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleAssistant, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartFileRef, FileDataBlob: blob}}})
	first, err := Prepare(t.Context(), Input{Call: call})
	require.NoError(t, err)
	src.opens = 0
	call.Items = append(call.Items, textItem("new", aipapi.RoleUser, "Decision: add another fixture."))
	got, err := Prepare(t.Context(), Input{Call: call, Existing: first.Envelope})
	require.NoError(t, err)
	require.Equal(t, 2, src.opens, "large prefix item should only be framed and hashed once")
	require.Len(t, got.NewEntries, 1)
	want, err := Prepare(t.Context(), Input{Call: call})
	require.NoError(t, err)
	require.Equal(t, want.HighWatermark, got.HighWatermark)
}

func TestPrepareWatermarkIncludesCallbackMutation(t *testing.T) {
	call := prepareCall(textItem("first", aipapi.RoleUser, "Decision: first fixture."))
	first, err := Prepare(t.Context(), Input{Call: call})
	require.NoError(t, err)
	// Both items share the mutable Content slice. A suffix callback can change
	// the already verified prefix, too.
	call.Items = append(call.Items, call.Items[0])
	call.Items[1].ID = "second"
	got, err := Prepare(t.Context(), Input{Call: call, Existing: first.Envelope, Recognizer: CarrierRecognizerFunc(func(item aipapi.Item) (StructuredCarrier, bool) {
		item.Content[0].Text = "Decision: changed fixture."
		return StructuredCarrier{}, false
	})})
	require.NoError(t, err)
	want, err := Prepare(t.Context(), Input{Call: call})
	require.NoError(t, err)
	require.Equal(t, want.HighWatermark, got.HighWatermark)
	require.NotEqual(t, first.HighWatermark.Digest, got.HighWatermark.Digest)
}

func TestDigestItemsPreservesFraming(t *testing.T) {
	items := []aipapi.Item{textItem("small", aipapi.RoleUser, "<>&\r\n\""), textItem("large", aipapi.RoleAssistant, strings.Repeat("<>&\n", 20000))}
	h := sha256.New()
	for _, item := range items {
		size, err := canonicaljson.WriteItemJSON(io.Discard, item)
		require.NoError(t, err)
		_, err = fmt.Fprintf(h, "%08x:", size)
		require.NoError(t, err)
		_, err = canonicaljson.WriteItemJSON(h, item)
		require.NoError(t, err)
	}
	got, err := digestItems(items)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%x", h.Sum(nil)), got)
}
