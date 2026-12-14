package source

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// A predecessor watermark can name original messages rather than their marked
// expansion. Only an exact inverse-restored prefix proves that index domain.
func restoredWatermarkPrefix(call aipapi.Call, previous HighWatermark) ([]aipapi.Item, hash.Hash, error) {
	marked := false
	for _, item := range call.Items {
		marked = marked || item.MessageEnvelope != nil
		if item.ToolCall != nil && item.ToolCall.CustomTool && item.ToolCall.CustomArgumentJSON == "" {
			return nil, nil, nil
		}
		if result := item.ToolResult; result != nil && (result.CustomOutput != nil || result.CustomOutputBlob != nil) {
			return nil, nil, nil
		}
	}
	if !marked {
		return nil, nil, nil
	}
	items, ok := orderedRestoredItems(call)
	if !ok {
		return nil, nil, nil
	}
	if previous.ItemCount <= 0 || previous.ItemCount > len(items) {
		return nil, nil, nil
	}
	h := sha256.New()
	if err := appendItemsDigest(h, items[:previous.ItemCount]); err != nil {
		return nil, nil, err
	}
	if hex.EncodeToString(h.Sum(nil)) != previous.Digest {
		return nil, nil, nil
	}
	return items, h, nil
}

// orderedRestoredItems expands the ordered enveloped items directly into
// the predecessor message domain: one message item per original instruction
// (inst-%d, empty role defaults to system), then one per original message
// (msg-%d), folding each marked group back into a single item. It mirrors
// the checked legacy-view round trip it replaced, including its gates and
// lossy part conversions, so previously issued watermark digests stay
// byte-identical; any unrepresentable input reports ok=false and the
// caller fails closed (no restore).
func orderedRestoredItems(call aipapi.Call) ([]aipapi.Item, bool) {
	if !call.HasItemAuthority() || len(call.SemanticExtensions) > 0 {
		return nil, false
	}
	if err := call.Validate(); err != nil {
		return nil, false
	}
	var instructions []aipapi.Item
	for _, msg := range call.Instructions {
		instructions = append(instructions, aipapi.Item{
			Kind:    aipapi.ItemKindMessage,
			Status:  aipapi.ItemStatusCompleted,
			Role:    msg.Role,
			Content: messagePartsToContentParts(msg.Parts),
		})
	}
	var messages []aipapi.Item
	inLeadingInstructions := len(call.Instructions) == 0
	for _, item := range call.Items {
		role, parts, ok := orderedItemParts(item)
		if !ok {
			return nil, false
		}
		envelope := item.MessageEnvelope
		toInstructions := false
		if envelope != nil {
			role = envelope.Role
			toInstructions = envelope.Origin == aipapi.MessageOriginInstructions
		} else if inLeadingInstructions && (role == aipapi.RoleSystem || role == aipapi.RoleDeveloper) {
			toInstructions = true
		}
		destination := &messages
		if toInstructions {
			destination = &instructions
		} else {
			inLeadingInstructions = false
		}
		if envelope != nil && envelope.Index > 0 {
			if len(*destination) == 0 {
				return nil, false
			}
			last := &(*destination)[len(*destination)-1]
			last.Content = append(last.Content, parts...)
			continue
		}
		*destination = append(*destination, aipapi.Item{
			Kind:    aipapi.ItemKindMessage,
			Status:  aipapi.ItemStatusCompleted,
			Role:    role,
			Content: parts,
		})
	}
	items := make([]aipapi.Item, 0, len(instructions)+len(messages))
	for i, item := range instructions {
		item.ID = fmt.Sprintf("inst-%d", i)
		if item.Role == "" {
			item.Role = aipapi.RoleSystem
		}
		items = append(items, item)
	}
	for i, item := range messages {
		item.ID = fmt.Sprintf("msg-%d", i)
		items = append(items, item)
	}
	return items, true
}

