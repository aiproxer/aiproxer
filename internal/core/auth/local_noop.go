package auth

import (
	"context"
	"strings"

	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// LocalNoOpAuthenticator grants credential-free access with an explicit non-anonymous
// principal derived from [OSIdentityProvider]. It must only be wired when access posture
// validation permits local no-op.
type LocalNoOpAuthenticator struct {
	OS OSIdentityProvider
	// Attribution is optional operator-controlled safe scope attribution for the
	// local single-user principal (tenant, organization, workspace, project,
	// department, cost centre, roles, safe claims, policy labels). Zero values
	// leave the corresponding dimension unknown; nothing is inferred from the
	// request. Raw secrets and transport headers must never be placed here.
	Attribution LocalAttribution
	// OnOSIdentityFallback, if set, is called when the OS provider is nil or [OSIdentityProvider.Current] fails,
	// before a fallback principal ([LocalUnknownOSPrincipalID]) is used. err is non-nil only when
	// Current was invoked; hadProvider is false when OS is nil.
	OnOSIdentityFallback func(ctx context.Context, err error, hadProvider bool)
}

// Authenticate implements [Authenticator].
func (a LocalNoOpAuthenticator) Authenticate(ctx context.Context, req sdkauth.InboundCallMeta) (sdkauth.Decision, error) {
	_ = req
	var snap OSIdentitySnapshot
	var err error
	if a.OS != nil {
		snap, err = a.OS.Current(ctx)
	}
	if err != nil || a.OS == nil {
		if a.OnOSIdentityFallback != nil {
			a.OnOSIdentityFallback(ctx, err, a.OS != nil)
		}
		snap = OSIdentitySnapshot{
			PrincipalID:  LocalUnknownOSPrincipalID,
			DisplayName:  "",
			FallbackUsed: true,
		}
	}
	id := strings.TrimSpace(snap.PrincipalID)
	if id == "" {
		id = LocalUnknownOSPrincipalID
		snap.FallbackUsed = true
	}
	displayName := strings.TrimSpace(snap.DisplayName)
	principal := execview.PrincipalView{ID: id, DisplayName: displayName}
	return sdkauth.Decision{
		Outcome:        sdkauth.OutcomeAllow,
		Principal:      principal,
		SatisfiedLevel: sdkauth.LevelNone,
		Scope:          scopeFromLocalNoOp(id, displayName, a.Attribution),
	}, nil
}

// scopeFromLocalNoOp marks allowed local no-auth requests as local single-user scope.
// Operator attribution, when configured, supplies the remaining dimensions; the
// function never infers tenant, project, department, or cost-center values from the
// request (requirements 1.4, 2.4, 3.5).
func scopeFromLocalNoOp(principalID, displayName string, attribution LocalAttribution) *scope.PrincipalScopeView {
	base := scope.PrincipalScopeView{
		SubjectKind: scope.SubjectLocal,
		Origin:      scope.OriginClient,
		PrincipalID: scope.Known(principalID),
		AuthMethod:  scope.Known("local_noop"),
		DisplayName: knownOrUnknown(displayName),
	}
	s := applyLocalAttribution(base, attribution)
	return &s
}
