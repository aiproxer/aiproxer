package conversationprojection_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// memoBlobSource is a counting BlobSource. With proof enabled its reader
// carries a verified digest proof like spill storage, so blobread.Digest can
// prove the extent without reading bytes; the cold identity path still
// streams the payload. With proof disabled (or digest lying) Digest must
// read the actual bytes.
type memoBlobSource struct {
	text      string
	lieDigest bool
	proof     bool
	bytesRead atomic.Int64
	opens     atomic.Int64
}

func newMemoBlobSource(text string, proof bool) *memoBlobSource {
	return &memoBlobSource{text: text, proof: proof}
}

func (s *memoBlobSource) Len() int64 { return int64(len(s.text)) }

func (s *memoBlobSource) SHA256() [32]byte {
	if s.lieDigest {
		return [32]byte{}
	}
	return sha256.Sum256([]byte(s.text))
}

func (s *memoBlobSource) Open() (io.ReadCloser, error) {
	s.opens.Add(1)
	return &memoBlobReader{src: s, r: strings.NewReader(s.text)}, nil
}

type memoBlobReader struct {
	src *memoBlobSource
	r   io.Reader
}

func (r *memoBlobReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.src.bytesRead.Add(int64(n))
	return n, err
}

func (r *memoBlobReader) Close() error { return nil }

func (r *memoBlobReader) VerifiedDigestProof() (any, error) {
	if !r.src.proof {
		return nil, nil
	}
	// The proof always carries the honest digest of the stored bytes, even
	// when the source's declared SHA256 lies; Digest rejects proof/declared
	// mismatches.
	return blobread.VerifiedDigestProof(r, r.src.Len(), sha256.Sum256([]byte(r.src.text))), nil
}

func (r *memoBlobReader) IsBackingReader(reader io.ReadCloser) bool {
	return reader == r
}

func memoBlobCall(t *testing.T, itemAuth bool, src *memoBlobSource) aipapi.Call {
	t.Helper()
	blob, err := aipapi.NewContentBlob(src)
	require.NoError(t, err)
	if itemAuth {
		return aipapi.Call{Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob}},
		}}}
	}
	return aipapi.Call{Messages: []aipapi.Message{{
		Role:  aipapi.RoleUser,
		Parts: []aipapi.Part{{Kind: aipapi.PartText, TextBlob: blob}},
	}}}
}

// identityMemoStore is a minimal real prefixreuse store whose probe/confirm
// always prove the same scope, mirroring the store fixture pattern.
type identityMemoStore struct {
	s        *prefixreuse.Store
	scope    prefixreuse.Scope
	deadline time.Time
}

func newIdentityMemoStore(t *testing.T) *identityMemoStore {
	t.Helper()
	budget, err := prefixreuse.NewBudget(1<<20, 8)
	require.NoError(t, err)
	f := &identityMemoStore{
		scope:    prefixreuse.Scope{Key: "owner/session/route", ALegID: "leg"},
		deadline: time.Now().Add(time.Hour),
	}
	probe := func(_ context.Context, in prefixreuse.ProbeInput) (prefixreuse.ScopeProof, bool) {
		return prefixreuse.ScopeProof{Request: in.Request, Generation: 1, Scope: f.scope, Deadline: f.deadline}, true
	}
	confirm := func(_ context.Context, b prefixreuse.CandidateBinding) (prefixreuse.TurnReceipt, bool) {
		return prefixreuse.TurnReceipt{Binding: b, Scope: f.scope, Deadline: f.deadline}, true
	}
	alive := func(context.Context, prefixreuse.Scope) bool { return true }
	f.s, err = prefixreuse.NewStore(budget, prefixreuse.Config{
		Generation: 1, Bytes: 1 << 20, Entries: 8, IdleTTL: time.Minute,
	}, probe, confirm, alive)
	require.NoError(t, err)
	require.True(t, f.s.Start(t.Context()))
	t.Cleanup(f.s.Close)
	return f
}

