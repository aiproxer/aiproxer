package runtime

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"slices"
	"sync/atomic"

	"github.com/aiproxer/aiproxer/internal/canonicaljson"
	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// systemPromptDigestDomain separates the legacy instruction-identity frame
// from every other HMAC use of the process-stable key, so an instruction digest
// can never collide with a per-item seam digest of the same bytes.
var systemPromptDigestDomain = []byte("aiproxer/system-prompt-digest/v2\x00")

// systemPromptOrderedDigestDomain versions the item-authority frame that
// commits to the seam feed's per-item semantic leaves instead of the canonical
// instruction JSON. A separate domain keeps the ordered and legacy preimages
// disjoint: the ordered record is fixed-width, the legacy record is
// terminator-delimited JSON, and neither version can be read as the other.
var systemPromptOrderedDigestDomain = []byte("aiproxer/system-prompt-digest/ordered/v3\x00")

// systemPromptDigestRegion identifies where one legacy instruction sits in the
// canonical trajectory. Placement is part of the identity: moving an unchanged
// system or developer instruction between two anchors changes the cached prefix
// even though its content is identical, and the same-turn continuation
// comparison already treats such a move as an instruction change. Item-authority
// history uses fixed-width item records; its explicit envelope is framed separately.
const (
	systemPromptDigestRegionInstructions byte = 0
	systemPromptDigestRegionMessages     byte = 1
)

// systemPromptDigestRecordTerminator bounds one legacy instruction record. A raw
// NUL byte cannot occur in canonical JSON, so the terminator is unambiguous
// without buffering the payload to measure it first.
const systemPromptDigestRecordTerminator byte = 0x00

// systemPromptOrderedDigestRecordWidth is one fixed-width ordered record: an
// eight-byte big-endian effective position and a 32-byte keyed semantic leaf.
// Fixed width is self-delimiting, so an ordered record needs neither a length
// prefix nor a terminator, and adjacent records can neither merge nor split.
const systemPromptOrderedDigestRecordWidth = 8 + sha256.Size

// orderedInstructionLeaves is the seam feed's per-trajectory-item keyed
// semantic digest vector for the same final call, when that feed ran under the
// same process key. Reusing a leaf avoids encoding an instruction the seam feed
// already encoded, but only where the vector can actually attest the entry.
type orderedInstructionLeaves struct {
	key   SeamDigestKey
	items [][32]byte
}

// leaf returns the reusable leaf for trajectory index i, or false when this
// vector cannot attest that entry: a different key (a directly constructed
// executor may wire distinct keys), an entry beyond the seam cap, or a vector
// the seam feed refused to publish. false always means "compute the leaf
// independently", never "use an unproven value", so the resulting identity is
// exactly the same whether or not the seam feed ran.
func (l orderedInstructionLeaves) leaf(key SeamDigestKey, index int) ([32]byte, bool) {
	if l.key != key || index < 0 || index >= len(l.items) {
		return [32]byte{}, false
	}
	return l.items[index], true
}

