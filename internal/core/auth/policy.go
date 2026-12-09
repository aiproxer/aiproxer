package auth

import (
	"context"
	"strings"

	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// PolicyAuthenticator routes inbound metadata to the configured local handler or
// [RemoteDecider] and enforces api_key_sso sequencing (local API key then remote).
type PolicyAuthenticator struct {
	Handler  sdkauth.HandlerKind
	Required sdkauth.RequiredLevel
	Noop     Authenticator
	APIKey   Authenticator
	Remote   RemoteDecider
	// OnRemoteDecideError, if set, is invoked when [RemoteDecider].Decide returns a non-nil error
	// before the policy maps the outcome to deny (err is not returned to the transport). Used for
	// observability at the composition root; [internal/core/auth] does not import logging.
	OnRemoteDecideError func(ctx context.Context, err error)
}

// LocalScopeVerifier exposes exact scope lookup only for the built-in local-key
// authority, never for a remote-enriched or custom authentication decision.
func (a *PolicyAuthenticator) LocalScopeVerifier(attribution ClaimAttribution) func(scope.PrincipalScopeView) (scope.PrincipalScopeView, bool) {
	if a == nil || a.Handler != sdkauth.HandlerLocalAPIKey || a.Required != sdkauth.LevelAPIKey {
		return nil
	}
	keys, ok := a.APIKey.(*LocalAPIKeyAuthenticator)
	if !ok || keys == nil {
		return nil
	}
	return func(target scope.PrincipalScopeView) (scope.PrincipalScopeView, bool) {
		return keys.verifyScope(target, attribution)
	}
}

// LocalKeyGrantVerifier is available only on the sole built-in local-key policy.
// Unlike scope projection, it proves direct grants from the matched credential.
func (a *PolicyAuthenticator) LocalKeyGrantVerifier() func(scope.PrincipalScopeView, string, string) (LocalKeyGrant, bool) {
	if a == nil || a.Handler != sdkauth.HandlerLocalAPIKey || a.Required != sdkauth.LevelAPIKey {
		return nil
	}
	keys, ok := a.APIKey.(*LocalAPIKeyAuthenticator)
	if !ok || keys == nil {
		return nil
	}
	return keys.verifyGrant
}

// Authenticate implements [Authenticator].
func (a PolicyAuthenticator) Authenticate(ctx context.Context, req sdkauth.InboundCallMeta) (sdkauth.Decision, error) {
	switch a.Handler {
	case sdkauth.HandlerLocalNoop:
		if a.Noop == nil {
			return sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "local_noop_misconfigured"}, nil
		}
		return a.Noop.Authenticate(ctx, req)

	case sdkauth.HandlerLocalAPIKey:
		if a.Required == sdkauth.LevelAPIKeySSO {
			return a.authenticateAPIKeySSO(ctx, req)
		}
		if a.APIKey == nil {
			return sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "local_api_key_misconfigured"}, nil
		}
		return a.APIKey.Authenticate(ctx, req)

	case sdkauth.HandlerRemote:
		// api_key_sso always requires a local API-key leg and a remote; do not fall through to remote-only auth.
		if a.Required == sdkauth.LevelAPIKeySSO {
			if a.APIKey == nil || a.Remote == nil {
				return sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "api_key_sso_misconfigured"}, nil
			}
			return a.authenticateAPIKeySSO(ctx, req)
		}
		return a.authenticateRemote(ctx, req)

	default:
		return sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "unknown_auth_handler"}, nil
	}
}

func (a PolicyAuthenticator) authenticateAPIKeySSO(
	ctx context.Context,
	req sdkauth.InboundCallMeta,
) (sdkauth.Decision, error) {
	if a.APIKey == nil || a.Remote == nil {
		return sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "api_key_sso_misconfigured"}, nil
	}
	local, err := a.APIKey.Authenticate(ctx, req)
	if err != nil {
		return sdkauth.Decision{}, err
	}
	if local.Outcome != sdkauth.OutcomeAllow {
		return local, nil
	}
	return a.mergeRemoteAfterLocalAllow(ctx, req, local)
}

func (a PolicyAuthenticator) authenticateRemote(
	ctx context.Context,
	req sdkauth.InboundCallMeta,
) (sdkauth.Decision, error) {
	if a.Remote == nil {
		return sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "remote_misconfigured"}, nil
	}
	d, err := a.Remote.Decide(ctx, req)
	if err != nil {
		// Fail closed without returning a transport error: stdhttp maps non-nil Authenticate errors
		// to HTTP 500; callers must get a deny decision on the success path so the adapter can
		// emit events and render protocol-safe terminal responses (Req 7.3 / 12.6).
		if a.OnRemoteDecideError != nil {
			a.OnRemoteDecideError(ctx, err)
		}
		return sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "remote_unavailable"}, nil
	}
	if d.Outcome == sdkauth.OutcomeAllow && strings.TrimSpace(d.Principal.ID) == "" {
		return sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "remote_unusable_decision"}, nil
	}
	return d, nil
}

func (a PolicyAuthenticator) mergeRemoteAfterLocalAllow(
	ctx context.Context,
	req sdkauth.InboundCallMeta,
	local sdkauth.Decision,
) (sdkauth.Decision, error) {
	d, err := a.authenticateRemote(ctx, req)
	if err != nil {
		return sdkauth.Decision{}, err
	}
	switch d.Outcome {
	case sdkauth.OutcomeDeny, sdkauth.OutcomeChallenge:
		return d, nil
	case sdkauth.OutcomeAllow:
		out := d
		out.SatisfiedLevel = sdkauth.LevelAPIKeySSO
		if strings.TrimSpace(out.Principal.ID) == "" {
			out.Principal = local.Principal
		}
		if out.Device.KeyID == "" && out.Device.Fingerprint == "" && out.Device.ID == "" {
			out.Device = local.Device
		}
		// The local API key is an operator-configured, trusted credential: its scope
		// attribution survives the SSO leg. A remote scope stays authoritative for
		// every dimension it knows; the key fills the dimensions it left unknown.
		remoteScope := d.Scope
		if remoteScope != nil && remoteScope.PrincipalID.IsUnknown() && strings.TrimSpace(d.Principal.ID) != "" {
			// A trusted scope without a principal identity takes the decision principal.
			// The local key principal must never stand in for the SSO identity.
			frozen := remoteScope.Clone()
			frozen.PrincipalID = scope.Known(strings.TrimSpace(d.Principal.ID))
			remoteScope = &frozen
		}
		if remoteScope == nil && strings.TrimSpace(d.Principal.ID) != "" {
			// A legacy principal-only remote decision still carries verified roles and
			// claims. Freeze them so the merge cannot drop the SSO identity evidence.
			frozen := ScopeFromLegacyPrincipal(d.Principal)
			remoteScope = &frozen
		}
		out.Scope = mergeAPIKeySSOScope(local.Scope, remoteScope)
		// When the remote scope names no method, report the satisfied composite level
		// (the same value the principal-only fallback produced). A remote-named method
		// always wins.
		if out.Scope != nil && (d.Scope == nil || d.Scope.AuthMethod.IsUnknown()) {
			out.Scope.AuthMethod = authMethodFromLevel(sdkauth.LevelAPIKeySSO)
		}
		return out, nil
	default:
		return sdkauth.Decision{Outcome: sdkauth.OutcomeDeny, ReasonCode: "remote_unusable_decision"}, nil
	}
}
