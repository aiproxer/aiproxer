package checkpoint

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"strconv"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// fingerprintBufferBytes bounds the scratch space a billable fingerprint keeps
// live. A fixed buffer lets the fingerprint stream the preimage into SHA-256
// instead of materializing a second copy of the whole agent history.
const fingerprintBufferBytes = 512

// fingerprintWriter streams versioned, framed values into SHA-256 with bounded scratch.
type fingerprintWriter struct {
	h   hash.Hash
	buf [fingerprintBufferBytes]byte
	n   int
}

func (w *fingerprintWriter) writeString(s string) {
	for len(s) > 0 {
		if w.n == len(w.buf) {
			w.flush()
		}
		copied := copy(w.buf[w.n:], s)
		w.n += copied
		s = s[copied:]
	}
}

func (w *fingerprintWriter) writeBytes(p []byte) {
	for len(p) > 0 {
		if w.n == len(w.buf) {
			w.flush()
		}
		copied := copy(w.buf[w.n:], p)
		w.n += copied
		p = p[copied:]
	}
}

func (w *fingerprintWriter) writeByte(b byte) {
	if w.n == len(w.buf) {
		w.flush()
	}
	w.buf[w.n] = b
	w.n++
}

func (w *fingerprintWriter) flush() {
	if w.n == 0 {
		return
	}
	_, _ = w.h.Write(w.buf[:w.n])
	w.n = 0
}

func (w *fingerprintWriter) writeCount(n int64) {
	w.writeString(strconv.FormatInt(n, 10))
	w.writeByte(':')
}

func (w *fingerprintWriter) writeLeaf(size int64, sum [32]byte) {
	w.writeCount(size)
	w.writeBytes(sum[:])
}

// BillableFingerprint returns the hex encoding of the billable content digest.
func BillableFingerprint(c aipapi.Call) ([]byte, error) {
	return billableFingerprintHex(c, nil)
}

// BillableFingerprintWithMemo is BillableFingerprint with an optional
// exact-leaf memo. A nil memo is the ordinary cold computation and produces
// a bit-identical fingerprint; outer framing is always recomputed fresh
// from the current call.
func BillableFingerprintWithMemo(c aipapi.Call, memo *BillableLeafMemo) ([]byte, error) {
	return billableFingerprintHex(c, memo)
}

func billableFingerprintHex(c aipapi.Call, memo *BillableLeafMemo) ([]byte, error) {
	sum, err := billableSum(c, memo)
	if err != nil {
		return nil, err
	}
	out := make([]byte, hex.EncodedLen(len(sum)))
	hex.Encode(out, sum[:])
	return out, nil
}

// BillableFingerprintVersion identifies the in-process v2 logical-field digest.
// It is not a durable or provider-facing identity.
const BillableFingerprintVersion uint8 = 2

func billableSum(c aipapi.Call, memo *BillableLeafMemo) ([32]byte, error) {
	w := fingerprintWriter{h: sha256.New()}
	leaves := &billableLeafState{memo: memo}
	w.writeString("aip.billable.v2\x00")
	if err := writeMessages(&w, c.Instructions, leaves); err != nil {
		return [32]byte{}, err
	}
	if err := writeMessages(&w, c.Messages, leaves); err != nil {
		return [32]byte{}, err
	}
	if c.HasItemAuthority() || c.PreviousResponseID != "" {
		w.writeByte(1)
		var sum [32]byte
		var ok bool
		if memo != nil && memo.ordered != nil {
			sum, ok = diag.OrderedMeteringSumWithMemo(c.Items, c.PreviousResponseID, memo.ordered)
		} else {
			sum, ok = diag.OrderedMeteringSum(c.Items, c.PreviousResponseID)
		}
		if !ok {
			return [32]byte{}, fmt.Errorf("metering/checkpoint: cannot fingerprint ordered call content")
		}
		w.writeBytes(sum[:])
	} else {
		w.writeByte(0)
	}
	w.writeCount(int64(len(c.Tools)))
	for _, tool := range c.Tools {
		writeLenFrame(&w, tool.Name)
		writeLenFrameBytes(&w, tool.Parameters)
	}
	writeLenFrame(&w, string(c.ToolChoice.Mode))
	// MaxOutputTokens is separately compared, so authorized bounds can narrow.
	for _, option := range []*float64{c.Options.Temperature, c.Options.TopP} {
		if option == nil {
			w.writeByte(0)
		} else {
			w.writeByte(1)
			writeLenFrame(&w, strconv.FormatFloat(*option, 'g', -1, 64))
		}
	}
	w.flush()
	var sum [32]byte
	w.h.Sum(sum[:0])
	return sum, nil
}

func maxOutputTokensOrNeg(c aipapi.Call) int {
	if c.Options.MaxOutputTokens == nil {
		return -1
	}
	return *c.Options.MaxOutputTokens
}

func writeMessages(w *fingerprintWriter, msgs []aipapi.Message, leaves *billableLeafState) error {
	w.writeCount(int64(len(msgs)))
	for _, m := range msgs {
		writeLenFrame(w, string(m.Role))
		w.writeCount(int64(len(m.Parts)))
		for _, p := range m.Parts {
			writeLenFrame(w, string(p.Kind))
			textLen, textSum, err := leaves.textLeaf(p)
			if err != nil {
				return err
			}
			w.writeLeaf(textLen, textSum)
			if p.Kind == aipapi.PartReasoning && p.Reasoning != nil {
				w.writeByte(1)
				writeLenFrame(w, string(p.Reasoning.Dialect))
				writeLenFrame(w, p.Reasoning.Text)
				writeLenFrame(w, p.Reasoning.Signature)
				writeLenFrameBytes(w, p.Reasoning.Opaque)
			} else {
				w.writeByte(0)
			}
			contentLen, contentSum, err := leaves.contentLeaf(p)
			if err != nil {
				return err
			}
			w.writeLeaf(contentLen, contentSum)
		}
	}
	return nil
}

