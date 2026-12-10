package conversationprojection

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// originalMessageIdentities validates the complete trajectory, not isolated
// result groups: preceding calls supply their correlation context. Only explicit
// complete correspondence enters the source-message identity domain.
func originalMessageIdentities(items []aipapi.Item) (map[int]MessageIdentity, error) {
	var identities map[int]MessageIdentity
	for i := range items {
		if items[i].MessageEnvelope == nil {
			continue
		}
		if identities == nil {
			if err := (aipapi.Call{Items: items}).Validate(); err != nil {
				return nil, err
			}
			identities = make(map[int]MessageIdentity)
		}
		group, ok := originalMessageGroupAtEnd(items, i)
		if !ok {
			continue
		}
		atom, err := originalMessageAtom(group)
		if err != nil {
			continue
		}
		if id, err := HashAtom(atom); err == nil {
			identities[i] = id
		}
	}
	return identities, nil
}

func originalMessageGroupAtEnd(items []aipapi.Item, end int) ([]aipapi.Item, bool) {
	envelope := items[end].MessageEnvelope
	if envelope == nil || envelope.ToolCorrelationUnavailable || envelope.Count <= 0 || envelope.Index != envelope.Count-1 || envelope.Count > end+1 {
		return nil, false
	}
	group := items[end+1-envelope.Count : end+1]
	if len(aipapi.AuthorityOccurrences(aipapi.Call{Items: group})) != len(group) {
		return nil, false
	}
	return group, true
}

// originalMessageAtom derives the pinned v1 atom directly from source items.
// Capability admission belongs to dispatch, not identity. In particular function
// arguments never pass through PartJSON or a legacy-document projector here.
func originalMessageAtom(group []aipapi.Item) (MessageAtomV1, error) {
	atom := MessageAtomV1{Role: group[0].MessageEnvelope.Role}
	for _, item := range group {
		switch item.Kind {
		case aipapi.ItemKindMessage:
			for _, content := range item.Content {
				norm, err := contentPartToNormalized(content)
				if err != nil {
					return MessageAtomV1{}, err
				}
				atom.Content = append(atom.Content, norm)
			}
		case aipapi.ItemKindToolCall:
			if item.ToolCall.CustomTool {
				return MessageAtomV1{}, ErrNonMessageItem
			}
			// v1 identities normalize JSON arguments as documents and opaque
			// arguments as JSON strings, matching the former source identity.
			// This normalization is identity-only; Arguments stays exact text.
			raw := []byte(item.ToolCall.Arguments)
			if !jsoncodec.Valid(raw) {
				raw, _ = jsoncodec.Marshal(item.ToolCall.Arguments)
			}
			canon, err := CanonicalJSON(raw)
			if err != nil {
				return MessageAtomV1{}, err
			}
			atom.Content = append(atom.Content, NormalizedContent{
				Kind: ContentKindJSON, Text: string(canon), JSON: canon,
				Annotation: &NormalizedAnnotation{Type: "json_content", Data: canon},
			})
		case aipapi.ItemKindToolResult:
			result := item.ToolResult
			switch {
			case result.RawOutput || result.CustomOutputLen() > 0:
				// Pinned v1 result atoms consumed the text slot, not the
				// raw JSON slot. Do not change persisted identities here.
				atom.Content = append(atom.Content, NormalizedContent{Kind: ContentKindToolResult})
			case result.OutputLen() > 0 || len(result.Parts) == 0:
				text := result.Output
				if result.OutputBlob != nil {
					text = ""
				}
				atom.Content = append(atom.Content, NormalizedContent{Kind: ContentKindToolResult, Text: normalizeLineEndings(text), blob: result.OutputBlob})
			default:
				for _, part := range result.Parts {
					if part.Kind != aipapi.ContentPartText {
						return MessageAtomV1{}, fmt.Errorf("unsupported original tool result content %q", part.Kind)
					}
					part.Kind = aipapi.ContentPartToolResult
					norm, err := contentPartToNormalized(part)
					if err != nil {
						return MessageAtomV1{}, err
					}
					atom.Content = append(atom.Content, norm)
				}
			}
		default:
			return MessageAtomV1{}, ErrNonMessageItem
		}
	}
	return atom, nil
}
