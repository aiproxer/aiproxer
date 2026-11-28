package product

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/aiproxer/aiproxer/connector-support/acp"
)

// codebuddyServerRequestHandler answers inbound JSON-RPC requests from the
// CLI. Permission IDs are opaque values supplied by the agent, so selection is
// always by advertised kind, never by a hardcoded id.
type codebuddyServerRequestHandler struct {
	autoAccept bool
}

func (h *codebuddyServerRequestHandler) HandleServerRequest(_ context.Context, method string, _ json.RawMessage, params json.RawMessage) (any, error) {
	switch method {
	case "session/request_permission":
		return respondToPermissionRequest(params, h.autoAccept), nil
	default:
		return nil, fmt.Errorf("method not handled: %s", method)
	}
}

func respondToPermissionRequest(params json.RawMessage, autoAccept bool) any {
	cancelled := map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	var request struct {
		Options []struct {
			ID   string `json:"optionId"`
			Kind string `json:"kind"`
		} `json:"options"`
	}
	if json.Unmarshal(params, &request) != nil {
		return cancelled
	}
	kind := "reject_once"
	if autoAccept {
		kind = "allow_once"
	}
	seen := make(map[string]bool, len(request.Options))
	var selected string
	for _, option := range request.Options {
		if option.ID == "" || seen[option.ID] {
			return cancelled
		}
		seen[option.ID] = true
		if option.Kind == kind {
			if selected != "" {
				return cancelled
			}
			selected = option.ID
		}
	}
	if selected == "" {
		return cancelled
	}
	if autoAccept {
		return acp.AutoApprovePermissionRequest(params)
	}
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": selected}}
}
