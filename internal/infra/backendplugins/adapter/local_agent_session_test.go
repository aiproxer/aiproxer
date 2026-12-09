package adapter

import (
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

func TestLocalAgentSessionKey_RequiresTrustedPostureAndNegotiation(t *testing.T) {
	t.Parallel()
	opt := Options{
		InstanceID:        "local-agent",
		LocalAgentSession: true,
		Negotiation: backendplugin.Negotiation{
			Compatible:      true,
			NegotiatedMinor: backendplugin.ProtocolMinorProxyOwnedSessionID,
			EnabledFeatures: []string{backendplugin.FeatureProxyOwnedSessionID},
		},
	}
	withSession := func(id string) string {
		ctx := session.WithSessionView(t.Context(), session.SessionView{AuthoritativeSessionID: id})
		return localAgentSessionKey(ctx, opt)
	}
	first := withSession("host-session")
	if first == "" || first == "host-session" || withSession("host-session") != first ||
		withSession("other-session") == first || withSession("") != "" {
		t.Fatal("local session key must be stable and not disclose the host session")
	}
	opt.InstanceID = "another-local-agent"
	if withSession("host-session") == first {
		t.Fatal("separate instances must not see the same correlation key")
	}
	opt.LocalAgentSession = false
	if withSession("host-session") != "" {
		t.Fatal("non-local agent received a session key")
	}
	opt.LocalAgentSession = true
	opt.Negotiation = backendplugin.Negotiation{}
	if withSession("host-session") != "" {
		t.Fatal("unnegotiated local agent received a session key")
	}
}