// systemPromptDigest returns the content-free identity of the effective
// provider-bound system/developer instructions of the final canonical call,
// including their effective placement, or false when an instruction fails to
// marshal.
//
// The call must be the request the backend actually receives: candidate attempt
// transforms, request-part hooks, and the final conversation-view reassertion
// are already applied. A caller must not substitute the pre-candidate request
// baseline, because a candidate can add, remove, or rewrite instructions that
// change the provider cache prefix without changing the baseline.
//
// volatile holds the trajectory positions of emissions from active volatile
// steering overlays (roles other than system or developer, for example the
// user-role thinker memo). They are excluded from placement accounting exactly
// as the same-turn comparison excludes them, so an unrelated conversational
// insertion is not mistaken for an instruction move. Positions must describe
// this final call: an authority adaptation can change the trajectory shape, so
// the producer resolves them with [conversationprojection.AdaptedInjectedPositions]
// in the same pass as the adaptation verifier, never by reusing pre-adaptation
// indexes. Exclusion is positional, never by semantic identity, so a client
// message that happens to share an overlay's text keeps its place. Client-authored
// and system/developer content still occupies a position, so a genuine
// instruction relocation between anchors changes the identity, while appending
// ordinary conversation content does not.
//
// Instruction content is normalized exactly like [providerInstructions]:
// proxy-owned traceability (message metadata, item ID and status) is excluded.
//
// The identity is an HMAC-SHA256 under the process-stable secret, never the
// instruction text: the same instructions at the same effective positions under
// the same process yield the same digest, different processes yield different
// digests, and the digest is not offline dictionary-matchable without the key.
//
// The frame is versioned by authority. A legacy call (instructions and messages
// sections) contributes, per instruction, a one-byte region, an eight-byte
// big-endian effective position, the canonical JSON of the instruction, and a
// NUL terminator ([systemPromptDigestDomain]). WriteMessageJSON never emits raw
// NUL on success (every C0 control byte inside a string is escaped, and a raw
// JSON field is validated as JSON before it is accepted), so the terminator
// uniquely bounds each record and different partitions of the same bytes never
// collide. An item-authoritative call contributes, per instruction, an
// eight-byte effective position and the 32-byte keyed semantic leaf of the item
// ([systemPromptOrderedDigestDomain]); fixed width is self-delimiting. The two
// domains are disjoint, and both are keyed and private. An empty instruction
// list still yields a non-zero identity: "no instructions" is a state the
// diagnostic must be able to compare, not an absent observation.
//
// Cost: the scan stops after the last instruction and encodes only the
// instructions themselves, so a request with thousands of ordinary messages
// and no instructions pays one role-only pass and no per-entry allocation. The
// framing needs no length pre-computation: a record is streamed into the MAC in
// one pass, so a spill-backed instruction is opened and read once instead of
// once to measure it and again to hash it. An item-authoritative instruction
// can go further and reuse the leaf the seam feed already computed for the same
// final call ([systemPromptDigestReusing]): the ordered identity is then the
// same value but pays neither the second encode nor the second blob read. The
// instruction count is bounded by the canonical request limits
// ([aipapi.MaxInstructionMessages] and [aipapi.MaxItems]).
func systemPromptDigest(call aipapi.Call, volatile map[int]struct{}, key SeamDigestKey) ([32]byte, bool) {
	return systemPromptDigestReusing(call, volatile, key, orderedInstructionLeaves{})
}

// systemPromptDigestReusing is [systemPromptDigest] with optional per-item
// leaves from the seam feed of the same final call. It is the producer entry
// point: a caller passes the vector it already computed so an item-authoritative
// instruction is not encoded twice.
//
// Reuse never changes the result. A leaf is used only when the vector was built
// under the same key and covers the trajectory index ([orderedInstructionLeaves.leaf]);
// otherwise the leaf is computed here. Because [itemSemanticLeaf] is the single
// definition both feeds use, the identity is exactly gate-independent: enabling
// or disabling the seam feed, wiring unequal keys, exceeding its cap, or losing
// its vector to a later unencodable item changes cost, never the digest.
func systemPromptDigestReusing(call aipapi.Call, volatile map[int]struct{}, key SeamDigestKey, leaves orderedInstructionLeaves) ([32]byte, bool) {
	if call.HasItemAuthority() {
		return orderedSystemPromptDigest(call, volatile, key, leaves)
	}
	mac := hmac.New(sha256.New, key[:])
	mac.Write(systemPromptDigestDomain)
	if !writeSystemPromptDigestPreimage(mac, call, volatile) {
		return [32]byte{}, false
	}
	var digest [32]byte
	copy(digest[:], mac.Sum(nil))
	return digest, true
}

// orderedSystemPromptDigest computes the item-authority identity: the ordered
// domain frame followed by one fixed-width record per instruction, streamed in
// one pass. It reuses leaves from the seam feed where they attest the entry and
// computes them here otherwise.
func orderedSystemPromptDigest(call aipapi.Call, volatile map[int]struct{}, key SeamDigestKey, leaves orderedInstructionLeaves) ([32]byte, bool) {
	mac := hmac.New(sha256.New, key[:])
	mac.Write(systemPromptOrderedDigestDomain)
	if lastInstructionTrajectoryIndex(aipapi.Call{Instructions: call.Instructions}) >= 0 {
		// Frame the separate envelope before fixed-width item records. Projection
		// positions remain item-space; normalized seam leaves include the envelope.
		mac.Write([]byte("instructions\x00"))
		if !writeSystemPromptDigestPreimage(mac, aipapi.Call{Instructions: call.Instructions}, nil) {
			return [32]byte{}, false
		}
		mac.Write([]byte("items\x00"))
	}
	if !writeOrderedSystemPromptDigestPreimage(mac, call, volatile, key, leaves) {
		return [32]byte{}, false
	}
	var digest [32]byte
	copy(digest[:], mac.Sum(nil))
	return digest, true
}

