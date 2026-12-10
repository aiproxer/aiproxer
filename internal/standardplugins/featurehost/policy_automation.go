package featurehost

import (
	"errors"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

var errAdmissionOwners = errors.New("featurehost: incomplete admission owner")

func hasPolicyTargetOwners(in ProcessInput) bool {
	return in.InstallAutomaticIdentities != nil || in.InstallAutomaticSessions != nil || in.PrepareAutomaticBackends != nil || in.InstallAutomaticBackends != nil
}

func policyTargetOwnersComplete(in ProcessInput) bool {
	return !hasPolicyTargetOwners(in) || (in.InstallAutomaticIdentities != nil && in.InstallAutomaticSessions != nil && in.PrepareAutomaticBackends != nil && in.InstallAutomaticBackends != nil)
}

func policyTargetValidator(in ProcessInput) func(policyautomation.Contributions) error {
	return func(c policyautomation.Contributions) error { _, err := preparePolicyTargets(in, c); return err }
}

// Address preparation remains in NewProcess. The other three lanes must also
// prepare before any install; a returned error guarantees zero installs.
func installPreparedPolicy(in ProcessInput, incoming policyautomation.Contributions, ip coregeoip.PreparedIPBlocks, err error) error {
	if err != nil {
		return err
	}
	install, err := preparePolicyTargets(in, incoming)
	if err != nil {
		return err
	}
	in.InstallAutomaticIPBlocks(ip)
	install()
	return nil
}

// Each independent swap composes with its owner's current manual lane;
// the fixed-order installs do not form a cross-family transaction.
func preparePolicyTargets(in ProcessInput, incoming policyautomation.Contributions) (func(), error) {
	identities := make([]coreauth.AutomaticBlock, 0, len(incoming.Identities))
	for _, rule := range incoming.Identities {
		if err := safePolicyQualifier(rule.Qualifier); err != nil {
			return nil, err
		}
		identities = append(identities, coreauth.AutomaticBlock{BlockKey: coreauth.BlockKey{Kind: coreauth.BlockKind(rule.Kind), ID: rule.ID, Qualifier: rule.Qualifier}, ExpiresAt: rule.ExpiresAt})
	}
	identity, err := coreauth.PrepareAutomaticBlocks(identities)
	if err != nil {
		return nil, err
	}
	sessions := make([]leglifecycle.AutomaticSessionBlock, 0, len(incoming.Sessions))
	for _, rule := range incoming.Sessions {
		if err := safePolicyQualifier(rule.Qualifier); err != nil {
			return nil, err
		}
		sessions = append(sessions, leglifecycle.AutomaticSessionBlock{SessionBlockKey: leglifecycle.SessionBlockKey{ALegID: rule.ID, Qualifier: rule.Qualifier}, ExpiresAt: rule.ExpiresAt})
	}
	session, err := leglifecycle.PrepareAutomaticSessionBlocks(sessions)
	if err != nil {
		return nil, err
	}
	backends := make([]routing.AutomaticBackendExclusion, 0, len(incoming.Backends))
	for _, rule := range incoming.Backends {
		backends = append(backends, routing.AutomaticBackendExclusion{Backend: rule.ID, ExpiresAt: rule.ExpiresAt})
	}
	var backend routing.PreparedBackendExclusions
	if in.PrepareAutomaticBackends != nil {
		backend, err = in.PrepareAutomaticBackends(backends)
		if err != nil {
			return nil, err
		}
	} else if len(backends) != 0 || len(identities) != 0 || len(sessions) != 0 {
		return nil, errAdmissionOwners
	}
	return func() {
		if in.InstallAutomaticIdentities != nil {
			in.InstallAutomaticIdentities(identity)
		}
		if in.InstallAutomaticSessions != nil {
			in.InstallAutomaticSessions(session)
		}
		if in.InstallAutomaticBackends != nil {
			in.InstallAutomaticBackends(backend)
		}
	}, nil
}

func safePolicyQualifier(q scope.Qualifier) error {
	if !q.Valid() {
		return coreauth.ErrInvalidBlock
	}
	return coreauth.SanitizeScope(scope.PrincipalScopeView{TenantID: q.Tenant, DepartmentID: q.Department})
}