// orderedItemParts converts one ordered item into the content parts its
// original message carried in the predecessor domain, applying the same
// representability gates (empty legacy target) and lossy conversions as
// the legacy-view projection did.
func orderedItemParts(item aipapi.Item) (aipapi.Role, []aipapi.ContentPart, bool) {
	if item.Phase != "" {
		return "", nil, false
	}
	if item.Reasoning != nil && item.Reasoning.Reasoning != nil {
		return "", nil, false
	}
	for _, cp := range item.Content {
		switch cp.Kind {
		case aipapi.ContentPartVideoRef, aipapi.ContentPartExtension, aipapi.ContentPartAnnotation,
			aipapi.ContentPartAssistantRef, aipapi.ContentPartRefusal, aipapi.ContentPartSummary:
			return "", nil, false
		case aipapi.ContentPartReasoning:
			if cp.Reasoning != nil {
				return "", nil, false
			}
		}
	}
	switch item.Kind {
	case aipapi.ItemKindMessage:
		parts := make([]aipapi.ContentPart, 0, len(item.Content))
		for _, cp := range item.Content {
			part, ok := orderedContentPart(cp)
			if !ok {
				return "", nil, false
			}
			parts = append(parts, part)
		}
		return item.Role, parts, true
	case aipapi.ItemKindToolCall:
		if item.ToolCall == nil {
			return "", nil, false
		}
		tc := item.ToolCall
		var arguments string
		if tc.CustomTool {
			if tc.CustomArgumentJSON != "" {
				arguments = tc.CustomArgumentJSON
			} else {
				encoded, err := jsoncodec.Marshal(tc.Arguments)
				if err != nil {
					return "", nil, false
				}
				arguments = string(encoded)
			}
		} else if !jsoncodec.Valid(jsoncodec.RawMessage(tc.Arguments)) {
			return "", nil, false
		} else {
			arguments = tc.Arguments
		}
		return aipapi.RoleAssistant, []aipapi.ContentPart{jsonContentPart(arguments)}, true
	case aipapi.ItemKindToolResult:
		if item.ToolResult == nil {
			return "", nil, false
		}
		tr := item.ToolResult
		if tr.CustomOutputLen() > 0 {
			return "", nil, false
		}
		if tr.RawOutput {
			return aipapi.RoleTool, []aipapi.ContentPart{{Kind: aipapi.ContentPartToolResult}}, true
		}
		if tr.OutputLen() > 0 || len(tr.Parts) == 0 {
			return aipapi.RoleTool, []aipapi.ContentPart{{Kind: aipapi.ContentPartToolResult, Text: tr.Output, TextBlob: tr.OutputBlob}}, true
		}
		parts := make([]aipapi.ContentPart, 0, len(tr.Parts))
		for _, cp := range tr.Parts {
			if cp.Kind != aipapi.ContentPartText {
				return "", nil, false
			}
			parts = append(parts, aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: cp.Text, TextBlob: cp.TextBlob})
		}
		return aipapi.RoleTool, parts, true
	default:
		return "", nil, false
	}
}

func orderedContentPart(cp aipapi.ContentPart) (aipapi.ContentPart, bool) {
	switch cp.Kind {
	case aipapi.ContentPartText:
		return aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: cp.Text, TextBlob: cp.TextBlob}, true
	case aipapi.ContentPartImageRef:
		var ann *aipapi.AnnotationPart
		if cp.Annotation != nil && len(cp.Annotation.Data) > 0 {
			ann = &aipapi.AnnotationPart{Type: "image_detail", Data: append(jsoncodec.RawMessage(nil), cp.Annotation.Data...)}
		}
		return aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: cp.ImageRef, ImageMIME: cp.ImageMIME, Annotation: ann}, true
	case aipapi.ContentPartFileRef:
		if cp.FileRef == "" {
			return aipapi.ContentPart{}, false
		}
		return aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: cp.FileRef, FileMIME: cp.FileMIME, FileName: cp.FileName}, true
	case aipapi.ContentPartReasoning:
		return aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: cp.Reasoning}, true
	case aipapi.ContentPartJSON:
		text := cp.Text
		if cp.TextBlob != nil {
			data, err := blobread.Read(cp.TextBlob, aipapi.MaxPartJSONBytes)
			if err != nil {
				return aipapi.ContentPart{}, false
			}
			text = string(data)
		}
		return jsonContentPart(text), true
	case aipapi.ContentPartToolResult:
		return aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: cp.Text, TextBlob: cp.TextBlob}, true
	default:
		return aipapi.ContentPart{}, false
	}
}

func jsonContentPart(text string) aipapi.ContentPart {
	var ann *aipapi.AnnotationPart
	if len(text) > 0 {
		ann = &aipapi.AnnotationPart{Type: "json_content", Data: append(jsoncodec.RawMessage(nil), text...)}
	}
	return aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: text, Annotation: ann}
}

// messagePartsToContentParts converts legacy message parts (the
// Instructions field) exactly as the predecessor trajectory derivation did.
func messagePartsToContentParts(parts []aipapi.Part) []aipapi.ContentPart {
	out := make([]aipapi.ContentPart, 0, len(parts))
	for _, p := range parts {
		switch p.Kind {
		case aipapi.PartText:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: p.Text, TextBlob: p.TextBlob})
		case aipapi.PartRefusal:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartRefusal, Refusal: p.Text, RefusalBlob: p.TextBlob, ChatRefusalContent: p.ChatRefusalContent})
		case aipapi.PartImageRef:
			var ann *aipapi.AnnotationPart
			if len(p.Content) > 0 {
				ann = &aipapi.AnnotationPart{Type: "image_detail", Data: p.Content}
			}
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartImageRef, ImageRef: p.ImageRef, ImageMIME: p.ImageMIME, Annotation: ann})
		case aipapi.PartFileRef:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartFileRef, FileRef: p.FileRef, FileMIME: p.FileMIME, FileName: p.FileName})
		case aipapi.PartReasoning:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartReasoning, Reasoning: p.Reasoning})
		case aipapi.PartToolResult:
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartToolResult, Text: p.Text, TextBlob: p.TextBlob})
		case aipapi.PartJSON:
			var ann *aipapi.AnnotationPart
			if len(p.Content) > 0 {
				ann = &aipapi.AnnotationPart{Type: "json_content", Data: p.Content}
			}
			out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartJSON, Text: string(p.Content), Annotation: ann})
		default:
			if p.Text != "" {
				out = append(out, aipapi.ContentPart{Kind: aipapi.ContentPartText, Text: p.Text})
			}
		}
	}
	return out
}
