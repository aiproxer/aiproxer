package aipapi

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"maps"
	"math/bits"
	"strconv"
	"unsafe"
)

// MessageOrigin identifies the original legacy message region.
type MessageOrigin string

const (
	MessageOriginInstructions MessageOrigin = "instructions"
	MessageOriginMessages     MessageOrigin = "messages"
)

// MessageEnvelope records an original message's boundaries and attributes on
// its contiguous ordered-item expansion. It carries no conversation content.
// GroupID commits to all original message parts, independent of mutable Item.ID.
// Independent conversions of identical content share a GroupID; Index/Count, not
// content equality, delimit distinct occurrences.
// Index runs from zero to Count-1; all fragments have equal remaining fields.
// Transformations must retain descriptors even when renumbering or clearing IDs.
// Origin is MessageOriginInstructions or MessageOriginMessages. A nil Item envelope
// means unknown provenance and never authorizes coalescing native items.
// Complete groups count against message, rather than item, limits.
type MessageEnvelope struct {
	GroupID  string            `json:"group_id"`
	Index    int               `json:"index"`
	Count    int               `json:"count"`
	Origin   MessageOrigin     `json:"origin"`
	Role     Role              `json:"role"`
	Name     *string           `json:"name,omitempty"`
	Metadata map[string]string `json:"-"`
	// ToolCorrelationUnavailable preserves accepted source history whose tool
	// identities do not establish unique preceding calls. It grants no pairing
	// or anchor evidence and never relaxes validation of unmarked items.
	ToolCorrelationUnavailable bool `json:"tool_correlation_unavailable,omitempty"`
}

func cloneMessageEnvelope(in *MessageEnvelope) *MessageEnvelope {
	if in == nil {
		return nil
	}
	out := *in
	if in.Name != nil {
		out.Name = new(*in.Name)
	}
	out.Metadata = maps.Clone(in.Metadata)
	return &out
}

// SetMessageEnvelopes stamps a contiguous ordered expansion of msg with its
// content-committing group identity and original attributes. Each item receives
// an independent envelope, including copies of Name and Metadata. Empty items
// are a no-op; this does not validate the expansion or infer tool correlation.
func SetMessageEnvelopes(items []Item, msg Message, origin MessageOrigin) {
	if len(items) == 0 {
		return
	}
	anchor := messageEnvelopeGroupID(msg, origin)
	for i := range items {
		items[i].MessageEnvelope = cloneMessageEnvelope(&MessageEnvelope{
			GroupID: anchor, Index: i, Count: len(items), Origin: origin, Role: msg.Role,
			Name: msg.Name, Metadata: msg.Metadata,
		})
	}
}

// messageEnvelopeGroupID hashes length-framed fields, never JSON's potentially
// lossy UTF-8 string encoding. Blob digests avoid opening immutable sources.
// Proxy metadata stays outside this content commitment and is checked separately.
const groupIDHashSeed uint64 = 0x9E3779B97F4A7C15

// GroupIDHash128 computes the v2 GroupID content commitment over raw
// bytes: two seeded XXH64 lanes (128 bits total). GroupID is an internal
// grouping commitment (contiguity/equality within and across
// conversions), never a security or billing digest, so a fast
// non-cryptographic hash suffices; v1 used SHA-256, whose scalar cost
// on CPUs without SHA-NI dominated frontend decode (~8.8ms/MiB on the
// Phase 0 profile host) while xxHash runs at multi-GB/s everywhere.
// The v2 prefixes mark the algorithm change.
func GroupIDHash128(data []byte) [16]byte {
	var out [16]byte
	binary.BigEndian.PutUint64(out[:8], xxh64(data, 0))
	binary.BigEndian.PutUint64(out[8:], xxh64(data, groupIDHashSeed))
	return out
}

func envelopeBoolFlag(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func (d *xxh64Digest) writeFramedString(s string) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(s)))
	_, _ = d.Write(size[:])
	_, _ = d.WriteString(s)
}

func (d *xxh64Digest) writeFramedBytes(b []byte) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(b)))
	_, _ = d.Write(size[:])
	_, _ = d.Write(b)
}

func atomString(h1, h2 *xxh64Digest, s string) {
	h1.writeFramedString(s)
	h2.writeFramedString(s)
}

func atomBytes(h1, h2 *xxh64Digest, b []byte) {
	h1.writeFramedBytes(b)
	h2.writeFramedBytes(b)
}

