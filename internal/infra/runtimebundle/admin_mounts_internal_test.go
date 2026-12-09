package runtimebundle

import (
	"net/http"
	"testing"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	stdhttpauth "github.com/aiproxer/aiproxer/internal/stdhttp/auth"
	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
	"github.com/stretchr/testify/require"
)

func TestGenerationTargetVerifier_ExactLocalScopeAndSession(t *testing.T) {
	keys, err := coreauth.NewLocalAPIKeyAuthenticator([]coreauth.LocalAPIKeyRecord{
		{KeyID: "local-fixture", PrincipalID: "principal-a", Key: "fixture-fixture-aaaa", Attribution: coreauth.LocalAttribution{TenantID: "tenant-a", ProjectID: "project-a", SafeClaims: map[string]string{"issuer": "fixture-issuer"}}},
	})
	require.NoError(t, err)
	policy := &coreauth.PolicyAuthenticator{Handler: sdkauth.HandlerLocalAPIKey, Required: sdkauth.LevelAPIKey, APIKey: keys}
	prov := stdhttpauth.NewPolicyProvider(policy, nil, stdhttpauth.PolicySnapshot{}, nil)
	store := memory.New(memory.Options{})
	for i, record := range []domain.CreateRecord{
		{SessionID: "owned", Owner: domain.PrincipalRef{ID: "principal-a", Tenant: "tenant-a", Issuer: "fixture-issuer"}, Workspace: domain.WorkspaceRef{ID: "session-workspace"}},
		{SessionID: "other-tenant", Owner: domain.PrincipalRef{ID: "principal-a", Tenant: "tenant-b", Issuer: "fixture-issuer"}},
		{SessionID: "other-issuer", Owner: domain.PrincipalRef{ID: "principal-a", Tenant: "tenant-a", Issuer: "another-issuer"}},
		{SessionID: "other-principal", Owner: domain.PrincipalRef{ID: "principal-b", Tenant: "tenant-a", Issuer: "fixture-issuer"}},
	} {
		record.ResumeFingerprint[0] = byte(i + 1)
		_, err := store.Create(t.Context(), record)
		require.NoError(t, err)
	}
	cand := &candidateAssembly{security: candidateSecurityGroup{httpAuth: []httpauth.Provider{prov}, secureSessionStore: store}}
	verify := generationTargetVerifier(cand)
	require.NotNil(t, verify)
	target := scope.PrincipalScopeView{PrincipalID: scope.Known("principal-a"), TenantID: scope.Known("tenant-a"), ProjectID: scope.Known("project-a")}
	facts, ok := verify(t.Context(), target, "owned")
	require.True(t, ok)
	require.True(t, facts.SessionKnown)
	require.Equal(t, "owned", facts.SessionID)
	require.Equal(t, "session-workspace", facts.SessionWorkspace)
	require.False(t, facts.Scope.WorkspaceID.IsKnown(), "session workspace is distinct from auth attribution")
	for _, id := range []string{"missing", "other-tenant", "other-issuer", "other-principal"} {
		_, ok := verify(t.Context(), target, id)
		require.False(t, ok, id)
	}
	wrong := target
	wrong.WorkspaceID = scope.Known("")
	_, ok = verify(t.Context(), wrong, "owned")
	require.False(t, ok, "known empty does not match unknown")
	cand.security.secureSessionStore = nil
	_, ok = generationTargetVerifier(cand)(t.Context(), target, "owned")
	require.False(t, ok, "absent session authority must refuse")
	policy.Required = sdkauth.LevelAPIKeySSO
	require.Nil(t, generationTargetVerifier(cand), "local half of remote auth cannot prove full scope")
	ambiguous, err := coreauth.NewLocalAPIKeyAuthenticator([]coreauth.LocalAPIKeyRecord{
		{KeyID: "one", PrincipalID: "principal-a", Key: "fixture-fixture-aaaaaaaa", Attribution: coreauth.LocalAttribution{TenantID: "tenant-a", ProjectID: "project-a"}},
		{KeyID: "two", PrincipalID: "principal-a", Key: "fixture-fixture-aaaaaaaaaaaa", Attribution: coreauth.LocalAttribution{TenantID: "tenant-a", ProjectID: "project-a"}},
	})
	require.NoError(t, err)
	policy.Required, policy.APIKey = sdkauth.LevelAPIKey, ambiguous
	_, ok = generationTargetVerifier(cand)(t.Context(), target, "")
	require.False(t, ok, "ambiguous target must not be inferred")
}

// TestAdminMountsForGeneration_RegisteredMounts covers the generic protected
// mount projection: the process-boundary snapshot is cloned for each
// generation, and the open-source runtime adds no billing mount of its own.
func TestAdminMountsForGeneration_RegisteredMounts(t *testing.T) {
	t.Parallel()
	callerHandler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})

	cand := &candidateAssembly{}
	cand.process.ps = &ProcessServices{}
	cand.process.ps.opts = &BuildOptions{Production: ProductionOptions{
		AdminMounts: []AdminMount{{Path: "/admin/enterprise", Handler: callerHandler}},
	}}

	mounts := adminMountsForGeneration(cand)
	if len(mounts) != 1 || mounts[0].Path != "/admin/enterprise" || mounts[0].Handler == nil {
		t.Fatalf("mounts=%+v want only the registered caller mount", mounts)
	}

	withoutOpts := &candidateAssembly{process: candidateProcessRefs{ps: &ProcessServices{}}}
	if mounts := adminMountsForGeneration(withoutOpts); mounts != nil {
		t.Fatalf("mounts without process options=%+v want nil", mounts)
	}
	if mounts := adminMountsForGeneration(nil); mounts != nil {
		t.Fatalf("nil candidate mounts=%+v want nil", mounts)
	}
}
