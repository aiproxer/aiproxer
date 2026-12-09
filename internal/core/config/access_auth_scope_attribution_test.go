package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
)

const localScopeAttributionYAML = `
access:
  mode: single_user
auth:
  handler: local_noop
  required_level: none
  local_attribution:
    tenant_id: "tenant-local"
    organization_id: "org-local"
    department_id: "dept-local"
    workspace_id: "ws-local"
    project_id: "team-local"
    cost_center_id: "cc-local"
    roles: ["owner"]
    safe_claims:
      tier: "local"
    policy_labels:
      region: "eu"
  claim_attribution:
    credential_id: "client_id"
    tenant_id: "tenant"
    organization_id: "org"
    department_id: "dept"
    workspace_id: "workspace"
    project_id: "project"
    cost_center_id: "cost_center"
    roles: "groups"
`

// TestLoadFile_authScopeAttributionDecodes proves the operator-configurable scope
// mapping is part of the typed config surface instead of being silently dropped.
func TestLoadFile_authScopeAttributionDecodes(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(p, []byte(minimalLoadableYAML+localScopeAttributionYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(p)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got := cfg.Auth.LocalAttribution
	if got.TenantID != "tenant-local" || got.OrganizationID != "org-local" ||
		got.DepartmentID != "dept-local" || got.WorkspaceID != "ws-local" ||
		got.ProjectID != "team-local" || got.CostCenterID != "cc-local" {
		t.Fatalf("local attribution = %+v", got)
	}
	if len(got.Roles) != 1 || got.Roles[0] != "owner" {
		t.Fatalf("local roles = %v", got.Roles)
	}
	if cfg.Auth.ClaimAttribution.CredentialID != "client_id" ||
		cfg.Auth.ClaimAttribution.ProjectID != "project" || cfg.Auth.ClaimAttribution.Roles != "groups" {
		t.Fatalf("claim attribution = %+v", cfg.Auth.ClaimAttribution)
	}
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// TestValidate_authLocalAttributionRejectsNonLocalHandler proves a mapping that no
// request could ever use fails closed at startup instead of being ignored.
func TestValidate_authLocalAttributionRejectsNonLocalHandler(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Access: config.AccessConfig{Mode: "multi_user"},
		Server: config.ServerConfig{Address: "127.0.0.1:8080", AuthMode: config.AuthModeExternal},
		Auth: config.AuthConfig{
			Handler:       "local_api_key",
			RequiredLevel: "api_key",
			LocalAPIKeys:  []config.AuthLocalAPIKeyRecord{localAPIKeyAttributionRecord()},
			LocalAttribution: config.AuthLocalAttribution{
				ProjectID: "team-local",
			},
		},
		Continuity: config.ContinuityConfig{InMemory: true},
		Plugins:    minimalPlugins(),
	}
	err := config.Validate(cfg)
	if !errors.Is(err, config.ErrAuthLocalAttributionRequiresLocalNoop) {
		t.Fatalf("Validate = %v, want ErrAuthLocalAttributionRequiresLocalNoop", err)
	}
}

// TestValidate_authClaimAttributionRejectsBlankClaimName proves a half-configured
// mapping is a startup error, not a silently missing dimension.
func TestValidate_authClaimAttributionRejectsBlankClaimName(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Access: config.AccessConfig{Mode: "multi_user"},
		Server: config.ServerConfig{Address: "127.0.0.1:8080", AuthMode: config.AuthModeExternal},
		Auth: config.AuthConfig{
			Handler:       "remote",
			RequiredLevel: "api_key_sso",
			LocalAPIKeys:  []config.AuthLocalAPIKeyRecord{localAPIKeyAttributionRecord()},
			ClaimAttribution: config.AuthClaimAttribution{
				ProjectID: " ",
			},
		},
		Continuity: config.ContinuityConfig{InMemory: true},
		Plugins:    minimalPlugins(),
	}
	err := config.Validate(cfg)
	if !errors.Is(err, config.ErrInvalidAuthClaimAttribution) {
		t.Fatalf("Validate = %v, want ErrInvalidAuthClaimAttribution", err)
	}
}

// TestValidate_authLocalAttributionRejectsCredentialLikeValue proves operator
// attribution is not a back door for secret material in the frozen scope.
func TestValidate_authLocalAttributionRejectsCredentialLikeValue(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Access: config.AccessConfig{Mode: "single_user"},
		Server: config.ServerConfig{Address: "127.0.0.1:8080"},
		Auth: config.AuthConfig{
			Handler:       "local_noop",
			RequiredLevel: "none",
			LocalAttribution: config.AuthLocalAttribution{
				ProjectID: "Bearer abcdefghijklmnop",
			},
		},
		Continuity: config.ContinuityConfig{InMemory: true},
		Plugins:    minimalPlugins(),
	}
	err := config.Validate(cfg)
	if !errors.Is(err, config.ErrInvalidAuthLocalAttribution) {
		t.Fatalf("Validate = %v, want ErrInvalidAuthLocalAttribution", err)
	}
	if strings.Contains(err.Error(), "abcdefghijklmnop") {
		t.Fatalf("validation error leaks the configured secret-like value: %v", err)
	}
}
