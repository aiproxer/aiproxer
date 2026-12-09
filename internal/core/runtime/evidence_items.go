package runtime

import (
	"fmt"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// evidenceItems returns the item trajectory that terminal-decision and pending
// action evidence read. Item-authority calls return aipapi.NormalizedItems
// unchanged.
//
// Message-authority calls (chat-completions) carry prior tool calls as PartJSON
// parts with ToolCallID and ToolName on assistant messages, and prior results as
// tool-role parts. aipapi.NormalizedItems projects those messages to message
// items only, so consumers that look for ItemKindToolCall or ItemKindToolResult
// never see them. This walk emits those parts as tool items at their message
// position and keeps every other part in a message item.
//
// Unlike aipapi.ProjectLegacyToOrderedItems, this walk accepts a legacy
// function_call with no call id. Only payload reads can fail. A call with no
// legacy tool parts keeps its NormalizedItems IDs.
func evidenceItems(call aipapi.Call) ([]aipapi.Item, error) {
	if call.HasItemAuthority() || !hasLegacyToolParts(call) {
		return aipapi.NormalizedItems(call), nil
	}
	var items []aipapi.Item
	seq := 0
	nextID := func(prefix string) string {
		id := fmt.Sprintf("%s-%d", prefix, seq)
		seq++
		return id
	}
	appendMessage := func(role aipapi.Role, parts []aipapi.Part) {
		if len(parts) == 0 {
			return
		}
		item := aipapi.NormalizedItems(aipapi.Call{Messages: []aipapi.Message{{Role: role, Parts: parts}}})[0]
		item.ID = nextID("msg")
		items = append(items, item)
	}
	walk := func(role aipapi.Role, parts []aipapi.Part) error {
		var pending []aipapi.Part
		for _, p := range parts {
			if !isLegacyToolPart(role, p) {
				pending = append(pending, p)
				continue
			}
			appendMessage(role, pending)
			pending = nil
			item, err := legacyToolItem(role, p)
			if err != nil {
				return err
			}
			if item.Kind == aipapi.ItemKindToolCall {
				item.ID = nextID("tool-call")
			} else {
				item.ID = nextID("tool-result")
			}
			items = append(items, item)
		}
		appendMessage(role, pending)
		return nil
	}
	for _, msg := range call.Instructions {
		role := msg.Role
		if role == "" {
			role = aipapi.RoleSystem
		}
		if err := walk(role, msg.Parts); err != nil {
			return nil, err
		}
	}
	for _, msg := range call.Messages {
		if err := walk(msg.Role, msg.Parts); err != nil {
			return nil, err
		}
	}
	return items, nil
}

func hasLegacyToolParts(call aipapi.Call) bool {
	for _, msg := range call.Instructions {
		for _, p := range msg.Parts {
			if isLegacyToolPart(msg.Role, p) {
				return true
			}
		}
	}
	for _, msg := range call.Messages {
		for _, p := range msg.Parts {
			if isLegacyToolPart(msg.Role, p) {
				return true
			}
		}
	}
	return false
}

// isLegacyToolPart reports whether a part is a message-authority tool call on an
// assistant message or a tool result on a tool-role message.
func isLegacyToolPart(role aipapi.Role, p aipapi.Part) bool {
	switch role {
	case aipapi.RoleAssistant:
		return p.Kind == aipapi.PartJSON && p.ToolCallID != "" && p.ToolName != ""
	case aipapi.RoleTool:
		return p.Kind == aipapi.PartToolResult
	default:
		return false
	}
}

// legacyToolItem builds the item for a part isLegacyToolPart accepted. Its ID is
// assigned by the caller. Tool results carry no name, as the chat tool message
// does not carry one.
func legacyToolItem(role aipapi.Role, p aipapi.Part) (aipapi.Item, error) {
	if role == aipapi.RoleTool {
		result := &aipapi.ToolResultItem{CallID: p.ToolCallID, Output: p.Text, OutputBlob: p.TextBlob}
		if p.TextLen() == 0 {
			if p.ContentBlob != nil {
				present, err := legacyRawResultPresent(p.ContentBlob)
				if err != nil {
					return aipapi.Item{}, err
				}
				// Terminal decisions inspect result presence and correlation, not
				// result text. Retain the raw representation without decoding it.
				if present {
					result.Parts = []aipapi.ContentPart{{Kind: aipapi.ContentPartJSON, TextBlob: p.ContentBlob}}
				}
			} else {
				result.Output = legacyToolResultOutput(p.Content)
			}
			result.OutputBlob = nil
		}
		return aipapi.Item{Kind: aipapi.ItemKindToolResult, Status: aipapi.ItemStatusCompleted, ToolResult: result}, nil
	}
	return aipapi.Item{
		Kind:   aipapi.ItemKindToolCall,
		Status: aipapi.ItemStatusCompleted,
		ToolCall: &aipapi.ToolCallItem{
			CallID:    p.ToolCallID,
			Name:      p.ToolName,
			Arguments: string(p.Content),
		},
	}, nil
}

// legacyToolResultOutput returns the text of a chat tool result. A JSON string
// keeps its decoded text, and any other document keeps its bytes.
func legacyToolResultOutput(content jsoncodec.RawMessage) string {
	if len(content) > 0 && content[0] == '"' {
		var s string
		if err := jsoncodec.Unmarshal(content, &s); err == nil {
			return s
		}
	}
	return string(content)
}

// legacyRawResultPresent preserves the presence rule of legacyToolResultOutput
// without constructing its decoded string. The only nonempty raw payload that
// decodes to empty text is a JSON empty string followed by JSON whitespace.
func legacyRawResultPresent(blob *aipapi.ContentBlob) (bool, error) {
	emptyString := true
	var offset int64
	err := blobread.Walk(blob, func(chunk []byte) error {
		if !emptyString {
			return nil
		}
		for _, b := range chunk {
			if offset < 2 {
				emptyString = b == '"'
			} else {
				emptyString = b == ' ' || b == '\t' || b == '\r' || b == '\n'
			}
			if !emptyString {
				break
			}
			offset++
		}
		return nil
	})
	return blob.Len() != 0 && (!emptyString || offset < 2), err
}
