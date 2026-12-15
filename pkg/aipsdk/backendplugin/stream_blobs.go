package backendplugin

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// BlobStreamingNegotiated reports whether both peers selected the additive
// descriptor/chunked spill transfer path.
func BlobStreamingNegotiated(neg Negotiation) bool {
	return neg.Compatible &&
		neg.NegotiatedMinor >= ProtocolMinorStreamingBlobs &&
		slices.Contains(neg.EnabledFeatures, FeatureStreamingBlobs)
}

// RawToolResultNegotiated reports whether both peers selected the
// raw_output carrier for tool-result items.
func RawToolResultNegotiated(neg Negotiation) bool {
	return neg.Compatible &&
		neg.NegotiatedMinor >= ProtocolMinorRawToolResult &&
		slices.Contains(neg.EnabledFeatures, FeatureRawToolResult)
}

// PlanBlobTransfer returns the complete bounded Execute transfer plan, or
// nil when the peer or any payload requires the materialized path.
func PlanBlobTransfer(neg Negotiation, call aipapi.Call) []InvocationBlob {
	if !BlobStreamingNegotiated(neg) {
		return nil
	}
	var blobs []InvocationBlob
	var total uint64
	add := func(blob *aipapi.ContentBlob, slot InvocationBlobSlot) bool {
		if blob == nil {
			return true
		}
		length := uint64(blob.Len())
		if length > DefaultMaxStreamedBlobBytes || length > DefaultMaxStreamedInvocationBytes-total || len(blobs) >= DefaultMaxStreamedBlobsPerInvocation {
			return false
		}
		total += length
		blobs = append(blobs, InvocationBlob{ID: strconv.Itoa(len(blobs)), Length: length, SHA256: blob.SHA256(), Slot: slot, Source: blob})
		return true
	}
	for mi, message := range call.Instructions {
		for pi, part := range message.Parts {
			slot := InvocationBlobSlot{Plane: InvocationBlobPlaneInstruction, ItemIndex: uint32(mi), PartIndex: uint32(pi)}
			if !add(part.TextBlob, withBlobField(slot, InvocationBlobFieldText)) || !add(part.ContentBlob, withBlobField(slot, InvocationBlobFieldToolArgsJSON)) {
				return nil
			}
		}
	}
	addParts := func(parts []aipapi.ContentPart, slot InvocationBlobSlot) bool {
		for pi, part := range parts {
			slot.PartIndex = uint32(pi)
			if !add(part.TextBlob, withBlobField(slot, InvocationBlobFieldText)) || !add(part.RefusalBlob, withBlobField(slot, InvocationBlobFieldRefusal)) || !add(part.FileDataBlob, withBlobField(slot, InvocationBlobFieldFileData)) {
				return false
			}
		}
		return true
	}
	for ii, item := range call.Items {
		index := uint32(ii)
		if !addParts(item.Content, InvocationBlobSlot{Plane: InvocationBlobPlaneItemContent, ItemIndex: index}) {
			return nil
		}
		if result := item.ToolResult; result != nil {
			if result.CustomOutputBlob != nil || !add(result.OutputBlob, InvocationBlobSlot{Plane: InvocationBlobPlaneItemToolResultOut, ItemIndex: index, Field: InvocationBlobFieldOutput}) || !addParts(result.Parts, InvocationBlobSlot{Plane: InvocationBlobPlaneItemToolResultPart, ItemIndex: index}) {
				return nil
			}
		}
	}
	return blobs
}

func withBlobField(slot InvocationBlobSlot, field InvocationBlobField) InvocationBlobSlot {
	slot.Field = field
	return slot
}

type invocationBlobIndex map[InvocationBlobSlot]func([]byte)

func (idx invocationBlobIndex) covers(slot InvocationBlobSlot) bool {
	_, ok := idx[slot]
	return ok
}

func (idx invocationBlobIndex) coversField(base InvocationBlobSlot, field InvocationBlobField) bool {
	return idx.covers(withBlobField(base, field))
}

