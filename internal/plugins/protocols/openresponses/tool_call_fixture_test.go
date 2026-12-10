package openresponses

import "github.com/aiproxer/aiproxer/pkg/aipapi"

func toolCallFixture(callID, name string, arguments []byte) *aipapi.ToolCallItem {
	return &aipapi.ToolCallItem{CallID: callID, Name: name, Arguments: string(arguments)}
}