func memoRequestID(n uint64) prefixreuse.RequestID {
	var id prefixreuse.RequestID
	binary.LittleEndian.PutUint64(id[:], n)
	return id
}

func (f *identityMemoStore) stageAndPublish(t *testing.T, req uint64, items []prefixreuse.DerivedItem) {
	t.Helper()
	cand, ok := f.s.StageDerived(t.Context(), prefixreuse.ProbeInput{Request: memoRequestID(req)}, items)
	require.True(t, ok, "derived staging refused")
	t.Cleanup(cand.Discard)
	require.True(t, f.s.Publish(t.Context(), cand), "derived publication refused")
}

func (f *identityMemoStore) memo(t *testing.T, req uint64) *prefixreuse.RequestMemo {
	t.Helper()
	lease, ok := f.s.Acquire(t.Context(), prefixreuse.ProbeInput{Request: memoRequestID(req)})
	require.True(t, ok, "lease refused")
	t.Cleanup(lease.Release)
	memo, ok := lease.RequestMemo(t.Context(), prefixreuse.ProbeInput{Request: memoRequestID(req)})
	require.True(t, ok, "memo refused")
	t.Cleanup(memo.Close)
	return memo
}

// collectTurn1 runs one collecting memoized projection, stages its derived
// atom items, and publishes them as a successful turn.
func collectTurn1(t *testing.T, f *identityMemoStore, call aipapi.Call, snap conversationprojection.Snapshot) {
	t.Helper()
	im := conversationprojection.NewIdentityMemo(t.Context(), nil, true)
	_, _, err := conversationprojection.ProjectWithMemo(im, call, snap)
	require.NoError(t, err)
	items := im.DerivedItems()
	require.NotEmpty(t, items)
	f.stageAndPublish(t, 1, storedDerivedItems(items))
}

// storedDerivedItems converts collected projection items to leaf-1 store items.
func storedDerivedItems(items []conversationprojection.DerivedAtomItem) []prefixreuse.DerivedItem {
	out := make([]prefixreuse.DerivedItem, len(items))
	for i, item := range items {
		out[i].Format = conversationprojection.AtomMemoFormat
		out[i].Exact = item.Frame
		if item.HasAtom {
			out[i].Values = prefixreuse.ItemValues{
				Atom: prefixreuse.AtomValue{Identity: []byte(string(item.Identity))}, HasAtom: true,
			}
		}
	}
	return out
}

// memoLookupAdapter binds a real leaf-1 memo to the projection lookup.
type memoLookupAdapter struct{ memo *prefixreuse.RequestMemo }

func (a memoLookupAdapter) AtomIdentity(ctx context.Context, index int, frame []byte) ([]byte, bool) {
	vals, ok := a.memo.ValuesFor(ctx, prefixreuse.CurrentItemView{
		Index: index, Format: conversationprojection.AtomMemoFormat, Exact: frame,
	})
	if !ok || !vals.HasAtom {
		return nil, false
	}
	return vals.Atom.Identity, true
}

func newMemoFor(t *testing.T, f *identityMemoStore, req uint64, collect bool) *conversationprojection.IdentityMemo {
	t.Helper()
	return conversationprojection.NewIdentityMemo(t.Context(), memoLookupAdapter{memo: f.memo(t, req)}, collect)
}

func TestIdentityMemo_BlobBackedSecondTurnAvoidsRead(t *testing.T) {
	for _, itemAuth := range []bool{false, true} {
		name := "legacy"
		if itemAuth {
			name = "items"
		}
		t.Run(name, func(t *testing.T) {
			text := strings.Repeat("blob-", 200)
			snap := conversationprojection.Snapshot{
				StateRevision: 1,
				NeverBackend:  []conversationprojection.Tag{unrelatedNeverBackendTag()},
			}
			f := newIdentityMemoStore(t)

			src1 := newMemoBlobSource(text, true)
			collectTurn1(t, f, memoBlobCall(t, itemAuth, src1), snap)
			require.Greater(t, src1.bytesRead.Load(), int64(0), "turn 1 must stream the blob through the cold path")

			src2 := newMemoBlobSource(text, true)
			im2 := newMemoFor(t, f, 2, false)
			got, gotEv, err := conversationprojection.ProjectWithMemo(im2, memoBlobCall(t, itemAuth, src2), snap)
			require.NoError(t, err)
			memoBytes := src2.bytesRead.Load()

			want, wantEv, wantErr := conversationprojection.Project(memoBlobCall(t, itemAuth, src2), snap)
			require.NoError(t, wantErr)
			require.Equal(t, want, got)
			require.Equal(t, wantEv, gotEv)
			require.Zero(t, memoBytes, "turn 2 memo hit must not read blob bytes (verified proof only)")
		})
	}
}