func messageEnvelopeGroupID(msg Message, origin MessageOrigin) string {
	h1 := newXXH64(0)
	h2 := newXXH64(groupIDHashSeed)
	atomString(&h1, &h2, "message-envelope-v1")
	atomString(&h1, &h2, string(origin))
	atomString(&h1, &h2, string(msg.Role))
	var numBuf [20]byte
	atomBytes(&h1, &h2, strconv.AppendInt(numBuf[:0], int64(len(msg.Parts)), 10))
	if msg.Name == nil {
		atomString(&h1, &h2, "nil")
	} else {
		atomString(&h1, &h2, "name")
		atomString(&h1, &h2, *msg.Name)
	}
	for _, part := range msg.Parts {
		text, content := part.TextSHA256(), part.ContentSHA256()
		atomString(&h1, &h2, string(part.Kind))
		atomBytes(&h1, &h2, text[:])
		atomBytes(&h1, &h2, content[:])
		atomString(&h1, &h2, string(part.ChatRefusalContent))
		atomString(&h1, &h2, part.ImageRef)
		atomString(&h1, &h2, part.ImageMIME)
		atomString(&h1, &h2, part.FileRef)
		atomString(&h1, &h2, part.FileMIME)
		atomString(&h1, &h2, part.FileName)
		atomString(&h1, &h2, part.ToolCallID)
		atomString(&h1, &h2, part.ToolName)
		atomString(&h1, &h2, envelopeBoolFlag(part.CustomTool))
		atomString(&h1, &h2, part.ProviderToolItemID)
		if r := part.Reasoning; r != nil {
			atomString(&h1, &h2, "reasoning")
			atomString(&h1, &h2, string(r.Dialect))
			atomString(&h1, &h2, r.Text)
			atomString(&h1, &h2, r.Signature)
			atomBytes(&h1, &h2, r.Opaque)
			atomBytes(&h1, &h2, r.Summary)
			atomString(&h1, &h2, envelopeBoolFlag(r.SummaryPresent))
			atomBytes(&h1, &h2, r.Content)
			atomString(&h1, &h2, envelopeBoolFlag(r.ContentPresent))
			atomBytes(&h1, &h2, r.EncryptedContent)
			atomString(&h1, &h2, envelopeBoolFlag(r.EncryptedContentPresent))
		} else {
			atomString(&h1, &h2, "nil")
		}
	}
	var out [16]byte
	binary.BigEndian.PutUint64(out[:8], h1.Sum64())
	binary.BigEndian.PutUint64(out[8:], h2.Sum64())
	var hexBuf [32]byte
	n := hex.Encode(hexBuf[:], out[:])
	var idBuf [43]byte
	copy(idBuf[:], "message-v2:")
	copy(idBuf[11:], hexBuf[:n])
	return string(idBuf[:11+n])
}

func validateMessageEnvelopes(items []Item) error {
	pastInstructions := false
	for i := 0; i < len(items); {
		envelope := items[i].MessageEnvelope
		if envelope == nil {
			pastInstructions = true
			i++
			continue
		}
		fail := func(detail string) error {
			return &ValidationError{Field: fmt.Sprintf("Items[%d].MessageEnvelope", i), Message: detail}
		}
		if envelope.GroupID == "" || envelope.Index != 0 || envelope.Count <= 0 || envelope.Count > len(items)-i {
			return fail("incomplete original message group")
		}
		switch envelope.Origin {
		case MessageOriginInstructions:
			if pastInstructions {
				return fail("request instruction group must precede input")
			}
		case MessageOriginMessages:
			pastInstructions = true
		default:
			return fail("origin must be Instructions or Messages")
		}
		parts := 0
		for j := 0; j < envelope.Count; j++ {
			item := items[i+j]
			member := item.MessageEnvelope
			if member == nil || member.GroupID != envelope.GroupID || member.Index != j || member.Count != envelope.Count ||
				member.Origin != envelope.Origin || member.Role != envelope.Role ||
				member.ToolCorrelationUnavailable != envelope.ToolCorrelationUnavailable ||
				!equalEnvelopeName(member.Name, envelope.Name) ||
				(member.Metadata == nil) != (envelope.Metadata == nil) || !maps.Equal(member.Metadata, envelope.Metadata) {
				return fail("inconsistent original message group")
			}
			switch item.Kind {
			case ItemKindMessage:
				parts += len(item.Content)
				if item.Role != envelope.Role {
					return fail("message role differs from original message")
				}
			case ItemKindToolCall:
				parts++
				if envelope.Role != RoleAssistant {
					return fail("tool call requires original assistant message")
				}
			case ItemKindToolResult:
				parts++
				if item.ToolResult != nil && len(item.ToolResult.Parts) > 1 {
					parts += len(item.ToolResult.Parts) - 1
				}
				switch envelope.Role {
				case RoleSystem, RoleDeveloper, RoleUser, RoleAssistant, RoleTool:
				default:
					return fail("tool result requires original message with canonical role")
				}
			default:
				return fail("item kind has no original message projection")
			}
			if parts > MaxPartsPerMessage {
				return fail("original message exceeds parts per message limit")
			}
		}
		i += envelope.Count
	}
	return nil
}

