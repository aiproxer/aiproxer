package acp

import (
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func messageIDForCall(call *aipapi.Call) string {
	return messageIDForCallWithToken(call, stableCallToken)
}

func messageIDForCallWithToken(call *aipapi.Call, token func(*aipapi.Call) string) string {
	if call != nil {
		var id string
		if jsoncodec.Unmarshal(call.Extensions[extMessageIDJSONKey], &id) == nil && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	return "msg_" + token(call)
}

func buildPromptParams(sessionID string, blocks []map[string]any, messageID string) map[string]any {
	p := map[string]any{
		"sessionId": sessionID,
		"prompt":    blocks,
	}
	if strings.TrimSpace(messageID) != "" {
		p["messageId"] = messageID
	}
	return p
}