// invocationBlobIndexFor validates the descriptor list and returns the pending
// slot set used by wire validation.
func invocationBlobIndexFor(inv Invocation) (invocationBlobIndex, error) {
	if len(inv.Blobs) == 0 {
		return nil, nil
	}
	if len(inv.Blobs) > DefaultMaxStreamedBlobsPerInvocation {
		return nil, fmt.Errorf("%w: too many streamed blobs", ErrOversizedMessage)
	}
	index := make(invocationBlobIndex, len(inv.Blobs))
	seenID := make(map[string]struct{}, len(inv.Blobs))
	var total uint64
	for i, blob := range inv.Blobs {
		if strings.TrimSpace(blob.ID) == "" || blob.ID != strings.TrimSpace(blob.ID) {
			return nil, fmt.Errorf("%w: blobs[%d] id is invalid", ErrInvalidInvocation, i)
		}
		if _, dup := seenID[blob.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate blob id", ErrInvalidInvocation)
		}
		seenID[blob.ID] = struct{}{}
		if blob.Length > DefaultMaxStreamedBlobBytes {
			return nil, fmt.Errorf("%w: blobs[%d] length exceeds the streaming bound", ErrOversizedMessage, i)
		}
		if total > DefaultMaxStreamedInvocationBytes-blob.Length {
			return nil, fmt.Errorf("%w: streamed invocation exceeds the aggregate bound", ErrOversizedMessage)
		}
		total += blob.Length
		if index.covers(blob.Slot) {
			return nil, fmt.Errorf("%w: duplicate blob slot", ErrInvalidInvocation)
		}
		apply, err := lookupInvocationBlobSlot(&inv, blob.Slot)
		if err != nil {
			return nil, err
		}
		index[blob.Slot] = apply
	}
	return index, nil
}

// lookupInvocationBlobSlot binds a descriptor to its empty DTO field.
func lookupInvocationBlobSlot(inv *Invocation, slot InvocationBlobSlot) (func([]byte), error) {
	switch slot.Plane {
	case InvocationBlobPlaneInstruction:
		messages := inv.Instructions
		if uint64(slot.ItemIndex) >= uint64(len(messages)) || uint64(slot.PartIndex) >= uint64(len(messages[slot.ItemIndex].Parts)) {
			return nil, fmt.Errorf("%w: blob slot message part index is out of range", ErrInvalidInvocation)
		}
		part := &messages[slot.ItemIndex].Parts[slot.PartIndex]
		switch slot.Field {
		case InvocationBlobFieldText:
			return bindTextBlob(&part.Text)
		case InvocationBlobFieldToolArgsJSON:
			if part.ToolArgsJSON.State() != RawJSONAbsent {
				return nil, fmt.Errorf("%w: blob slot is already populated", ErrInvalidInvocation)
			}
			return func(data []byte) { part.ToolArgsJSON = RawJSON{state: RawJSONValue, data: data} }, nil
		}
	case InvocationBlobPlaneItemContent, InvocationBlobPlaneItemToolResultPart, InvocationBlobPlaneItemToolResultOut:
		if uint64(slot.ItemIndex) >= uint64(len(inv.Items)) {
			return nil, fmt.Errorf("%w: blob slot item index is out of range", ErrInvalidInvocation)
		}
		item := &inv.Items[slot.ItemIndex]
		parts := item.Content
		if slot.Plane != InvocationBlobPlaneItemContent {
			if item.ToolResult == nil {
				return nil, fmt.Errorf("%w: blob slot tool result is missing", ErrInvalidInvocation)
			}
			if slot.Plane == InvocationBlobPlaneItemToolResultOut {
				if slot.Field == InvocationBlobFieldOutput && slot.PartIndex == 0 {
					return bindTextBlob(&item.ToolResult.Output)
				}
				break
			}
			parts = item.ToolResult.StructuredParts
		}
		if uint64(slot.PartIndex) >= uint64(len(parts)) {
			return nil, fmt.Errorf("%w: blob slot part index is out of range", ErrInvalidInvocation)
		}
		part := &parts[slot.PartIndex]
		switch slot.Field {
		case InvocationBlobFieldText:
			if part.Kind == PartKindText || part.Kind == PartKindJSON || part.Kind == PartKindToolResult {
				return bindTextBlob(&part.Text)
			}
		case InvocationBlobFieldRefusal:
			if part.Kind == PartKindRefusal {
				return bindTextBlob(&part.Refusal)
			}
		case InvocationBlobFieldFileData:
			if part.Kind == PartKindFileRef {
				return bindTextBlob(&part.FileData)
			}
		}
	}
	return nil, fmt.Errorf("%w: invalid blob slot", ErrInvalidInvocation)
}