// writeOrderedSystemPromptDigestPreimage streams the ordered records to out in
// one pass. Placement accounting is unchanged from the legacy writer: a
// non-volatile trajectory entry advances the effective position, and a volatile
// overlay emission does not become a placement anchor. It reports false when an
// instruction cannot be encoded and the seam vector cannot supply its leaf,
// leaving the caller to discard whatever prefix reached out.
func writeOrderedSystemPromptDigestPreimage(out io.Writer, call aipapi.Call, volatile map[int]struct{}, key SeamDigestKey, leaves orderedInstructionLeaves) bool {
	last := lastInstructionTrajectoryIndex(call)
	if last < 0 {
		return true
	}
	var record [systemPromptOrderedDigestRecordWidth]byte
	var hasher *itemLeafHasher
	effective := uint64(len(call.Instructions))
	for i := 0; i <= last; i++ {
		item := &call.Items[i]
		if item.Kind == aipapi.ItemKindMessage && isProviderInstructionRole(item.Role) {
			leaf, ok := leaves.leaf(key, len(call.Instructions)+i)
			if !ok {
				if hasher == nil {
					hasher = newItemLeafHasher(key)
				}
				leaf, ok = hasher.leaf(*item)
				if !ok {
					return false
				}
			}
			binary.BigEndian.PutUint64(record[:8], effective)
			copy(record[8:], leaf[:])
			if _, err := out.Write(record[:]); err != nil {
				return false
			}
			effective++
			continue
		}
		if _, excluded := volatile[i]; excluded {
			// Volatile steering content is not a placement anchor.
			continue
		}
		effective++
	}
	return true
}

// writeSystemPromptDigestPreimage streams the framed legacy instruction
// records to out in one pass. It reports false when an instruction cannot be
// encoded, leaving the caller to discard whatever prefix reached out rather
// than publish a fabricated identity. With no instruction content it writes
// nothing, so the empty identity is the domain frame alone. Item-authority
// calls use [writeOrderedSystemPromptDigestPreimage] instead.
func writeSystemPromptDigestPreimage(out io.Writer, call aipapi.Call, volatile map[int]struct{}) bool {
	if call.HasItemAuthority() {
		return false
	}
	last := lastInstructionTrajectoryIndex(call)
	if last < 0 {
		return true
	}
	var frame [9]byte
	var effective uint64
	hashInstruction := func(region byte, message *aipapi.Message) bool {
		frame[0] = region
		binary.BigEndian.PutUint64(frame[1:], effective)
		if _, err := out.Write(frame[:]); err != nil {
			return false
		}
		if _, err := canonicaljson.WriteMessageJSON(out, providerInstructionMessage(*message)); err != nil {
			return false
		}
		frame[0] = systemPromptDigestRecordTerminator
		if _, err := out.Write(frame[:1]); err != nil {
			return false
		}
		effective++
		return true
	}
	for i := 0; i <= last; i++ {
		region := systemPromptDigestRegionInstructions
		var message *aipapi.Message
		if i < len(call.Instructions) {
			message = &call.Instructions[i]
		} else {
			region = systemPromptDigestRegionMessages
			message = &call.Messages[i-len(call.Instructions)]
		}
		if isProviderInstructionRole(message.Role) {
			if !hashInstruction(region, message) {
				return false
			}
			continue
		}
		if _, excluded := volatile[i]; excluded {
			// Volatile steering content is not a placement anchor.
			continue
		}
		effective++
	}
	return true
}

// lastInstructionTrajectoryIndex returns the trajectory position of the last
// system/developer instruction, or -1 when the call carries none. The
// trajectory order matches projection provenance: instructions then messages
// for legacy calls, canonical items for item-authoritative calls.
func lastInstructionTrajectoryIndex(call aipapi.Call) int {
	if call.HasItemAuthority() {
		for i, item := range slices.Backward(call.Items) {
			if item.Kind == aipapi.ItemKindMessage && isProviderInstructionRole(item.Role) {
				return i
			}
		}
		return -1
	}
	base := len(call.Instructions)
	for i, v := range slices.Backward(call.Messages) {
		if isProviderInstructionRole(v.Role) {
			return base + i
		}
	}
	for i, v := range slices.Backward(call.Instructions) {
		if isProviderInstructionRole(v.Role) {
			return i
		}
	}
	return -1
}

