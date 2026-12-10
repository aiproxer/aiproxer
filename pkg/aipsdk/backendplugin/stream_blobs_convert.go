package backendplugin

import (
	"fmt"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

var invocationBlobPlaneFromProto = map[backendpluginv1.InvocationBlobPlane]InvocationBlobPlane{
	backendpluginv1.InvocationBlobPlane_INVOCATION_BLOB_PLANE_INSTRUCTION:             InvocationBlobPlaneInstruction,
	backendpluginv1.InvocationBlobPlane_INVOCATION_BLOB_PLANE_MESSAGE:                 InvocationBlobPlaneMessage,
	backendpluginv1.InvocationBlobPlane_INVOCATION_BLOB_PLANE_ITEM_CONTENT:            InvocationBlobPlaneItemContent,
	backendpluginv1.InvocationBlobPlane_INVOCATION_BLOB_PLANE_ITEM_TOOL_RESULT_OUTPUT: InvocationBlobPlaneItemToolResultOut,
	backendpluginv1.InvocationBlobPlane_INVOCATION_BLOB_PLANE_ITEM_TOOL_RESULT_PART:   InvocationBlobPlaneItemToolResultPart,
}

var invocationBlobPlaneToProto = map[InvocationBlobPlane]backendpluginv1.InvocationBlobPlane{
	InvocationBlobPlaneInstruction:        backendpluginv1.InvocationBlobPlane_INVOCATION_BLOB_PLANE_INSTRUCTION,
	InvocationBlobPlaneMessage:            backendpluginv1.InvocationBlobPlane_INVOCATION_BLOB_PLANE_MESSAGE,
	InvocationBlobPlaneItemContent:        backendpluginv1.InvocationBlobPlane_INVOCATION_BLOB_PLANE_ITEM_CONTENT,
	InvocationBlobPlaneItemToolResultOut:  backendpluginv1.InvocationBlobPlane_INVOCATION_BLOB_PLANE_ITEM_TOOL_RESULT_OUTPUT,
	InvocationBlobPlaneItemToolResultPart: backendpluginv1.InvocationBlobPlane_INVOCATION_BLOB_PLANE_ITEM_TOOL_RESULT_PART,
}

var invocationBlobFieldFromProto = map[backendpluginv1.InvocationBlobField]InvocationBlobField{
	backendpluginv1.InvocationBlobField_INVOCATION_BLOB_FIELD_TEXT:           InvocationBlobFieldText,
	backendpluginv1.InvocationBlobField_INVOCATION_BLOB_FIELD_REFUSAL:        InvocationBlobFieldRefusal,
	backendpluginv1.InvocationBlobField_INVOCATION_BLOB_FIELD_FILE_DATA:      InvocationBlobFieldFileData,
	backendpluginv1.InvocationBlobField_INVOCATION_BLOB_FIELD_OUTPUT:         InvocationBlobFieldOutput,
	backendpluginv1.InvocationBlobField_INVOCATION_BLOB_FIELD_TOOL_ARGS_JSON: InvocationBlobFieldToolArgsJSON,
}

var invocationBlobFieldToProto = map[InvocationBlobField]backendpluginv1.InvocationBlobField{
	InvocationBlobFieldText:         backendpluginv1.InvocationBlobField_INVOCATION_BLOB_FIELD_TEXT,
	InvocationBlobFieldRefusal:      backendpluginv1.InvocationBlobField_INVOCATION_BLOB_FIELD_REFUSAL,
	InvocationBlobFieldFileData:     backendpluginv1.InvocationBlobField_INVOCATION_BLOB_FIELD_FILE_DATA,
	InvocationBlobFieldOutput:       backendpluginv1.InvocationBlobField_INVOCATION_BLOB_FIELD_OUTPUT,
	InvocationBlobFieldToolArgsJSON: backendpluginv1.InvocationBlobField_INVOCATION_BLOB_FIELD_TOOL_ARGS_JSON,
}

func invocationBlobsFromProto(in []*backendpluginv1.InvocationBlob) ([]InvocationBlob, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]InvocationBlob, 0, len(in))
	for i, p := range in {
		if p == nil {
			return nil, fmt.Errorf("%w: blobs[%d] is nil", ErrInvalidInvocation, i)
		}
		plane, ok := invocationBlobPlaneFromProto[p.GetSlot().GetPlane()]
		if !ok {
			return nil, fmt.Errorf("%w: blobs[%d] has an unknown plane", ErrInvalidInvocation, i)
		}
		field, ok := invocationBlobFieldFromProto[p.GetSlot().GetField()]
		if !ok {
			return nil, fmt.Errorf("%w: blobs[%d] has an unknown field", ErrInvalidInvocation, i)
		}
		digest := p.GetSha256()
		if len(digest) != 32 {
			return nil, fmt.Errorf("%w: blobs[%d] digest must be 32 bytes", ErrInvalidInvocation, i)
		}
		var sum [32]byte
		copy(sum[:], digest)
		out = append(out, InvocationBlob{
			ID:     p.GetId(),
			Length: p.GetLength(),
			SHA256: sum,
			Slot: InvocationBlobSlot{
				Plane:     plane,
				ItemIndex: p.GetSlot().GetItemIndex(),
				PartIndex: p.GetSlot().GetPartIndex(),
				Field:     field,
			},
		})
	}
	return out, nil
}