func bindTextBlob(target **string) (func([]byte), error) {
	if *target != nil && **target != "" {
		return nil, fmt.Errorf("%w: blob slot is already populated", ErrInvalidInvocation)
	}
	return func(data []byte) { text := string(data); *target = &text }, nil
}

type blobTransferCanceled struct{ reason CancelReason }

func (blobTransferCanceled) Error() string { return context.Canceled.Error() }
func (blobTransferCanceled) Unwrap() error { return context.Canceled }

// ResolveStreamedInvocation consumes chunk frames for every descriptor in inv
// and fills the canonical slots in descriptor order. It verifies offsets,
// declared lengths, chunk bounds and SHA-256 before clearing inv.Blobs.
//
// A CANCEL frame during the transfer wraps context.Canceled: no upstream
// request was opened. Any structural or integrity failure returns an error that
// wraps ErrStreamedBlobCorrupt or ErrStreamedBlobTransfer and never includes
// payload bytes.
func ResolveStreamedInvocation(stream ExecuteStream, inv *Invocation) error {
	if stream == nil || inv == nil {
		return ErrInvalidInvocation
	}
	if len(inv.Blobs) == 0 {
		return nil
	}
	index, err := invocationBlobIndexFor(*inv)
	if err != nil {
		return err
	}
	for i := range inv.Blobs {
		blob := &inv.Blobs[i]
		var data []byte
		if blob.Length > 0 {
			data = make([]byte, int(blob.Length))
		}
		var offset uint64
		for {
			if err := stream.Context().Err(); err != nil {
				return err
			}
			frame, err := stream.Recv()
			if err != nil {
				if ctxErr := stream.Context().Err(); ctxErr != nil {
					return ctxErr
				}
				return fmt.Errorf("%w: stream ended during blob transfer", ErrStreamedBlobTransfer)
			}
			switch frame.Kind {
			case ClientFrameCancel:
				if err := frame.ValidateShape(); err != nil {
					return err
				}
				return blobTransferCanceled{reason: frame.CancelReason}
			case ClientFrameBlobChunk:
			default:
				return fmt.Errorf("%w: unexpected frame during blob transfer", ErrStreamedBlobTransfer)
			}
			chunk := frame.BlobChunk
			if chunk == nil || chunk.ID != blob.ID {
				return fmt.Errorf("%w: chunk identity mismatch", ErrStreamedBlobCorrupt)
			}
			if chunk.Abort {
				return fmt.Errorf("%w: peer aborted the transfer", ErrStreamedBlobTransfer)
			}
			if uint64(len(chunk.Data)) > DefaultStreamedBlobChunkBytes {
				return fmt.Errorf("%w: chunk exceeds the streaming bound", ErrOversizedMessage)
			}
			if chunk.Offset != offset {
				return fmt.Errorf("%w: chunk offset mismatch", ErrStreamedBlobCorrupt)
			}
			if uint64(len(chunk.Data)) > blob.Length-offset {
				return fmt.Errorf("%w: chunk overruns the declared length", ErrStreamedBlobCorrupt)
			}
			if len(chunk.Data) == 0 && !chunk.Final {
				return fmt.Errorf("%w: empty chunk without progress", ErrStreamedBlobCorrupt)
			}
			copy(data[offset:], chunk.Data)
			offset += uint64(len(chunk.Data))
			if !chunk.Final {
				continue
			}
			if offset != blob.Length {
				return fmt.Errorf("%w: final length mismatch", ErrStreamedBlobCorrupt)
			}
			if digest := sha256.Sum256(data); digest != blob.SHA256 {
				return fmt.Errorf("%w: digest mismatch", ErrStreamedBlobCorrupt)
			}
			index[blob.Slot](data)
			break
		}
	}
	inv.Blobs = nil
	return nil
}
