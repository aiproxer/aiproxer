package conversationprojection

import "github.com/aiproxer/aiproxer/pkg/aipapi"

func afterOriginalMessageToolResultIndex(items []aipapi.Item, end int) int {
	if end < 0 || end >= len(items) {
		return end
	}
	group, ok := originalMessageGroupAtEnd(items, end)
	if !ok {
		return end
	}
	want := make(map[string]struct{})
	for _, item := range group {
		if item.ToolCall != nil && !item.ToolCall.CustomTool {
			want[item.ToolCall.CallID] = struct{}{}
		}
	}
	last := end
	for j := end + 1; j < len(items); j++ {
		if envelope := items[j].MessageEnvelope; envelope != nil {
			if envelope.Index != 0 || envelope.Count <= 0 || envelope.Count > len(items)-j {
				break
			}
			groupEnd := j + envelope.Count - 1
			answers := false
			for _, item := range items[j : groupEnd+1] {
				if item.Kind == aipapi.ItemKindToolResult && item.ToolResult != nil {
					if _, ok := want[item.ToolResult.CallID]; ok {
						answers = true
					}
				}
			}
			if !answers {
				break
			}
			last, j = groupEnd, groupEnd
			continue
		}
		result := items[j].ToolResult
		if items[j].Kind != aipapi.ItemKindToolResult || result == nil {
			break
		}
		if _, ok := want[result.CallID]; !ok {
			break
		}
		last = j
	}
	return last
}