func writeLenFrame(w *fingerprintWriter, s string) {
	w.writeCount(int64(len(s)))
	w.writeString(s)
}

func writeLenFrameBytes(w *fingerprintWriter, p []byte) {
	w.writeCount(int64(len(p)))
	w.writeBytes(p)
}

func maxOutputTokensIntWidened(authVal, curVal int) bool {
	switch {
	case authVal < 0 && curVal < 0:
		return false
	case authVal < 0 && curVal >= 0:
		// Freeze had unbounded output; binding a max is not billable content widening.
		return false
	case authVal >= 0 && curVal < 0:
		// Freeze had bounded output; removing the bound is unmeasured widening.
		return true
	case curVal > authVal:
		// Bound increased beyond authorized bound.
		return true
	default:
		return false
	}
}

// ValidateBillableContent preserves the shape and read checks of FreezeBillable
// when the caller needs validation but not a comparison fingerprint.
func ValidateBillableContent(c aipapi.Call) error {
	return validateIngressContent(c, hasOrderedBillableContent(c))
}

func hasOrderedBillableContent(c aipapi.Call) bool {
	return c.HasItemAuthority() || c.PreviousResponseID != ""
}

// hasContentBlob reports whether any canonical field is backed by a content
// blob whose bytes and reader-bound proof have not been validated upstream.
func hasContentBlob(c aipapi.Call) bool {
	found := false
	_ = aipapi.WalkBlobSlots(&c, func(slot aipapi.BlobSlotValue) error {
		if slot.Blob != nil && *slot.Blob != nil {
			found = true
		}
		return nil
	})
	return found
}

// validateLegacyBlobs performs only the content-read validation that
// writeMessages needs for a legacy call: the exact message/instruction blob
// fields and their reader-bound proofs. The unused comparison digest is not
// computed, and inline text, tools, and outer framing are never hashed.
func validateLegacyBlobs(c aipapi.Call) error {
	if err := validateMessageBlobs(c.Instructions); err != nil {
		return err
	}
	return validateMessageBlobs(c.Messages)
}

// validateIngressContent performs the shape and read checks FreezeBillable
// would perform for a call that has no comparison consumer. Ordered content
// keeps its canonical grammar and blob reads without producing the outer
// preimage or comparison digest. Inline legacy content needs no read.
func validateIngressContent(c aipapi.Call, ordered bool) error {
	if err := validateLegacyBlobs(c); err != nil {
		return err
	}
	if !ordered {
		return nil
	}
	if !diag.ValidateOrderedMetering(c.Items, c.PreviousResponseID) {
		return fmt.Errorf("metering/checkpoint: cannot fingerprint ordered call content")
	}
	return nil
}

func validateMessageBlobs(msgs []aipapi.Message) error {
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.TextBlob != nil {
				if _, err := blobread.Digest(p.TextBlob); err != nil {
					return err
				}
			}
			if p.ContentBlob != nil {
				if _, err := blobread.Digest(p.ContentBlob); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// BillableFreeze is the payload-free evidence captured before admission.
// The output bound is separate from the digest so narrowing remains legal.
type BillableFreeze struct {
	Fingerprint [32]byte
	Version     uint8
	maxOutput   int
}

// FreezeBillable captures the billable content fingerprint and output bound.
func FreezeBillable(call aipapi.Call) (BillableFreeze, error) {
	return FreezeBillableWithMemo(call, nil)
}

// FreezeBillableWithMemo is FreezeBillable with an optional exact-leaf memo.
// A nil memo is the ordinary cold computation. The memo supplies per-part
// leaf values only; counts, roles, kinds, reasoning fields, tools, options
// and the ordered-region sum are framed fresh from the current call, and
// the output bound is always read from the current call.
func FreezeBillableWithMemo(call aipapi.Call, memo *BillableLeafMemo) (BillableFreeze, error) {
	sum, err := billableSum(call, memo)
	if err != nil {
		return BillableFreeze{}, err
	}
	return BillableFreeze{Fingerprint: sum, Version: BillableFingerprintVersion, maxOutput: maxOutputTokensOrNeg(call)}, nil
}

func (f BillableFreeze) widenedBy(next BillableFreeze) bool {
	return f.Version != next.Version || f.Fingerprint != next.Fingerprint || maxOutputTokensIntWidened(f.maxOutput, next.maxOutput)
}

// AssertNotWidened rejects unmeasured changes since the freeze.
func (f BillableFreeze) AssertNotWidened(current aipapi.Call) error {
	_, err := f.CheckNotWidened(current)
	return err
}

// CheckNotWidened verifies current against the freeze and returns its own freeze
// so a caller that still owns the unchanged call can reuse the evidence.
func (f BillableFreeze) CheckNotWidened(current aipapi.Call) (BillableFreeze, error) {
	next, err := FreezeBillable(current)
	if err != nil {
		return BillableFreeze{}, err
	}
	if f.widenedBy(next) {
		return BillableFreeze{}, ErrUnmeasuredWidening
	}
	return next, nil
}

// ErrUnmeasuredWidening is returned when a call changes billable content after
// the authorized backend-ingress freeze (requirement 7.5).
var ErrUnmeasuredWidening = fmt.Errorf("metering/checkpoint: unmeasured post-authorization widening")

// AssertNotWidened returns ErrUnmeasuredWidening when current differs from authorized.
func AssertNotWidened(authorized, current aipapi.Call) error {
	freeze, err := FreezeBillable(authorized)
	if err != nil {
		return err
	}
	return freeze.AssertNotWidened(current)
}
