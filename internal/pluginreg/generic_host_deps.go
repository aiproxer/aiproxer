package pluginreg

import (
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/identity"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

// GenericBackendFactoryDeps is the host dependency surface for essential
// in-process backend factories. It must not name Codex, OpenCode, ACP-product,
// or other provider-specific collaborators.
//
// External executable plugins do not receive this type: they receive opaque
// YAML, secrets, and pkg/aipsdk/backendplugin.RuntimePolicy only.
type GenericBackendFactoryDeps struct {
	Identity identity.Config
	// MaxRequestBodyBytes is the candidate ingress limit used to size discovered
	// connector invocations. Zero leaves the factory install policy in effect.
	MaxRequestBodyBytes int64
	// Credentials is the authorized per-candidate numbered-credential
	// snapshot. Factories prefer it over Install-time or request-time
	// environment reads; the zero value preserves the legacy source.
	Credentials HostCredentialSnapshot
	// PreparedSendProfile is the optional typed economic-profile attachment the
	// composition carried. It is process-owned and names exactly one configured
	// backend instance; ForInstance below yields it only for that row, so an
	// unrelated or duplicate row never inherits it and a factory that cannot
	// translate it stays on its legacy constructor. Nil keeps every backend
	// legacy.
	PreparedSendProfile *sdkbilling.PreparedSendProfile
}

// ForInstance returns the dependency value scoped to one configured backend
// instance. Only the row the prepared-send economic profile names receives it;
// every other row receives nil, so one attachment can never widen which backend
// publishes the prepared-send accounting contract. The composition root calls
// this at the single backend-assembly choke point.
func (d GenericBackendFactoryDeps) ForInstance(instanceID string) GenericBackendFactoryDeps {
	profile := d.PreparedSendProfile
	if profile == nil {
		return d
	}
	// Every row starts without the attachment; only the row it names receives
	// an independent copy. Non-matching rows therefore never inherit it.
	d.PreparedSendProfile = nil
	if strings.TrimSpace(instanceID) != profile.BackendInstance {
		return d
	}
	d.PreparedSendProfile = profile.Clone()
	return d
}