func TestIdentityMemo_NonMessageItemAlignment(t *testing.T) {
	text := strings.Repeat("aligned-", 50)
	src1 := newMemoBlobSource(text, true)
	blob1, err := aipapi.NewContentBlob(src1)
	require.NoError(t, err)
	call1 := aipapi.Call{Items: []aipapi.Item{
		{
			Kind: aipapi.ItemKindToolCall, ID: "t1", Status: aipapi.ItemStatusCompleted,
			ToolCall: &aipapi.ToolCallItem{CallID: "t1", Name: "f", Arguments: "{}"},
		},
		{
			Kind: aipapi.ItemKindMessage, ID: "m1", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, TextBlob: blob1}},
		},
	}}
	snap := conversationprojection.Snapshot{NeverBackend: []conversationprojection.Tag{unrelatedNeverBackendTag()}}
	f := newIdentityMemoStore(t)
	im := conversationprojection.NewIdentityMemo(t.Context(), nil, true)
	_, _, err = conversationprojection.ProjectWithMemo(im, call1, snap)
	require.NoError(t, err)
	items := im.DerivedItems()
	require.Len(t, items, 2, "one derived slot per trajectory element keeps alignment")
	require.False(t, items[0].HasAtom)
	require.True(t, items[1].HasAtom)
	f.stageAndPublish(t, 1, storedDerivedItems(items))

	src2 := newMemoBlobSource(text, true)
	blob2, err := aipapi.NewContentBlob(src2)
	require.NoError(t, err)
	call2 := call1
	call2.Items = append([]aipapi.Item{}, call1.Items...)
	call2.Items[1].Content[0].TextBlob = blob2
	im2 := newMemoFor(t, f, 2, false)
	got, _, err := conversationprojection.ProjectWithMemo(im2, call2, snap)
	require.NoError(t, err)
	require.Zero(t, src2.bytesRead.Load())
	want, _, wantErr := conversationprojection.Project(call2, snap)
	require.NoError(t, wantErr)
	require.Equal(t, want, got)
}

