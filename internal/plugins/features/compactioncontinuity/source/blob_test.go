package source

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

func TestPrepareSpillMatchesInlineAtCanonicalCaps(t *testing.T) {
	for _, tc := range []struct {
		name       string
		text, tail string
		parts      int
	}{
		{"field bytes", strings.Repeat("sample ", aipapi.MaxPartTextBytes/7+1)[:aipapi.MaxPartTextBytes], "Decision: use the sample path.", 2},
		{"part count", "Decision: use the sample path.", "More sample text.", aipapi.MaxContentPartsPerItem},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob, err := aipapi.NewContentBlob(fixtureTextSpill(tc.text))
			require.NoError(t, err)
			tailBlob, err := aipapi.NewContentBlob(fixtureTextSpill(tc.tail))
			require.NoError(t, err)
			parts := make([]aipapi.ContentPart, tc.parts)
			for i := range parts {
				parts[i] = aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: tc.tail}
			}
			parts[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: tc.text}
			inline := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: parts}}}
			spilled := aipapi.CloneCall(inline)
			spilled.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
			spilled.Items[0].Content[1] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: tailBlob}
			require.NoError(t, inline.Validate())
			require.NoError(t, spilled.Validate())
			want, err := Prepare(t.Context(), Input{Call: inline})
			require.NoError(t, err)
			require.NotEmpty(t, want.HighWatermark.Digest)
			require.Len(t, want.NewEntries, 1)
			got, err := Prepare(t.Context(), Input{Call: spilled})
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

type fixtureTextSpill string

func (s fixtureTextSpill) Len() int64       { return int64(len(s)) }
func (s fixtureTextSpill) SHA256() [32]byte { return sha256.Sum256([]byte(s)) }
func (s fixtureTextSpill) Open() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(s))), nil
}

type unopenedSpill struct {
	length int64
	opened bool
}

func (s *unopenedSpill) Len() int64     { return s.length }
func (*unopenedSpill) SHA256() [32]byte { return [32]byte{} }
func (s *unopenedSpill) Open() (io.ReadCloser, error) {
	s.opened = true
	return nil, errors.New("fixture should not be opened")
}

func TestPrepareSpillRejectsOverCanonicalCapsBeforeOpen(t *testing.T) {
	for _, tc := range []struct {
		name  string
		size  int64
		count int
	}{
		{"field bytes", aipapi.MaxPartTextBytes + 1, 1},
		{"part count", 1, aipapi.MaxContentPartsPerItem + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &unopenedSpill{length: tc.size}
			blob, err := aipapi.NewContentBlob(src)
			require.NoError(t, err)
			parts := make([]aipapi.ContentPart, tc.count)
			for i := range parts {
				parts[i] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
			}
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: parts}}}
			require.Error(t, call.Validate())
			got, err := Prepare(t.Context(), Input{Call: call})
			require.Error(t, err)
			require.Zero(t, got)
			require.False(t, src.opened)
		})
	}
}

func TestPrepareSpillMatchesInlineWatermarkAndDelta(t *testing.T) {
	session := spill.NewSession(spill.NewLedger(), nil)
	t.Cleanup(session.Close)
	text := "Decision: use the sample path. <>&\"\r\n" + strings.Repeat("sample text ", 6000)
	src, err := session.Store(strings.NewReader(text), int64(len(text)))
	require.NoError(t, err)
	blob, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)
	inline := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}}}
	spilled := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}}}}}
	want, err := Prepare(t.Context(), Input{Call: inline})
	require.NoError(t, err)
	require.NotEmpty(t, want.HighWatermark.Digest)
	require.Len(t, want.NewEntries, 1)
	got, err := Prepare(t.Context(), Input{Call: spilled})
	require.NoError(t, err)
	require.Equal(t, want, got)

	spilled.Items = append(spilled.Items, textItem("", aipapi.RoleUser, "Decision: retain a second sample."))
	resumed, err := Prepare(t.Context(), Input{Call: spilled, Existing: want.Envelope})
	require.NoError(t, err)
	require.Len(t, resumed.Envelope.Entries, 2)
	require.Len(t, resumed.NewEntries, 1)
	require.Equal(t, 1, resumed.NewEntries[0].ItemIndex)
	session.Close()
	require.Equal(t, want.NewEntries[0].Text, got.NewEntries[0].Text)
	got, err = Prepare(t.Context(), Input{Call: spilled})
	require.ErrorIs(t, err, aipapi.ErrContentBlobRead)
	require.Empty(t, got.HighWatermark.Digest)
}

func TestPreparePreservesDecisionBesideOpaqueInlineReasoning(t *testing.T) {
	reasoning := aipapi.Item{Kind: aipapi.ItemKindReasoning, Reasoning: &aipapi.ReasoningItem{Reasoning: &aipapi.ReasoningPart{
		Dialect: aipapi.ReasoningDialect("fixture"), Text: "prior reasoning", EncryptedContent: []byte("opaque"),
	}}}
	user := aipapi.Item{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "We decided to retain the original behavior."}}}
	call := aipapi.Call{Items: []aipapi.Item{reasoning, user}}
	require.NoError(t, call.Validate())
	got, err := Prepare(t.Context(), Input{Call: call})
	require.NoError(t, err)
	require.Len(t, got.NewEntries, 1)
	require.Equal(t, EntryUserDecision, got.NewEntries[0].Kind)
	require.Equal(t, user.Content[0].Text, got.NewEntries[0].Text)
	encoded, err := json.Marshal(user)
	require.NoError(t, err)
	sum := sha256.Sum256(fmt.Appendf(nil, "00000000:%08x:%s", len(encoded), encoded))
	require.Equal(t, fmt.Sprintf("%x", sum), got.HighWatermark.Digest)
}

func TestPrepareSpilledAttachmentHasBoundedAllocations(t *testing.T) {
	fileData := strings.Repeat("ABCD", 1<<20)
	file := aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: "file_fixture", FileData: fileData}
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{
		{Kind: aipapi.ContentPartText, Text: "Decision: retain the attachment."}, file,
	}}}}
	want, err := Prepare(t.Context(), Input{Call: call})
	require.NoError(t, err)
	blob, err := aipapi.NewContentBlob(fixtureTextSpill(fileData))
	require.NoError(t, err)
	call.Items[0].Content[1].FileData, call.Items[0].Content[1].FileDataBlob = "", blob
	require.NoError(t, call.Validate())
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := Prepare(t.Context(), Input{Call: call})
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(2<<20), "attachment was copied into heap memory")
}

func TestPrepareSpilledMessageBoundsExtractionAndClassifiesItsTail(t *testing.T) {
	text := strings.Repeat("ordinary material ", 400000) + "\n\n\nwe decided to change the approach"
	call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: text}}}}}
	want, err := Prepare(t.Context(), Input{Call: call})
	require.NoError(t, err)
	require.Len(t, want.NewEntries, 1)
	require.Equal(t, EntryUserDecision, want.NewEntries[0].Kind)
	blob, err := aipapi.NewContentBlob(fixtureTextSpill(text))
	require.NoError(t, err)
	call.Items[0].Content[0] = aipapi.ContentPart{Kind: aipapi.ContentPartText, TextBlob: blob}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := Prepare(t.Context(), Input{Call: call})
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(3<<20), "delta extraction copied the full message")
}
