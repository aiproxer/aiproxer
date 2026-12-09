package anthropicmessages

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/anthropics/anthropic-sdk-go/option"
)

const (
	directAnthropicHost         = "api.anthropic.com"
	directAnthropicMessagesPath = "/v1/messages"
)

// directAnthropicAuthProof proves, per credential attempt, that the SDK's
// effective outbound request carried exactly the configured API key on the
// official Anthropic Messages endpoint. Selecting a pool slot is not proof:
// the SDK can add environment bearer tokens, profile workspaces and federation
// authentication, and a redirect can change the final request. The proof is
// advisory and fail-closed: anything it cannot establish stays unknown, and
// the request itself is never rejected on diagnostic grounds.
type directAnthropicAuthProof struct {
	expectedAPIKey string
	verified       atomic.Bool
}

// observe wraps the SDK's HTTP exchange without changing it. It inspects the
// final response request, never the pre-redirect request, so an authentication
// swap during redirect handling cannot be mistaken for the configured key.
func (p *directAnthropicAuthProof) observe(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	resp, err := next(req)

	known := err == nil &&
		resp != nil &&
		resp.StatusCode == http.StatusOK &&
		verifiedDirectMessagesRequest(resp.Request, p.expectedAPIKey)

	p.verified.Store(known)
	return resp, err
}

// verifiedDirectMessagesRequest enforces the conservative positive checklist
// for direct Anthropic Messages: POST to the official HTTPS origin, exactly one
// X-Api-Key matching the configured credential, and no competing or scoping
// authentication headers.
func verifiedDirectMessagesRequest(req *http.Request, expectedAPIKey string) bool {
	if req == nil || req.URL == nil || expectedAPIKey == "" {
		return false
	}
	if req.Method != http.MethodPost {
		return false
	}
	u := req.URL
	if u.Scheme != "https" || !strings.EqualFold(u.Hostname(), directAnthropicHost) {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	if u.Path != directAnthropicMessagesPath || u.RawQuery != "" || u.Fragment != "" {
		return false
	}

	var apiKeys []string
	for name, values := range req.Header {
		switch {
		case strings.EqualFold(name, "X-Api-Key"):
			apiKeys = append(apiKeys, values...)
		case strings.EqualFold(name, "Authorization"):
			return false
		case strings.EqualFold(name, "anthropic-workspace-id"):
			return false
		}
	}
	if len(apiKeys) != 1 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(apiKeys[0]), []byte(expectedAPIKey)) == 1
}