func unavailableToolCorrelation(item Item) bool {
	return item.MessageEnvelope != nil && item.MessageEnvelope.ToolCorrelationUnavailable
}

// validateItemCount counts explicit message expansions once. Structural
// descriptor validation remains mandatory before any group is consumed.
func validateItemCount(items []Item) error {
	if len(items) <= MaxItems {
		return nil
	}
	count := 0
	for i := 0; i < len(items); {
		step := 1
		if e := items[i].MessageEnvelope; e != nil && e.Index == 0 && e.Count > 0 && e.Count <= len(items)-i {
			step = e.Count
		}
		count++
		if count > MaxItems {
			return &ValidationError{Field: "Items", Message: fmt.Sprintf("at most %d items or original message groups", MaxItems)}
		}
		i += step
	}
	return nil
}

func equalEnvelopeName(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

const (
	xxhPrime1 uint64 = 0x9E3779B185EBCA87
	xxhPrime2 uint64 = 0xC2B2AE3D27D4EB4F
	xxhPrime3 uint64 = 0x165667B19E3779F9
	xxhPrime4 uint64 = 0x85EBCA77C2B2AE63
	xxhPrime5 uint64 = 0x27D4EB2F165667C5
)

func xxhRound(acc, input uint64) uint64 {
	acc += input * xxhPrime2
	acc = bits.RotateLeft64(acc, 31)
	acc *= xxhPrime1
	return acc
}

func xxhMerge(acc, val uint64) uint64 {
	val = xxhRound(0, val)
	acc ^= val
	acc = acc*xxhPrime1 + xxhPrime4
	return acc
}

// xxh64Digest is a streaming XXH64 hasher: writes feed stripes directly
// with only a sub-32-byte remainder buffered, so hashing many small
// framed fields never materializes the whole preimage. XXH64 is
// implemented locally so the v2 GroupID commitment needs no new module
// dependency. Output is identical to the one-shot xxh64 below.
type xxh64Digest struct {
	seed   uint64
	total  uint64
	v1, v2 uint64
	v3, v4 uint64
	buf    [32]byte
	bufLen int
}

func newXXH64(seed uint64) xxh64Digest {
	return xxh64Digest{
		seed: seed,
		v1:   seed + xxhPrime1 + xxhPrime2,
		v2:   seed + xxhPrime2,
		v3:   seed,
		v4:   seed - xxhPrime1,
	}
}

func (d *xxh64Digest) roundStripe(b []byte) {
	d.v1 = xxhRound(d.v1, binary.LittleEndian.Uint64(b[0:]))
	d.v2 = xxhRound(d.v2, binary.LittleEndian.Uint64(b[8:]))
	d.v3 = xxhRound(d.v3, binary.LittleEndian.Uint64(b[16:]))
	d.v4 = xxhRound(d.v4, binary.LittleEndian.Uint64(b[24:]))
}

func (d *xxh64Digest) Write(p []byte) (int, error) {
	n := len(p)
	d.total += uint64(n)
	if d.bufLen+n < 32 {
		copy(d.buf[d.bufLen:], p)
		d.bufLen += n
		return n, nil
	}
	if d.bufLen > 0 {
		fill := copy(d.buf[d.bufLen:], p)
		d.roundStripe(d.buf[:])
		d.bufLen = 0
		p = p[fill:]
	}
	for len(p) >= 32 {
		d.roundStripe(p[:32])
		p = p[32:]
	}
	copy(d.buf[:], p)
	d.bufLen = len(p)
	return n, nil
}

// WriteString hashes s through a read-only alias of its bytes, avoiding the
// []byte(s) copy io.WriteString would make. Write only reads the alias
// synchronously (stripes and the sub-32-byte remainder copy), so nothing
// retains or mutates the string's backing storage.
func (d *xxh64Digest) WriteString(s string) (int, error) {
	if len(s) == 0 {
		return d.Write(nil)
	}
	return d.Write(unsafe.Slice(unsafe.StringData(s), len(s)))
}

func (d *xxh64Digest) Sum64() uint64 {
	var h uint64
	if d.total >= 32 {
		h = bits.RotateLeft64(d.v1, 1) + bits.RotateLeft64(d.v2, 7) + bits.RotateLeft64(d.v3, 12) + bits.RotateLeft64(d.v4, 18)
		h = xxhMerge(h, d.v1)
		h = xxhMerge(h, d.v2)
		h = xxhMerge(h, d.v3)
		h = xxhMerge(h, d.v4)
	} else {
		h = d.seed + xxhPrime5
	}
	h += d.total
	data := d.buf[:d.bufLen]
	for len(data) >= 8 {
		k := xxhRound(0, binary.LittleEndian.Uint64(data))
		h ^= k
		h = bits.RotateLeft64(h, 27)*xxhPrime1 + xxhPrime4
		data = data[8:]
	}
	if len(data) >= 4 {
		h ^= uint64(binary.LittleEndian.Uint32(data)) * xxhPrime1
		h = bits.RotateLeft64(h, 23)*xxhPrime2 + xxhPrime3
		data = data[4:]
	}
	for _, b := range data {
		h ^= uint64(b) * xxhPrime5
		h = bits.RotateLeft64(h, 11) * xxhPrime1
	}
	h ^= h >> 33
	h *= xxhPrime2
	h ^= h >> 29
	h *= xxhPrime3
	h ^= h >> 32
	return h
}

// xxh64 is the XXH64 algorithm (seeded); the empty-input seed-0 result
// 0xEF46DB3751D8E999 is the canonical test vector.
func xxh64(data []byte, seed uint64) uint64 {
	const (
		xxhPrime1 uint64 = 0x9E3779B185EBCA87
		xxhPrime2 uint64 = 0xC2B2AE3D27D4EB4F
		xxhPrime3 uint64 = 0x165667B19E3779F9
		xxhPrime4 uint64 = 0x85EBCA77C2B2AE63
		xxhPrime5 uint64 = 0x27D4EB2F165667C5
	)
	n := len(data)
	var h uint64
	round := func(acc, input uint64) uint64 {
		acc += input * xxhPrime2
		acc = bits.RotateLeft64(acc, 31)
		acc *= xxhPrime1
		return acc
	}
	merge := func(acc, val uint64) uint64 {
		val = round(0, val)
		acc ^= val
		acc = acc*xxhPrime1 + xxhPrime4
		return acc
	}
	if n >= 32 {
		v1 := seed + xxhPrime1 + xxhPrime2
		v2 := seed + xxhPrime2
		v3 := seed
		v4 := seed - xxhPrime1
		i := 0
		for ; i+32 <= n; i += 32 {
			v1 = round(v1, binary.LittleEndian.Uint64(data[i:]))
			v2 = round(v2, binary.LittleEndian.Uint64(data[i+8:]))
			v3 = round(v3, binary.LittleEndian.Uint64(data[i+16:]))
			v4 = round(v4, binary.LittleEndian.Uint64(data[i+24:]))
		}
		h = bits.RotateLeft64(v1, 1) + bits.RotateLeft64(v2, 7) + bits.RotateLeft64(v3, 12) + bits.RotateLeft64(v4, 18)
		h = merge(h, v1)
		h = merge(h, v2)
		h = merge(h, v3)
		h = merge(h, v4)
		data = data[i:]
	} else {
		h = seed + xxhPrime5
	}
	h += uint64(n)
	for len(data) >= 8 {
		k := round(0, binary.LittleEndian.Uint64(data))
		h ^= k
		h = bits.RotateLeft64(h, 27)*xxhPrime1 + xxhPrime4
		data = data[8:]
	}
	if len(data) >= 4 {
		h ^= uint64(binary.LittleEndian.Uint32(data)) * xxhPrime1
		h = bits.RotateLeft64(h, 23)*xxhPrime2 + xxhPrime3
		data = data[4:]
	}
	for _, b := range data {
		h ^= uint64(b) * xxhPrime5
		h = bits.RotateLeft64(h, 11) * xxhPrime1
	}
	h ^= h >> 33
	h *= xxhPrime2
	h ^= h >> 29
	h *= xxhPrime3
	h ^= h >> 32
	return h
}
