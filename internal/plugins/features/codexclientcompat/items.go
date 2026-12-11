package codexclientcompat

import (
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
)

func compatItemsEnabled(call *aipapi.Call) bool {
	return call != nil && call.HasItemAuthority() &&
		call.Invocation.Operation == aipapi.OperationOpenAIChatCompletions
}

func fallbackCompatBridgeItems(call *aipapi.Call) *compatBridge {
	if call == nil || len(call.Tools) > 0 || !hasStructuredToolTranscriptItems(call.Items) {
		return nil
	}
	for i := range compatBridges {
		if compatBridges[i].marker == openCodeBridgeMarker {
			return &compatBridges[i]
		}
	}
	return nil
}

// filterHarnessItems drops system message items whose text matches the harness
// filter. Enveloped groups are judged as one original message and dropped
// whole, like harness instructions.
func filterHarnessItems(items []aipapi.Item, isHarness func(compatText) bool) ([]aipapi.Item, error) {
	if len(items) == 0 {
		return items, nil
	}
	out := make([]aipapi.Item, 0, len(items))
	for i := 0; i < len(items); {
		end := i + 1
		if env := items[i].MessageEnvelope; env != nil && env.Index == 0 && env.Count > 1 {
			end = min(i+env.Count, len(items))
		}
		if itemGroupRole(items[i]) == aipapi.RoleSystem && allMessageItems(items[i:end]) {
			text, err := readCompatTextItems(items[i:end])
			if err != nil {
				return nil, err
			}
			if isHarness(text) {
				i = end
				continue
			}
		}
		out = append(out, items[i:end]...)
		i = end
	}
	return out, nil
}

func itemGroupRole(item aipapi.Item) aipapi.Role {
	if item.MessageEnvelope != nil && item.MessageEnvelope.Role != "" {
		return item.MessageEnvelope.Role
	}
	return item.Role
}

func allMessageItems(items []aipapi.Item) bool {
	for _, item := range items {
		if item.Kind != aipapi.ItemKindMessage {
			return false
		}
	}
	return len(items) > 0
}

func applyCompatItems(out *aipapi.Call, bridge *compatBridge, receipt *policydecision.DirectiveMutation) error {
	origInstructions, origItems := len(out.Instructions), len(out.Items)
	var err error
	out.Instructions, err = filterHarnessInstructions(out.Instructions, bridge.filter)
	if err != nil {
		return err
	}
	out.Items, err = filterHarnessItems(out.Items, bridge.filter)
	if err != nil {
		return err
	}
	if len(out.Items) != origItems || len(out.Instructions) != origInstructions {
		receipt.PreservesExisting = false
		receipt.PreservesSourceMapping = false
	}
	if bridge.beforeApply != nil {
		receipt.PreservesExisting = false
		receipt.PreservesSourceMapping = false
		if err := bridge.beforeApply(out); err != nil {
			return err
		}
	}
	if len(out.Tools) > 0 || bridge.marker == openCodeBridgeMarker {
		block := bridge.build(out)
		instructions, err := readCompatText(out.Instructions)
		if err != nil {
			return err
		}
		if !instructions.exact[bridge.marker] {
			if !instructions.nonBlank && len(out.Instructions) > 0 {
				receipt.PreservesExisting = false
				receipt.PreservesSourceMapping = false
			}
			appendBridgeInstructions(out, instructions, bridge.marker, block)
			receipt.Emitted = append(receipt.Emitted, policydecision.DirectivePosition{Region: policydecision.DirectiveRegionInstructions, Index: len(out.Instructions) - 1})
		}
		itemsText, err := readCompatTextItems(out.Items)
		if err != nil {
			return err
		}
		if !itemsText.exact[bridge.marker] {
			pos := bridgeInsertIndex(out.Items)
			for i := pos; i < len(out.Items); i++ {
				if isDirectiveItem(out.Items[i]) {
					receipt.Moved = append(receipt.Moved, policydecision.DirectiveMove{
						From: policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: i},
						To:   policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: i + 1},
					})
				}
			}
			receipt.Emitted = append(receipt.Emitted, policydecision.DirectivePosition{Region: policydecision.DirectiveRegionItems, Index: pos})
			bridgeItem := aipapi.Item{
				Kind:   aipapi.ItemKindMessage,
				Role:   aipapi.RoleSystem,
				Status: aipapi.ItemStatusCompleted,
				Content: []aipapi.ContentPart{{
					Kind: aipapi.ContentPartText,
					Text: block,
				}},
			}
			items := make([]aipapi.Item, 0, len(out.Items)+1)
			items = append(items, out.Items[:pos]...)
			items = append(items, bridgeItem)
			items = append(items, out.Items[pos:]...)
			out.Items = items
		}
	}
	return nil
}

// bridgeInsertIndex returns the first position that is not part of a leading
// instructions-origin envelope group: the items counterpart of messages[0].
// Bare leading items (no envelope) are messages-region occurrences.
func bridgeInsertIndex(items []aipapi.Item) int {
	pos := 0
	for pos < len(items) {
		env := items[pos].MessageEnvelope
		if env == nil || env.Origin != aipapi.MessageOriginInstructions {
			break
		}
		if env.Index == 0 && env.Count > 0 {
			pos += env.Count
		} else {
			pos++
		}
	}
	return min(pos, len(items))
}

// isDirectiveItem reports whether an item occurrence carries a directive
// (system/developer message). Only the first fragment of an enveloped group
// is an occurrence; continuation fragments ride with it.
func isDirectiveItem(item aipapi.Item) bool {
	if item.Kind != aipapi.ItemKindMessage {
		return false
	}
	if env := item.MessageEnvelope; env != nil && env.Index > 0 {
		return false
	}
	role := itemGroupRole(item)
	return role == aipapi.RoleSystem || role == aipapi.RoleDeveloper
}
