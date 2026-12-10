package runtimebundle

import (
	"context"
	"fmt"
	"net/http"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	stdhttpauth "github.com/aiproxer/aiproxer/internal/stdhttp/auth"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// adminMountsForGeneration clones process-owned protected mount registrations.
func adminMountsForGeneration(cand *candidateAssembly) []httpcontract.AdminMount {
	if cand == nil || cand.process.ps == nil || cand.process.ps.opts == nil {
		return nil
	}
	return httpcontract.CloneAdminMounts(cand.process.ps.opts.Production.AdminMounts)
}

func bindGenerationAdminMounts(cand *candidateAssembly, planes feature.FrozenPlaneSet, mounts []AdminMount) error {
	for i := range mounts {
		m := &mounts[i]
		if m.BindGeneration == nil {
			continue
		}
		if m.Handler != nil {
			return fmt.Errorf("runtimebundle: admin mount %q has both handler and generation binder", m.Path)
		}
		handler, err := safety.CallValue(safety.BoundaryExtension, "bind_generation_admin_mount", func() (http.Handler, error) {
			return m.BindGeneration(AdminGeneration{Planes: planes, WireCanonicalOnly: true, VerifyTarget: generationTargetVerifier(cand)}), nil
		})
		if err != nil {
			return err
		}
		m.Handler = handler
		m.BindGeneration = nil
		if m.Handler == nil {
			return fmt.Errorf("runtimebundle: admin mount %q generation binder returned nil handler", m.Path)
		}
	}
	return nil
}

func generationTargetVerifier(cand *candidateAssembly) func(context.Context, scope.PrincipalScopeView, string) (policydecision.TurnFacts, bool) {
	if len(cand.security.httpAuth) != 1 {
		return nil
	}
	prov, ok := cand.security.httpAuth[0].(*stdhttpauth.PolicyProvider)
	if !ok || prov == nil {
		return nil
	}
	policy, _ := prov.Auth.(*coreauth.PolicyAuthenticator)
	return runtime.AdminTargetVerifier(policy.LocalScopeVerifier(prov.ClaimAttribution), cand.security.secureSessionStore)
}
