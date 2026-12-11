package runtimebundle_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestBuildConcurrencyAuthorityDisabledIsNoop(t *testing.T) {
	t.Parallel()
	cfg := baseAuthorityConfig(false, "fail_closed")
	_, built := mustProcessAndCandidate(t, cfg, baseAuthorityOptions(t))
	if built.Executor().ConcurrencyProvider != nil {
		t.Fatal("concurrency provider must be nil when disabled")
	}
	if built.Executor().RequestCoordinator != nil && built.Executor().RequestCoordinator.Concurrency != nil {
		t.Fatal("request coordinator must not wire concurrency when disabled")
	}
}

func TestBuildConcurrencyAuthorityWiresProvider(t *testing.T) {
	t.Parallel()
	cfg := baseAuthorityConfig(false, "fail_closed")
	cfg.Accounting.Concurrency = config.ConcurrencyAuthorityConfig{
		Enabled: true,
		Store:   "memory",
		Rules: []config.ConcurrencyAuthorityRuleConfig{{
			ID:                "max-active",
			Mode:              "strict",
			MaxActiveRequests: 2,
			Match: config.AccountingAuthorityDimensionsConfig{
				Principal: config.AccountingAuthorityDimensionMatcherConfig{Value: scope.Known("alice")},
			},
		}},
	}
	if err := config.ValidateWithCapabilities(cfg, usageLimitsCapabilities()); err != nil {
		t.Fatal(err)
	}
	_, built := mustProcessAndCandidate(t, cfg, baseAuthorityOptions(t))
	if built.Executor().ConcurrencyProvider == nil {
		t.Fatal("expected concurrency provider")
	}
	if built.Executor().RequestCoordinator == nil || built.Executor().RequestCoordinator.Concurrency == nil {
		t.Fatal("expected concurrency wired into request coordinator")
	}
	dec, err := built.Executor().ConcurrencyProvider.AdmitLease(context.Background(), authority.LeaseAdmission{
		RequestID: "r1",
		Scope:     scope.PrincipalScopeView{PrincipalID: scope.Known("alice")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dec.Kind != authority.LeaseAllow || dec.LeaseID == "" {
		t.Fatalf("dec=%+v", dec)
	}
	if err := built.Executor().ConcurrencyProvider.ReleaseLease(context.Background(), authority.LeaseRelease{
		LeaseID:   dec.LeaseID,
		RequestID: "r1",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestConfiguredConcurrencyRemainsScopedWithAdditionalRequestRegistration(t *testing.T) {
	cfg := phase5ConcCfg(1, "scoped")
	cfg.Accounting.Concurrency.Store = "memory"
	cfg.Accounting.Concurrency.Rules[0].Mode = "strict"
	bob := cfg.Accounting.Concurrency.Rules[0]
	bob.ID = "bob-active"
	bob.Match.Principal = config.AccountingAuthorityDimensionMatcherConfig{Value: scope.Known("bob")}
	cfg.Accounting.Concurrency.Rules = append(cfg.Accounting.Concurrency.Rules, bob)
	var empty yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte("{}"), &empty))
	cfg.Plugins.Backends = []config.PluginConfig{{Kind: "stub", ID: "stub", Enabled: true, Config: empty}}
	opts := baseAuthorityOptions(t)
	provider := phase53Req{id: "additional-request-authority"}
	opts.Production.RequestRegistrations = []authority.RequestRegistration{{Descriptor: provider.Describe(), Priority: authority.RequestPriorityQuotaBudgetRate, Provider: provider}}
	_, built := mustProcessAndCandidate(t, cfg, opts)
	open := func(user, request string) (aipapi.EventStream, error) {
		ctx := scope.WithScope(t.Context(), scope.PrincipalScopeView{PrincipalID: scope.Known(user), SubjectKind: scope.SubjectHuman, Origin: scope.OriginClient})
		return built.Executor().Execute(ctx, &aipapi.Call{ID: request, Route: aipapi.RouteIntent{Selector: "stub:test-model"}, Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}})
	}
	alice, err := open("alice", "alice-one")
	require.NoError(t, err)
	t.Cleanup(func() { _ = alice.Close() })
	other, err := open("bob", "bob-one")
	require.NoError(t, err, "a separate configured principal lease must not be constrained by a synthetic global cap")
	t.Cleanup(func() { _ = other.Close() })
	denied, err := open("alice", "alice-two")
	require.Nil(t, denied)
	require.ErrorIs(t, err, aipapi.ErrPolicyDenied)
	require.NoError(t, alice.Close())
	next, err := open("alice", "alice-three")
	require.NoError(t, err)
	require.NoError(t, next.Close())
	require.NoError(t, other.Close())
}

func TestBuildConcurrencyAuthoritySQLite(t *testing.T) {
	t.Parallel()
	cfg := baseAuthorityConfig(false, "fail_closed")
	cfg.Accounting.Concurrency = config.ConcurrencyAuthorityConfig{
		Enabled:    true,
		Store:      "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "leases.db"),
		Rules: []config.ConcurrencyAuthorityRuleConfig{{
			ID:                "max-active",
			MaxActiveRequests: 1,
			Match: config.AccountingAuthorityDimensionsConfig{
				Principal: config.AccountingAuthorityDimensionMatcherConfig{Value: scope.Known("bob")},
			},
		}},
	}
	if err := config.ValidateWithCapabilities(cfg, usageLimitsCapabilities()); err != nil {
		t.Fatal(err)
	}
	_, built := mustProcessAndCandidate(t, cfg, baseAuthorityOptions(t))
	if built.Executor().ConcurrencyProvider == nil {
		t.Fatal("expected sqlite concurrency provider")
	}
}