func memoScenarioRun(t *testing.T, turn1, turn2 aipapi.Call, snap func(aipapi.Call) conversationprojection.Snapshot) {
	t.Helper()
	f := newIdentityMemoStore(t)
	// Collection always runs the identity-consuming path so turn-1 staging
	// captures identities even when the turn-2 scenario snap is empty.
	collectTurn1(t, f, turn1, hashedSnap(turn1))
	s := snap(turn2)
	im2 := newMemoFor(t, f, 2, false)
	got, gotEv, gotErr := conversationprojection.ProjectWithMemo(im2, turn2, s)
	want, wantEv, wantErr := conversationprojection.Project(turn2, s)
	require.Equal(t, errString(wantErr), errString(gotErr))
	require.Equal(t, want, got)
	require.Equal(t, wantEv, gotEv)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func hashedSnap(call aipapi.Call) conversationprojection.Snapshot {
	return conversationprojection.Snapshot{
		StateRevision: 1,
		NeverBackend:  []conversationprojection.Tag{unrelatedNeverBackendTag()},
	}
}

func TestIdentityMemo_EquivalenceAcrossTurns(t *testing.T) {
	t.Run("appended legacy", func(t *testing.T) {
		turn1 := aipapi.Call{Messages: []aipapi.Message{textMessage(aipapi.RoleUser, "alpha")}}
		turn2 := aipapi.Call{Messages: []aipapi.Message{
			textMessage(aipapi.RoleUser, "alpha"),
			textMessage(aipapi.RoleAssistant, "bravo"),
		}}
		memoScenarioRun(t, turn1, turn2, hashedSnap)
	})
	t.Run("edited legacy", func(t *testing.T) {
		turn1 := aipapi.Call{Messages: []aipapi.Message{textMessage(aipapi.RoleUser, "alpha")}}
		turn2 := aipapi.Call{Messages: []aipapi.Message{textMessage(aipapi.RoleUser, "ALPHA")}}
		memoScenarioRun(t, turn1, turn2, hashedSnap)
	})
	t.Run("reordered items with exclusion tag", func(t *testing.T) {
		a := textItem(aipapi.RoleUser, "a", "alpha")
		b := textItem(aipapi.RoleUser, "b", "bravo")
		bID := mustIdentityForItem(t, b)
		turn1 := aipapi.Call{Items: []aipapi.Item{a, b}}
		turn2 := aipapi.Call{Items: []aipapi.Item{b, a}}
		memoScenarioRun(t, turn1, turn2, func(aipapi.Call) conversationprojection.Snapshot {
			return conversationprojection.Snapshot{StateRevision: 1, NeverBackend: []conversationprojection.Tag{{Identity: bID}}}
		})
	})
	t.Run("steering stable and after-anchor overlays", func(t *testing.T) {
		anchorMsg := textMessage(aipapi.RoleUser, "anchor")
		anchorID := mustIdentityForMsg(t, anchorMsg)
		turn1 := aipapi.Call{Messages: []aipapi.Message{anchorMsg, textMessage(aipapi.RoleAssistant, "reply")}}
		turn2 := aipapi.Call{Messages: []aipapi.Message{anchorMsg, textMessage(aipapi.RoleAssistant, "reply")}}
		memoScenarioRun(t, turn1, turn2, func(aipapi.Call) conversationprojection.Snapshot {
			return conversationprojection.Snapshot{
				StateRevision: 7,
				NeverBackend:  []conversationprojection.Tag{unrelatedNeverBackendTag()},
				Steering: []conversationprojection.Overlay{
					{
						OverlayID: "stable", Revision: 3, SlotOrdinal: 1, Active: true,
						Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleSystem, Text: "stable overlay"},
						Placement:           conversationprojection.Placement{Kind: conversationprojection.PlacementStablePrefix},
						AnchorMissingPolicy: conversationprojection.AnchorFailClosed,
					},
					{
						OverlayID: "after", Revision: 4, SlotOrdinal: 2, Active: true,
						Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleDeveloper, Text: "after overlay"},
						Placement:           conversationprojection.Placement{Kind: conversationprojection.PlacementAfterMessage, Anchor: &conversationprojection.MessageAnchor{Identity: anchorID, Occurrence: 1}},
						AnchorMissingPolicy: conversationprojection.AnchorFailClosed,
					},
				},
			}
		})
	})
	t.Run("blob-backed edited with lying declared digest", func(t *testing.T) {
		src1 := newMemoBlobSource("first-blob-text", false)
		src1.lieDigest = true
		turn1 := memoBlobCall(t, false, src1)
		src2 := newMemoBlobSource("second-blob-text!", false)
		src2.lieDigest = true
		turn2 := memoBlobCall(t, false, src2)
		newID := mustIdentityForMsg(t, turn2.Messages[0])
		memoScenarioRun(t, turn1, turn2, func(aipapi.Call) conversationprojection.Snapshot {
			return conversationprojection.Snapshot{StateRevision: 1, NeverBackend: []conversationprojection.Tag{{Identity: newID}}}
		})
	})
	t.Run("empty view", func(t *testing.T) {
		turn1 := aipapi.Call{Messages: []aipapi.Message{textMessage(aipapi.RoleUser, "alpha")}}
		turn2 := aipapi.Call{Messages: []aipapi.Message{textMessage(aipapi.RoleUser, "alpha")}}
		memoScenarioRun(t, turn1, turn2, func(aipapi.Call) conversationprojection.Snapshot {
			return conversationprojection.Snapshot{}
		})
	})
	t.Run("invalid message errors match cold", func(t *testing.T) {
		turn1 := aipapi.Call{Messages: []aipapi.Message{textMessage(aipapi.RoleUser, "alpha")}}
		turn2 := aipapi.Call{Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{{Kind: aipapi.PartText, Text: ""}}}}}
		memoScenarioRun(t, turn1, turn2, hashedSnap)
	})
}

