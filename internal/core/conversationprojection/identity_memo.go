package conversationprojection

import (
	"context"
	"encoding/binary"
	"strconv"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// AtomMemoFormat is the slot format identity for v1 normalized atom
// identities staged by conversation projection. A staged slot is usable
// only under this format and an exact frame for the current atom; the
// runtime adapter binds it to the leaf-1 prefixreuse memo slot.
const AtomMemoFormat = "conversationprojection/atom/v1"

// AtomMemoLookup supplies staged atom identity bytes by exact frame. The
// runtime binds the leaf-1 RequestMemo to this interface; conversation
// projection itself stays free of the prefixreuse import so prefixreuse's
// own internal tests may keep importing this package without a cycle.
type AtomMemoLookup interface {
	// AtomIdentity returns the staged identity bytes for frame at the
	// combined-trajectory index, and whether a usable staged atom exists.
	AtomIdentity(ctx context.Context, index int, frame []byte) (identity []byte, ok bool)
}

// DerivedAtomItem is one collected atom slot: the exact frame and, when the
// identity was derivable, its v1 identity bytes.
type DerivedAtomItem struct {
	Frame    []byte
	Identity MessageIdentity
	HasAtom  bool
}

// IdentityMemo carries the request-local exact-input lookup into identity
// derivation. It supplies identity bytes only: snapshot, tag, overlay and
// reassertion decisions always evaluate the current call and snapshot fresh.
// A nil lookup (or a nil IdentityMemo) is the ordinary cold path.
type IdentityMemo struct {
	ctx     context.Context
	lookup  AtomMemoLookup
	collect bool
	items   []DerivedAtomItem
}

// NewIdentityMemo binds lookup to ctx for identity derivation. With collect,
// every derivation also records the derived item (frame plus identity) in
// trajectory order for later staging under the leaf-1 candidate contract;
// collection is a single-trajectory-pass facility and records nothing when
// derivations arrive out of order.
func NewIdentityMemo(ctx context.Context, lookup AtomMemoLookup, collect bool) *IdentityMemo {
	return &IdentityMemo{ctx: ctx, lookup: lookup, collect: collect}
}

// DerivedItems returns the items recorded during collection, one per
// trajectory element in order. Elements without a derivable identity carry
// no value, preserving alignment for later elements.
func (m *IdentityMemo) DerivedItems() []DerivedAtomItem {
	if m == nil {
		return nil
	}
	out := make([]DerivedAtomItem, len(m.items))
	copy(out, m.items)
	return out
}

func (m *IdentityMemo) lookupIdentity(index int, frame []byte) (MessageIdentity, bool) {
	if m == nil || m.lookup == nil || m.ctx == nil {
		return "", false
	}
	identity, ok := m.lookup.AtomIdentity(m.ctx, index, frame)
	if !ok {
		return "", false
	}
	id := MessageIdentity(string(identity))
	if err := id.Validate(); err != nil {
		return "", false
	}
	return id, true
}

func (m *IdentityMemo) recordHit(index int, frame []byte, id MessageIdentity) {
	if m == nil || !m.collect || index != len(m.items) {
		return
	}
	m.items = append(m.items, DerivedAtomItem{Frame: frame, Identity: id, HasAtom: true})
}

func (m *IdentityMemo) recordMiss(index int) {
	if m == nil || !m.collect || index != len(m.items) {
		return
	}
	m.items = append(m.items, DerivedAtomItem{})
}

// derive returns the identity for one normalized atom, reusing the memo
// identity only on an exact frame match and otherwise computing HashAtom
// through the existing path. Frame failures (for example unreadable blob
// extents) fall back to HashAtom so cold errors are preserved exactly.
func (m *IdentityMemo) derive(index int, atom MessageAtomV1, atomErr error) (MessageIdentity, error) {
	if atomErr != nil {
		m.recordMiss(index)
		return "", atomErr
	}
	frame, frameErr := AtomExactFrame(atom)
	if frameErr == nil {
		if id, hit := m.lookupIdentity(index, frame); hit {
			m.recordHit(index, frame, id)
			return id, nil
		}
	}
	id, err := HashAtom(atom)
	if err != nil {
		m.recordMiss(index)
		return "", err
	}
	if frameErr == nil {
		m.recordHit(index, frame, id)
	} else {
		m.recordMiss(index)
	}
	return id, nil
}

func newMemoIdentityTrajectory[T any](elems []T, atomOf func(T) (MessageAtomV1, error), m *IdentityMemo, base int) identityTrajectory[T] {
	t := identityTrajectory[T]{
		elems: elems,
		ids:   make([]MessageIdentity, len(elems)),
		errs:  make([]error, len(elems)),
	}
	for i := range elems {
		atom, err := atomOf(elems[i])
		t.ids[i], t.errs[i] = m.derive(base+i, atom, err)
	}
	return t
}

func newMemoMessageItemTrajectory(call aipapi.Call, m *IdentityMemo, base int) identityTrajectory[aipapi.Item] {
	t := identityTrajectory[aipapi.Item]{
		elems: call.Items,
		ids:   make([]MessageIdentity, len(call.Items)),
		errs:  make([]error, len(call.Items)),
	}
	for i := range call.Items {
		if call.Items[i].Kind != aipapi.ItemKindMessage {
			t.errs[i] = errNonMessageItemIdentity
			m.recordMiss(base + i)
			continue
		}
		atom, err := AtomOfItem(call.Items[i])
		t.ids[i], t.errs[i] = m.derive(base+i, atom, err)
	}
	return t
}

// identifyCallWithMemo is identifyCall with memo-backed derivation. Indexes
// are combined-trajectory positions: instructions first, then the
// authority-selected history region, matching the anchor index's logical
// trajectory. The exact frame, never the index alone, proves reuse.
func identifyCallWithMemo(call aipapi.Call, m *IdentityMemo) projectionInput {
	if m == nil {
		return identifyCall(call)
	}
	if call.HasItemAuthority() {
		instr := newMemoIdentityTrajectory(call.Instructions, AtomOfMessage, m, 0)
		items := newMemoMessageItemTrajectory(call, m, len(call.Instructions))
		return projectionInput{itemAuthority: true, items: itemTrajectory{identityTrajectory: items, instr: instr}}
	}
	return projectionInput{legacy: legacyTrajectory{
		instr: newMemoIdentityTrajectory(call.Instructions, AtomOfMessage, m, 0),
		msgs:  newMemoIdentityTrajectory(call.Messages, AtomOfMessage, m, len(call.Instructions)),
	}}
}

type exactField struct {
	present bool
	data    []byte
}

// frameExactFields length-frames fields so field order, presence and split
// points are all part of the snapshot. The encoding matches the leaf-1
// prefixreuse framed snapshot (presence byte, uvarint length, bytes), so
// frames staged through the runtime adapter compare byte-equal.
func frameExactFields(fields []exactField) []byte {
	var buf []byte
	var tmp [binary.MaxVarintLen64]byte
	for _, f := range fields {
		if f.present {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
		n := binary.PutUvarint(tmp[:], uint64(len(f.data)))
		buf = append(buf, tmp[:n]...)
		buf = append(buf, f.data...)
	}
	return buf
}

// AtomExactFrame frames every field HashAtom consumes for atom: role,
// content presence/count, and per part the kind, every inline scalar, JSON
// payload, reasoning/annotation/extension subfields, and for blob-backed
// parts the current extent's verified length and digest (via blobread,
// never pointer or declared-digest trust alone). Field count per part is
// fixed, so presence, order and split points are all part of the snapshot.
// An error means the current blob extent could not be verified; callers
// fall back to the ordinary HashAtom computation, which reproduces the
// original read error.
func AtomExactFrame(atom MessageAtomV1) ([]byte, error) {
	fields := make([]exactField, 0, 3+len(atom.Content)*35)
	fields = append(fields,
		exactField{present: true, data: []byte(string(atom.Role))},
		exactField{present: atom.Content != nil},
		exactField{present: true, data: []byte(strconv.Itoa(len(atom.Content)))},
	)
	for _, part := range atom.Content {
		var err error
		fields, err = appendAtomPartExactFields(fields, part)
		if err != nil {
			return nil, err
		}
	}
	return frameExactFields(fields), nil
}

func appendAtomPartExactFields(fields []exactField, part NormalizedContent) ([]exactField, error) {
	addStr := func(s string) {
		fields = append(fields, exactField{present: true, data: []byte(s)})
	}
	addStr(string(part.Kind))
	addStr(part.Text)
	addStr(part.ImageRef)
	addStr(part.ImageMIME)
	addStr(part.FileRef)
	addStr(part.FileData)
	addStr(part.FileMIME)
	addStr(part.FileName)
	addStr(part.VideoRef)
	addStr(part.VideoMIME)
	addStr(part.Refusal)
	addStr(string(part.ChatRefusalContent))

	reasoning := part.Reasoning
	reasoningPresent := reasoning != nil
	if !reasoningPresent {
		reasoning = &NormalizedReasoning{}
	}
	fields = append(fields, exactField{present: reasoningPresent})
	addReasoningStr := func(s string) {
		fields = append(fields, exactField{present: reasoningPresent, data: []byte(s)})
	}
	addReasoningStr(reasoning.Dialect)
	addReasoningStr(reasoning.Text)
	addReasoningStr(reasoning.Signature)
	for _, raw := range [][]byte{reasoning.Opaque, reasoning.Summary, reasoning.Content, reasoning.EncryptedContent} {
		fields = append(fields, exactField{present: reasoningPresent, data: raw})
	}
	encrypted := "0"
	if reasoning.EncryptedContentPresent {
		encrypted = "1"
	}
	fields = append(fields, exactField{present: reasoningPresent, data: []byte(encrypted)})

	addStr(part.Summary)

	annotation := part.Annotation
	annotationPresent := annotation != nil
	if !annotationPresent {
		annotation = &NormalizedAnnotation{}
	}
	fields = append(fields, exactField{present: annotationPresent})
	fields = append(fields, exactField{present: annotationPresent, data: []byte(annotation.Type)})
	fields = append(fields, exactField{present: annotationPresent, data: annotation.Data})

	addStr(part.AssistantRef)
	fields = append(fields, exactField{present: true, data: part.JSON})

	extension := part.Extension
	extensionPresent := extension != nil
	if !extensionPresent {
		extension = &NormalizedExtension{}
	}
	fields = append(fields, exactField{present: extensionPresent})
	fields = append(fields, exactField{present: extensionPresent, data: []byte(extension.Namespace)})
	fields = append(fields, exactField{present: extensionPresent, data: []byte(extension.Type)})
	fields = append(fields, exactField{present: extensionPresent, data: []byte(extension.Implementor)})
	fields = append(fields, exactField{present: extensionPresent, data: extension.Data})

	fields = append(fields, exactField{present: part.blob != nil})
	if part.blob != nil {
		sum, err := blobread.Digest(part.blob)
		if err != nil {
			return nil, err
		}
		fields = append(fields,
			exactField{present: true, data: []byte(strconv.FormatInt(part.blob.Len(), 10))},
			exactField{present: true, data: sum[:]},
		)
	} else {
		fields = append(fields,
			exactField{present: false},
			exactField{present: false},
		)
	}
	return fields, nil
}