func isProviderInstructionRole(role aipapi.Role) bool {
	return role == aipapi.RoleSystem || role == aipapi.RoleDeveloper
}

// providerInstructionMessage returns one legacy instruction as the provider-bound
// comparison sees it: proxy-owned traceability (metadata) is not instruction
// content.
func providerInstructionMessage(message aipapi.Message) aipapi.Message {
	message.Metadata = nil
	return message
}

// providerInstructionItem returns one item without proxy-owned envelope
// traceability: item identity and lifecycle status describe the envelope, not
// the content, so they are stripped from the provider-bound comparison and from
// the keyed semantic leaf both diagnostic feeds hash.
func providerInstructionItem(item aipapi.Item) aipapi.Item {
	item.ID = ""
	item.Status = ""
	return item
}

// volatileEmissionIndices selects the final-call trajectory positions of
// emissions from active volatile steering overlays: overlays whose role is
// neither system nor developer, for example the user-role thinker memo.
//
// positions must describe the final provider-bound call. An empty set means the
// request has no volatile emission, so positional accounting needs no exclusion.
// false means active volatile overlays exist but the adaptation evidence located
// none of them; publishing no identity is safer than hashing guessed positions.
func volatileEmissionIndices(positions []conversationprojection.InjectedPosition, snapshot conversationprojection.Snapshot) (map[int]struct{}, bool) {
	volatileOverlays := make(map[string]struct{})
	for _, overlay := range snapshot.Steering {
		if !overlay.Active {
			continue
		}
		role := overlay.Message.Role
		if role == "" {
			role = aipapi.RoleSystem
		}
		if role == aipapi.RoleSystem || role == aipapi.RoleDeveloper {
			continue
		}
		volatileOverlays[overlay.OverlayID] = struct{}{}
	}
	if len(volatileOverlays) == 0 {
		return nil, true
	}
	out := make(map[int]struct{}, len(positions))
	found := false
	for _, position := range positions {
		if _, volatile := volatileOverlays[position.OverlayID]; volatile {
			out[position.TrajectoryIndex] = struct{}{}
			found = true
		}
	}
	if !found {
		return nil, false
	}
	return out, true
}

// adaptedVolatileEmissionIndices resolves volatile emission positions from
// projection evidence. Production uses the positions returned by
// VerifyAdaptationPreservesProjectionWithPositions in the same pass; this
// wrapper exists for focused tests and callers without verification evidence.
func adaptedVolatileEmissionIndices(final, projected aipapi.Call, snapshot conversationprojection.Snapshot, provenance []conversationprojection.OverlayProvenance) (map[int]struct{}, bool) {
	positions, err := conversationprojection.AdaptedInjectedPositions(projected, final, provenance)
	if err != nil {
		return nil, false
	}
	return volatileEmissionIndices(positions, snapshot)
}

// systemPromptLaunchSeqKey stamps the process-owned request launch ordinal on
// the request context. It is unexported so no plugin or frontend can forge the
// chronology the collapse diagnostic relies on.
type systemPromptLaunchSeqKey struct{}

// withSystemPromptLaunchSeq attaches seq to ctx. A nil context stays nil so the
// executor's nil-context contract is unaffected.
func withSystemPromptLaunchSeq(ctx context.Context, seq uint64) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, systemPromptLaunchSeqKey{}, seq)
}

// systemPromptLaunchSeqFromContext returns the launch ordinal attached by the
// executor, or zero when the observation did not travel through an executor
// request (a non-executor producer, a test fixture, or a lost context value).
func systemPromptLaunchSeqFromContext(ctx context.Context) uint64 {
	if ctx == nil {
		return 0
	}
	seq, _ := ctx.Value(systemPromptLaunchSeqKey{}).(uint64)
	return seq
}

// RequestLaunchSequence is the process-owned, strictly increasing source of
// request launch ordinals. The process composition owns one instance and
// injects it into every generation executor, so a reload or an overlapping
// retired generation never restarts the chronology. It is safe for concurrent
// use and carries no request content.
type RequestLaunchSequence struct {
	seq atomic.Uint64
}

// NewRequestLaunchSequence returns an empty process-owned launch sequence.
func NewRequestLaunchSequence() *RequestLaunchSequence {
	return &RequestLaunchSequence{}
}

// Next returns the next launch ordinal. The first call returns 1; zero is
// reserved for "no chronology available".
func (s *RequestLaunchSequence) Next() uint64 {
	if s == nil {
		return 0
	}
	return s.seq.Add(1)
}