func invocationBlobsToProto(in []InvocationBlob) ([]*backendpluginv1.InvocationBlob, error) {
	out := make([]*backendpluginv1.InvocationBlob, 0, len(in))
	for i, blob := range in {
		plane, ok := invocationBlobPlaneToProto[blob.Slot.Plane]
		if !ok {
			return nil, fmt.Errorf("%w: blobs[%d] has an unknown plane", ErrInvalidInvocation, i)
		}
		field, ok := invocationBlobFieldToProto[blob.Slot.Field]
		if !ok {
			return nil, fmt.Errorf("%w: blobs[%d] has an unknown field", ErrInvalidInvocation, i)
		}
		out = append(out, &backendpluginv1.InvocationBlob{
			Id:     blob.ID,
			Length: blob.Length,
			Sha256: append([]byte(nil), blob.SHA256[:]...),
			Slot: &backendpluginv1.InvocationBlobSlot{
				Plane:     plane,
				ItemIndex: blob.Slot.ItemIndex,
				PartIndex: blob.Slot.PartIndex,
				Field:     field,
			},
		})
	}
	return out, nil
}

func blobChunkFromProto(p *backendpluginv1.InvocationBlobChunk) *InvocationBlobChunk {
	if p == nil {
		return nil
	}
	return &InvocationBlobChunk{
		ID:     p.GetId(),
		Offset: p.GetOffset(),
		Data:   append([]byte(nil), p.GetData()...),
		Final:  p.GetFinal(),
		Abort:  p.GetAbort(),
	}
}

func blobChunkToProto(c *InvocationBlobChunk) *backendpluginv1.InvocationBlobChunk {
	if c == nil {
		return nil
	}
	return &backendpluginv1.InvocationBlobChunk{
		Id:     c.ID,
		Offset: c.Offset,
		Data:   append([]byte(nil), c.Data...),
		Final:  c.Final,
		Abort:  c.Abort,
	}
}

func validateBlobChunk(c InvocationBlobChunk) error {
	if c.ID == "" || len(c.ID) > aipapi.MaxRefStringBytes {
		return ErrInvalidInvocation
	}
	if c.Abort {
		if c.Final || len(c.Data) != 0 {
			return ErrInvalidFrame
		}
		return nil
	}
	if uint64(len(c.Data)) > DefaultStreamedBlobChunkBytes {
		return ErrOversizedMessage
	}
	if c.Final && len(c.Data) == 0 {
		return nil
	}
	if len(c.Data) == 0 {
		return ErrInvalidFrame
	}
	return nil
}
