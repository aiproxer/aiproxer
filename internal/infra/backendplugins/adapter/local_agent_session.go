package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

// localAgentSessionKey translates the validated host session into a
// connector-instance-scoped correlation key, not a credential. The raw
// session ID and resume token stay on the host side of the ABI.
func localAgentSessionKey(ctx context.Context, opt Options) string {
	if !opt.LocalAgentSession || opt.InstanceID == "" || !backendplugin.ProxyOwnedSessionIDSupported(opt.Negotiation) {
		return ""
	}
	view, ok := session.SessionViewFromContext(ctx)
	if !ok || view.AuthoritativeSessionID == "" {
		return ""
	}
	key := sha256.Sum256([]byte("aiproxer/local-agent-session/v1\x00" + opt.InstanceID + "\x00" + view.AuthoritativeSessionID))
	return hex.EncodeToString(key[:])
}
