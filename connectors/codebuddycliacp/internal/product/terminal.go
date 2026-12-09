package product

import (
	"errors"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

type terminalFailure struct {
	code    backendplugin.ErrorCode
	message string
}

func (e terminalFailure) Error() string { return e.message }

func (e terminalFailure) TerminalPluginError() *backendplugin.PluginError {
	return &backendplugin.PluginError{Code: e.code, Message: e.message}
}

const (
	codeAuthRequired = -32000
	codeQuotaReached = -32003
)

func classifyCodeBuddyRPC(err error) error {
	var rpc *acp.RPCError
	if !errors.As(err, &rpc) {
		return err
	}
	switch rpc.Code {
	case codeAuthRequired, 401:
		return terminalFailure{backendplugin.ErrorCodeUnauthenticated, "CodeBuddy authentication required; check the local CLI login"}
	case codeQuotaReached, 429:
		return terminalFailure{backendplugin.ErrorCodeResourceExhausted, "CodeBuddy usage or rate limit reached"}
	default:
		return err
	}
}

func (*codebuddySpec) TerminalRPCError(rpc *acp.RPCError) error {
	err := classifyCodeBuddyRPC(rpc)
	if err == rpc {
		return terminalFailure{backendplugin.ErrorCodeInternal, "CodeBuddy could not complete the turn; check CLI login and model availability"}
	}
	return err
}

type codebuddyError struct {
	Code int
	Data struct {
		Category    string
		StatusCode  int
		QuotaExceed map[string]jsoncodec.RawMessage
	}
}

func (*codebuddySpec) TerminalResultError(result map[string]any) error {
	reason, _ := result["stopReason"].(string)
	switch reason {
	case "end_turn", "max_tokens", "max_turn_requests", "refusal", "cancelled":
	default:
		return terminalFailure{backendplugin.ErrorCodeInternal, "CodeBuddy returned an invalid prompt stop reason"}
	}

	meta, _ := result["_meta"].(map[string]any)
	outcome, _ := meta["codebuddy.ai/outcome"].(string)
	if outcome == "PERMISSION_DENIED" {
		return terminalFailure{backendplugin.ErrorCodePermissionDenied, "CodeBuddy permission denied"}
	}

	// CodeBuddy serializes its request error as JSON in this metadata field.
	// Only closed classifications leave the connector, never provider prose.
	raw, _ := meta["codebuddy.ai/errorMessage"].(string)
	var detail codebuddyError
	if strings.TrimSpace(raw) != "" && jsoncodec.Unmarshal([]byte(raw), &detail) == nil {
		switch {
		case detail.Code == codeQuotaReached, detail.Code == 429, detail.Data.StatusCode == 429,
			detail.Data.Category == "quota", len(detail.Data.QuotaExceed) != 0:
			return terminalFailure{backendplugin.ErrorCodeResourceExhausted, "CodeBuddy usage or rate limit reached"}
		case detail.Code == codeAuthRequired, detail.Code == 401, detail.Data.StatusCode == 401, detail.Data.Category == "auth":
			return terminalFailure{backendplugin.ErrorCodeUnauthenticated, "CodeBuddy authentication required; check the local CLI login"}
		}
	}
	switch outcome {
	case "SUCCESS", "PARTIAL_SUCCESS", "CANCELLED", "REFUSED_OR_BLOCKED":
		return nil
	case "":
		if reason != "refusal" || strings.TrimSpace(raw) == "" {
			return nil
		}
	}
	return terminalFailure{backendplugin.ErrorCodeInternal, "CodeBuddy could not complete the turn; check CLI login and model availability"}
}
