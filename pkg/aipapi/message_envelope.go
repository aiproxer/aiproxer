package aipapi

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"maps"
	"strconv"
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
func messageEnvelopeGroupID(msg Message, origin MessageOrigin) string {
	h := sha256.New()
	atom := func(values ...string) {
		for _, value := range values {
			var size [8]byte
			binary.BigEndian.PutUint64(size[:], uint64(len(value)))
			_, _ = h.Write(size[:])
			_, _ = io.WriteString(h, value)
		}
	}
	atom("message-envelope-v1", string(origin), string(msg.Role), strconv.Itoa(len(msg.Parts)))
	if msg.Name == nil {
		atom("nil")
	} else {
		atom("name", *msg.Name)
	}
	for _, part := range msg.Parts {
		text, content := part.TextSHA256(), part.ContentSHA256()
		atom(string(part.Kind), string(text[:]), string(content[:]), string(part.ChatRefusalContent),
			part.ImageRef, part.ImageMIME, part.FileRef, part.FileMIME, part.FileName,
			part.ToolCallID, part.ToolName, strconv.FormatBool(part.CustomTool), part.ProviderToolItemID)
		if r := part.Reasoning; r != nil {
			atom("reasoning", string(r.Dialect), r.Text, r.Signature, string(r.Opaque),
				string(r.Summary), strconv.FormatBool(r.SummaryPresent),
				string(r.Content), strconv.FormatBool(r.ContentPresent),
				string(r.EncryptedContent), strconv.FormatBool(r.EncryptedContentPresent))
		} else {
			atom("nil")
		}
	}
	return fmt.Sprintf("message-v1:%x", h.Sum(nil))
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
