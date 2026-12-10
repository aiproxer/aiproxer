package canonicaljson

import (
	"context"
	"encoding/binary"
	"strconv"

	"github.com/aiproxer/aiproxer/internal/blobread"
)

// MeteringLeafLookup supplies a staged metering text leaf by exact frame.
// The frame is built from the current field payload (inline bytes, or the
// current blob extent length and verified digest), so a hit proves the
// staged leaf was derived from exactly these bytes. The lookup is consulted
// only in metering mode and never on the validate-only path.
type MeteringLeafLookup interface {
	MeteringLeaf(ctx context.Context, index int, frame []byte) (length int64, sum [32]byte, ok bool)
}

// MeteringLeafRecorder, when implemented by a MeteringLeafLookup, receives
// every resolved metering text leaf in encounter order. It exists so a
// collecting memo can stage the exact frames and leaves a cold or hit
// computation resolved, without changing the encoding.
type MeteringLeafRecorder interface {
	RecordMeteringLeaf(index int, frame []byte, length int64, sum [32]byte)
}

type meteringExactField struct {
	present bool
	data    []byte
}

// frameMeteringExactFields length-frames fields so field order, presence
// and split points are part of the snapshot. The encoding matches the
// leaf-1 prefixreuse framed snapshot and the consumer-local copies in
// conversationprojection and metering/checkpoint.
func frameMeteringExactFields(fields []meteringExactField) []byte {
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

// meteringTextLeafFrame frames every input the metering text leaf consumes:
// the leaf class, blob presence, the inline payload bytes, or for a blob
// the current extent length and its verified digest (via blobread, never
// the declared digest alone). A blob whose extent cannot be verified
// produces a frame from its actual digest computation; digest failure is
// reported by the caller before lookup, preserving the cold error.
func meteringTextLeafFrame(blobPresent bool, inline string, blobLen int64, blobSum [32]byte) []byte {
	fields := []meteringExactField{
		{present: true, data: []byte("metering/text-leaf/v2")},
		{present: blobPresent},
	}
	if blobPresent {
		fields = append(fields,
			meteringExactField{},
			meteringExactField{present: true, data: []byte(strconv.FormatInt(blobLen, 10))},
			meteringExactField{present: true, data: blobSum[:]},
		)
	} else {
		fields = append(fields,
			meteringExactField{present: true, data: []byte(inline)},
			meteringExactField{},
			meteringExactField{},
		)
	}
	return frameMeteringExactFields(fields)
}

// meteringInlineTextLeaf resolves one inline metering text leaf through the
// lookup when present, falling back to the ordinary DigestText computation.
// The ordinal advances once per emitted leaf so positions bind encounter
// order; a changed preceding shape therefore misses rather than matching a
// shifted slot.
func (w *identityJSON) meteringInlineTextLeaf(text string) (int64, [32]byte) {
	length := int64(len(text))
	if w.leafLookup == nil || w.validate {
		return length, blobread.DigestText(text)
	}
	frame := meteringTextLeafFrame(false, text, 0, [32]byte{})
	if gotLen, sum, ok := w.leafLookup.MeteringLeaf(w.leafCtx, w.leafOrdinal, frame); ok && gotLen == length {
		w.recordMeteringLeaf(frame, gotLen, sum)
		w.leafOrdinal++
		return gotLen, sum
	}
	sum := blobread.DigestText(text)
	w.recordMeteringLeaf(frame, length, sum)
	w.leafOrdinal++
	return length, sum
}

func (w *identityJSON) recordMeteringLeaf(frame []byte, length int64, sum [32]byte) {
	if rec, ok := w.leafLookup.(MeteringLeafRecorder); ok {
		rec.RecordMeteringLeaf(w.leafOrdinal, frame, length, sum)
	}
}
