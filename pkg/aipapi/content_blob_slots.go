package aipapi

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// PartTextBlobAllowed reports whether a Part of kind may carry TextBlob.
func PartTextBlobAllowed(kind PartKind) bool {
	return kind == PartText || kind == PartRefusal || kind == PartToolResult
}

// PartContentBlobAllowed reports whether a Part of kind may carry ContentBlob.
func PartContentBlobAllowed(kind PartKind) bool {
	return kind == PartToolResult
}

// ContentPartTextBlobAllowed reports whether a ContentPart of kind may carry TextBlob.
func ContentPartTextBlobAllowed(kind ContentPartKind) bool {
	return kind == ContentPartText || kind == ContentPartToolResult || kind == ContentPartJSON
}

// BlobSlotValue is one canonical field visited by WalkBlobSlots. Exactly one
// of Text or Raw is non-nil. Name is "Owner.Field". Allowed reports whether
// the owner's kind accepts a blob in the field, and ExactJSON marks raw JSON
// that must be replayed verbatim.
type BlobSlotValue struct {
	Name      string
	Text      *string
	Raw       *jsoncodec.RawMessage
	Blob      **ContentBlob
	Allowed   bool
	ExactJSON bool
}

// WalkBlobSlots visits every blob-capable field in call, including inline-only
// fields. It does not open a blob. The visitor must not retain a pointer after
// it returns.
func WalkBlobSlots(call *Call, visit func(BlobSlotValue) error) error {
	if call == nil {
		return nil
	}
	for _, messages := range [][]Message{call.Instructions, call.Messages} {
		for i := range messages {
			for j := range messages[i].Parts {
				if err := walkPartBlobSlots(&messages[i].Parts[j], visit); err != nil {
					return err
				}
			}
		}
	}
	for i := range call.Items {
		item := &call.Items[i]
		if err := walkContentPartBlobSlots(item.Content, visit); err != nil {
			return err
		}
		if item.ToolResult == nil {
			continue
		}
		result := item.ToolResult
		if err := visit(BlobSlotValue{Name: "ToolResultItem.Output", Text: &result.Output, Blob: &result.OutputBlob, Allowed: true}); err != nil {
			return err
		}
		if err := visit(BlobSlotValue{Name: "ToolResultItem.CustomOutput", Raw: &result.CustomOutput, Blob: &result.CustomOutputBlob, Allowed: true, ExactJSON: true}); err != nil {
			return err
		}
		if err := walkContentPartBlobSlots(result.Parts, visit); err != nil {
			return err
		}
	}
	return nil
}

func walkPartBlobSlots(part *Part, visit func(BlobSlotValue) error) error {
	if err := visit(BlobSlotValue{Name: "Part.Text", Text: &part.Text, Blob: &part.TextBlob, Allowed: PartTextBlobAllowed(part.Kind)}); err != nil {
		return err
	}
	return visit(BlobSlotValue{Name: "Part.Content", Raw: &part.Content, Blob: &part.ContentBlob, Allowed: PartContentBlobAllowed(part.Kind), ExactJSON: part.CustomTool})
}

func walkContentPartBlobSlots(parts []ContentPart, visit func(BlobSlotValue) error) error {
	for i := range parts {
		part := &parts[i]
		values := [...]BlobSlotValue{
			{Name: "ContentPart.Text", Text: &part.Text, Blob: &part.TextBlob, Allowed: ContentPartTextBlobAllowed(part.Kind)},
			{Name: "ContentPart.Refusal", Text: &part.Refusal, Blob: &part.RefusalBlob, Allowed: part.Kind == ContentPartRefusal},
			{Name: "ContentPart.FileData", Text: &part.FileData, Blob: &part.FileDataBlob, Allowed: part.Kind == ContentPartFileRef},
		}
		for _, value := range values {
			if err := visit(value); err != nil {
				return err
			}
		}
	}
	return nil
}

// HasContentBlobs reports whether call holds any ContentBlob handle.
func HasContentBlobs(call Call) bool {
	for _, messages := range [][]Message{call.Instructions, call.Messages} {
		for i := range messages {
			for j := range messages[i].Parts {
				part := &messages[i].Parts[j]
				if part.TextBlob != nil || part.ContentBlob != nil {
					return true
				}
			}
		}
	}
	for i := range call.Items {
		item := &call.Items[i]
		if hasContentPartBlob(item.Content) {
			return true
		}
		if tr := item.ToolResult; tr != nil && (tr.OutputBlob != nil || tr.CustomOutputBlob != nil || hasContentPartBlob(tr.Parts)) {
			return true
		}
	}
	return false
}

func hasContentPartBlob(parts []ContentPart) bool {
	for i := range parts {
		part := &parts[i]
		if part.TextBlob != nil || part.RefusalBlob != nil || part.FileDataBlob != nil {
			return true
		}
	}
	return false
}

func materializeBlobSlot(value BlobSlotValue) error {
	blob := *value.Blob
	if blob == nil {
		return nil
	}
	inline := value.Text != nil && *value.Text != "" || value.Raw != nil && *value.Raw != nil
	if err := checkBlob(blob, inline, value.Allowed); err != nil {
		return fmt.Errorf("read %s: %w", value.Name, err)
	}
	data, err := blob.readAll()
	if err != nil {
		return fmt.Errorf("%s: %w", value.Name, err)
	}
	if len(data) == 0 && value.Name != "Part.Content" {
		data = nil
	}
	if value.Raw != nil {
		*value.Raw = data
	} else {
		*value.Text = string(data)
	}
	*value.Blob = nil
	return nil
}