func TestIdentityMemo_EmptyViewNeverConsultsMemo(t *testing.T) {
	// Stage a valid-format but wrong identity for the exact frame. On the
	// identity-consuming path the memo hit surfaces it (lookup is wired);
	// on the empty view it must be invisible (no lookup, no hashing).
	msg := textMessage(aipapi.RoleUser, "alpha")
	atom, err := conversationprojection.AtomOfMessage(msg)
	require.NoError(t, err)
	frame, err := conversationprojection.AtomExactFrame(atom)
	require.NoError(t, err)
	realID, err := conversationprojection.HashAtom(atom)
	require.NoError(t, err)
	bogus := sha256.Sum256([]byte("bogus-identity"))
	bogusID := conversationprojection.MessageIdentity("v1:" + hexEncode(bogus))
	require.NoError(t, bogusID.Validate())
	require.NotEqual(t, realID, bogusID)

	f := newIdentityMemoStore(t)
	f.stageAndPublish(t, 1, []prefixreuse.DerivedItem{{
		Format: conversationprojection.AtomMemoFormat,
		Exact:  frame,
		Values: prefixreuse.ItemValues{
			Atom: prefixreuse.AtomValue{Identity: []byte(string(bogusID))}, HasAtom: true,
		},
	}})

	call := aipapi.Call{Messages: []aipapi.Message{msg, textMessage(aipapi.RoleUser, "keep")}}
	emptySnap := conversationprojection.Snapshot{}
	imEmpty := newMemoFor(t, f, 2, false)
	gotEmpty, _, err := conversationprojection.ProjectWithMemo(imEmpty, call, emptySnap)
	require.NoError(t, err)
	wantEmpty, _, wantErr := conversationprojection.Project(call, emptySnap)
	require.NoError(t, wantErr)
	require.Equal(t, wantEmpty, gotEmpty, "empty view must not consult the memo")

	// Hashed path: tag carries the real identity. Cold excludes the message;
	// the bogus memo hit does not match the tag, proving the lookup ran.
	tagSnap := conversationprojection.Snapshot{NeverBackend: []conversationprojection.Tag{{Identity: realID}}}
	imHashed := newMemoFor(t, f, 3, false)
	gotHashed, _, err := conversationprojection.ProjectWithMemo(imHashed, call, tagSnap)
	require.NoError(t, err)
	wantHashed, _, wantErr := conversationprojection.Project(call, tagSnap)
	require.NoError(t, wantErr)
	require.Len(t, wantHashed.Messages, 1, "cold path excludes the tagged message")
	require.Len(t, gotHashed.Messages, 2, "memo hit identity must surface on the hashed path")
}

func hexEncode(sum [32]byte) string {
	const digits = "0123456789abcdef"
	var sb strings.Builder
	for _, b := range sum {
		sb.WriteByte(digits[b>>4])
		sb.WriteByte(digits[b&0xf])
	}
	return sb.String()
}

