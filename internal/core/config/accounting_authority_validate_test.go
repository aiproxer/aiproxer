package config_test

import (
	"context"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
)

func TestValidateAccountingAuthorityDisabledByDefault(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{}
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("Validate disabled default: %v", err)
	}
	if cfg.Accounting.Authority.Enabled {
		t.Fatal("authority should remain disabled by default")
	}
	if cfg.Accounting.Authority.Quota != nil {
		t.Fatal("authority quota should remain omitted by default")
	}
}

// TestValidateAccountingAuthorityRejectsEnabledWithRetirementError pins the
// ADR 0012 retirement contract: an enabled authority tombstone fails config
// validation with the migration diagnostic before the Enterprise capability
// gate can return a generic missing capability error.
func TestValidateAccountingAuthorityRejectsEnabledWithRetirementError(t *testing.T) {
	t.Parallel()

	for _, caps := range []struct {
		name string
		set  config.CapabilitySet
	}{
		{name: "no capabilities"},
		{name: "billing capability", set: billingCapability()},
	} {
		t.Run(caps.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{Accounting: config.AccountingConfig{Authority: config.AccountingAuthorityConfig{
				Enabled: true,
			}}}
			err := config.ValidateWithCapabilities(cfg, caps.set)
			if err == nil {
				t.Fatal("enabled retired accounting.authority must fail validation")
			}
			for _, want := range []string{
				"retired", "enterprise_limits", "billing spend limits",
				"attempt-stage", "durable", "admin-query",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q missing %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "requires AIProxer Enterprise") {
				t.Fatalf("capability error replaced the retirement diagnostic: %v", err)
			}
		})
	}
}

const validQuotaYAML = `
accounting:
  authority:
    enabled: true
    quota:
      id: provider-quota
      version: 2026-01
      store_id: metering-1
      provider_account_key: account-a
      pool_id: primary
      window_id: minute
      reset_at: "2026-01-03T11:00:00Z"
      freshness: 5m
      required:
        - direction: none
          component: provider:utilization
          unit: percent
          schema_id: quota.v1
      thresholds:
        - kind: max_utilization
          field:
            direction: none
            component: provider:utilization
            unit: percent
            schema_id: quota.v1
          value_kind: percent
          value: "80"
`

// The live provider quota policy remains decodable alongside the enabled
// retirement tombstone: strict decode accepts it, quota validation passes, and
// the block still fails startup with the explicit retirement diagnostic.
func TestValidateAccountingAuthorityEnabledWithQuotaStillRetires(t *testing.T) {
	t.Parallel()
	_, err := config.LoadEffective(context.Background(), []byte(validQuotaYAML), config.LoadEffectiveOptions{})
	if err == nil {
		t.Fatal("enabled accounting.authority with quota must fail validation")
	}
	for _, want := range []string{"accounting.authority.enabled: retired", "enterprise_limits", "billing spend limits"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "decode_unknown_core_field") || strings.Contains(err.Error(), "requires AIProxer Enterprise") {
		t.Fatalf("unexpected decode/capability error: %v", err)
	}
}

func TestAccountingAuthorityQuotaValidatesWhenDisabled(t *testing.T) {
	t.Parallel()
	raw := strings.Replace(validQuotaYAML, "enabled: true", "enabled: false", 1)
	eff, err := config.LoadEffective(context.Background(), []byte(raw), config.LoadEffectiveOptions{})
	if err != nil {
		t.Fatalf("disabled valid quota must validate: %v", err)
	}
	if eff.Config.Accounting.Authority.Quota == nil {
		t.Fatal("quota must decode")
	}
}

func TestValidateAccountingAuthorityRequiredCategoryRemoved(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{ControlPlane: config.ControlPlaneConfig{
		Enabled:            true,
		RequiredCategories: []string{"accounting_authority"},
	}}
	err := config.Validate(cfg)
	if err == nil || !strings.Contains(err.Error(), "unknown category") || !strings.Contains(err.Error(), "accounting_authority") {
		t.Fatalf("accounting_authority category must be rejected as unknown, got %v", err)
	}
}