func TestIdentityMemo_ReassertMatchesCold(t *testing.T) {
	anchorMsg := textMessage(aipapi.RoleUser, "anchor")
	snap := conversationprojection.Snapshot{
		StateRevision: 3,
		NeverBackend:  []conversationprojection.Tag{unrelatedNeverBackendTag()},
		Steering: []conversationprojection.Overlay{{
			OverlayID: "stable", Revision: 1, SlotOrdinal: 1, Active: true,
			Message:             conversationprojection.OverlayMessage{Role: aipapi.RoleSystem, Text: "overlay text"},
			Placement:           conversationprojection.Placement{Kind: conversationprojection.PlacementStablePrefix},
			AnchorMissingPolicy: conversationprojection.AnchorFailClosed,
		}},
	}
	f := newIdentityMemoStore(t)
	call1 := aipapi.Call{Messages: []aipapi.Message{anchorMsg, textMessage(aipapi.RoleAssistant, "reply")}}
	im1 := conversationprojection.NewIdentityMemo(t.Context(), nil, true)
	projected, ev, err := conversationprojection.ProjectWithMemo(im1, call1, snap)
	require.NoError(t, err)
	f.stageAndPublish(t, 1, storedDerivedItems(im1.DerivedItems()))

	baseline, err := conversationprojection.FilterNeverBackend(call1, snap)
	require.NoError(t, err)

	im2 := newMemoFor(t, f, 2, false)
	got, gotEv, err := conversationprojection.ReassertWithMemo(im2, projected, snap, ev.Provenance, baseline)
	require.NoError(t, err)
	want, wantEv, wantErr := conversationprojection.Reassert(projected, snap, ev.Provenance, baseline)
	require.NoError(t, wantErr)
	require.Equal(t, want, got)
	require.Equal(t, wantEv, gotEv)
}

func TestAtomExactFrame_Distinctions(t *testing.T) {
	inline := textMessage(aipapi.RoleUser, "same")
	inlineAtom, err := conversationprojection.AtomOfMessage(inline)
	require.NoError(t, err)
	inlineFrame, err := conversationprojection.AtomExactFrame(inlineAtom)
	require.NoError(t, err)

	src := newMemoBlobSource("same", true)
	blobCall := memoBlobCall(t, false, src)
	blobAtom, err := conversationprojection.AtomOfMessage(blobCall.Messages[0])
	require.NoError(t, err)
	blobFrame, err := conversationprojection.AtomExactFrame(blobAtom)
	require.NoError(t, err)
	require.NotEqual(t, inlineFrame, blobFrame, "blob-backed and inline atoms must frame differently")

	otherSrc := newMemoBlobSource("diff", false)
	otherSrc.lieDigest = true
	otherAtom, err := conversationprojection.AtomOfMessage(memoBlobCall(t, false, otherSrc).Messages[0])
	require.NoError(t, err)
	otherFrame, err := conversationprojection.AtomExactFrame(otherAtom)
	require.NoError(t, err)
	lieSrc := newMemoBlobSource("same", false)
	lieSrc.lieDigest = true
	lieAtom, err := conversationprojection.AtomOfMessage(memoBlobCall(t, false, lieSrc).Messages[0])
	require.NoError(t, err)
	lieFrame, err := conversationprojection.AtomExactFrame(lieAtom)
	require.NoError(t, err)
	require.NotEqual(t, lieFrame, otherFrame, "lying declared digests must not collapse distinct blob bytes")

	crlfAtom, err := conversationprojection.AtomOfMessage(textMessage(aipapi.RoleUser, "a\r\nb"))
	require.NoError(t, err)
	lfAtom, err := conversationprojection.AtomOfMessage(textMessage(aipapi.RoleUser, "a\nb"))
	require.NoError(t, err)
	crlfFrame, err := conversationprojection.AtomExactFrame(crlfAtom)
	require.NoError(t, err)
	lfFrame, err := conversationprojection.AtomExactFrame(lfAtom)
	require.NoError(t, err)
	require.Equal(t, crlfFrame, lfFrame, "line-ending normalization is part of the atom")

	roleAtom, err := conversationprojection.AtomOfMessage(textMessage(aipapi.RoleAssistant, "same"))
	require.NoError(t, err)
	roleFrame, err := conversationprojection.AtomExactFrame(roleAtom)
	require.NoError(t, err)
	require.NotEqual(t, inlineFrame, roleFrame)
}
