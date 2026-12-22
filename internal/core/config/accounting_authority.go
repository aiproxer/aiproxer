package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// AccountingAuthorityConfig retains the retired authority tombstone and the
// live provider quota policy. An enabled block fails validation with the ADR
// 0012 migration diagnostic; removed legacy keys (mode, store, rules, query,
// timeouts) are rejected by strict YAML decoding.
type AccountingAuthorityConfig struct {
	Enabled bool `yaml:"enabled"`
	// Quota is an optional provider account-window authority. Its presence is
	// the explicit opt-in; no telemetry is inferred as quota authority when it
	// is omitted.
	Quota *AccountingQuotaConfig `yaml:"quota"`
}

// AccountingQuotaConfig is the host-facing, YAML-friendly source form for one
// immutable provider quota policy. It contains only nonfinancial account-window
// identity, gauge fields, thresholds, and explicit telemetry failure actions.
type AccountingQuotaConfig struct {
	ID                 string                           `yaml:"id"`
	Version            string                           `yaml:"version"`
	Method             string                           `yaml:"method"`
	StoreID            string                           `yaml:"store_id"`
	TenantID           string                           `yaml:"tenant_id"`
	ProviderAccountKey string                           `yaml:"provider_account_key"`
	PoolID             string                           `yaml:"pool_id"`
	WindowID           string                           `yaml:"window_id"`
	ResetAt            string                           `yaml:"reset_at"`
	Freshness          string                           `yaml:"freshness"`
	Required           []metering.ComponentKey          `yaml:"required"`
	Thresholds         []AccountingQuotaThresholdConfig `yaml:"thresholds"`
	Failures           AccountingQuotaFailureConfig     `yaml:"failures"`
}

// AccountingQuotaThresholdConfig keeps exact decimal thresholds as text so
// YAML never routes an allowance comparison through floating point.
type AccountingQuotaThresholdConfig struct {
	Kind      string                `yaml:"kind"`
	Field     metering.ComponentKey `yaml:"field"`
	ValueKind string                `yaml:"value_kind"`
	Value     string                `yaml:"value"`
}

// AccountingQuotaFailureConfig makes every non-complete evidence posture
// independently configurable. Empty actions are normalized by the policy to
// fail closed.
type AccountingQuotaFailureConfig struct {
	Missing     string `yaml:"missing"`
	Stale       string `yaml:"stale"`
	Partial     string `yaml:"partial"`
	Unavailable string `yaml:"unavailable"`
	Mismatch    string `yaml:"mismatch"`
	Future      string `yaml:"future"`
}

// PolicyConfig parses the host-facing quota policy into the public immutable
// policy source form. CompileQuotaPolicy performs the final identity and
// nonfinancial policy validation.
func (q *AccountingQuotaConfig) PolicyConfig() (authority.QuotaPolicyConfig, error) {
	if q == nil {
		return authority.QuotaPolicyConfig{}, fmt.Errorf("accounting.authority.quota: policy is nil")
	}
	freshnessRaw := strings.TrimSpace(q.Freshness)
	if freshnessRaw == "" {
		return authority.QuotaPolicyConfig{}, fmt.Errorf("accounting.authority.quota.freshness: required")
	}
	freshness, err := time.ParseDuration(freshnessRaw)
	if err != nil {
		return authority.QuotaPolicyConfig{}, fmt.Errorf("accounting.authority.quota.freshness: invalid duration %q", q.Freshness)
	}
	resetRaw := strings.TrimSpace(q.ResetAt)
	if resetRaw == "" {
		return authority.QuotaPolicyConfig{}, fmt.Errorf("accounting.authority.quota.reset_at: required")
	}
	resetAt, err := time.Parse(time.RFC3339, resetRaw)
	if err != nil {
		return authority.QuotaPolicyConfig{}, fmt.Errorf("accounting.authority.quota.reset_at: invalid timestamp %q", q.ResetAt)
	}
	thresholds := make([]authority.QuotaThreshold, 0, len(q.Thresholds))
	for i, threshold := range q.Thresholds {
		valueRaw := strings.TrimSpace(threshold.Value)
		if valueRaw == "" {
			return authority.QuotaPolicyConfig{}, fmt.Errorf("accounting.authority.quota.thresholds[%d].value: required", i)
		}
		value, parseErr := metering.ParseDecimal(valueRaw)
		if parseErr != nil {
			return authority.QuotaPolicyConfig{}, fmt.Errorf("accounting.authority.quota.thresholds[%d].value: %w", i, parseErr)
		}
		thresholds = append(thresholds, authority.QuotaThreshold{
			Kind: authority.QuotaThresholdKind(strings.TrimSpace(threshold.Kind)), Field: threshold.Field,
			ValueKind: authority.QuotaValueKind(strings.TrimSpace(threshold.ValueKind)), Value: value,
		})
	}
	return authority.QuotaPolicyConfig{
		ID: strings.TrimSpace(q.ID), Version: strings.TrimSpace(q.Version), Method: strings.TrimSpace(q.Method),
		Binding: authority.QuotaBinding{
			StoreID: strings.TrimSpace(q.StoreID), TenantID: strings.TrimSpace(q.TenantID),
			ProviderAccountKey: strings.TrimSpace(q.ProviderAccountKey), PoolID: strings.TrimSpace(q.PoolID),
			WindowID: strings.TrimSpace(q.WindowID), ResetAt: resetAt.UTC(),
		},
		Freshness: freshness, Required: append([]metering.ComponentKey(nil), q.Required...), Thresholds: thresholds,
		Failures: authority.QuotaFailurePolicy{
			Missing: authority.QuotaFailureAction(strings.TrimSpace(q.Failures.Missing)), Stale: authority.QuotaFailureAction(strings.TrimSpace(q.Failures.Stale)),
			Partial: authority.QuotaFailureAction(strings.TrimSpace(q.Failures.Partial)), Unavailable: authority.QuotaFailureAction(strings.TrimSpace(q.Failures.Unavailable)),
			Mismatch: authority.QuotaFailureAction(strings.TrimSpace(q.Failures.Mismatch)), Future: authority.QuotaFailureAction(strings.TrimSpace(q.Failures.Future)),
		},
	}, nil
}

// AccountingAuthorityDimensionMatcherConfig preserves unknown versus known-empty
// attribution semantics for one dimension shared with concurrency rules.
type AccountingAuthorityDimensionMatcherConfig struct {
	Value        scope.Value `yaml:"value"`
	MatchUnknown bool        `yaml:"match_unknown"`
}

// AccountingAuthorityDimensionsConfig carries all safe scope dimensions the
// concurrency authority may match against.
type AccountingAuthorityDimensionsConfig struct {
	Principal    AccountingAuthorityDimensionMatcherConfig            `yaml:"principal"`
	Credential   AccountingAuthorityDimensionMatcherConfig            `yaml:"credential"`
	Tenant       AccountingAuthorityDimensionMatcherConfig            `yaml:"tenant"`
	Organization AccountingAuthorityDimensionMatcherConfig            `yaml:"organization"`
	Workspace    AccountingAuthorityDimensionMatcherConfig            `yaml:"workspace"`
	Project      AccountingAuthorityDimensionMatcherConfig            `yaml:"project"`
	Department   AccountingAuthorityDimensionMatcherConfig            `yaml:"department"`
	CostCenter   AccountingAuthorityDimensionMatcherConfig            `yaml:"cost_center"`
	Backend      AccountingAuthorityDimensionMatcherConfig            `yaml:"backend"`
	Model        AccountingAuthorityDimensionMatcherConfig            `yaml:"model"`
	Route        AccountingAuthorityDimensionMatcherConfig            `yaml:"route"`
	Labels       map[string]AccountingAuthorityDimensionMatcherConfig `yaml:"labels"`
}

func validateAccountingAuthority(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	auth := &cfg.Accounting.Authority
	if auth.Quota != nil {
		if err := validateAccountingQuota(auth.Quota); err != nil {
			return err
		}
	}
	if auth.Enabled {
		return retiredAccountingAuthorityError()
	}
	return nil
}

// retiredAccountingAuthorityError reports the accepted retirement decision
// (ADR 0012): the legacy usage authority is no longer composed, so an enabled
// block must fail startup with the migration targets instead of silently
// dropping the enforcement the operator configured.
func retiredAccountingAuthorityError() error {
	return fmt.Errorf("accounting.authority.enabled: retired: the legacy usage authority is no longer composed; " +
		"attempt-stage enforcement, durable authority storage, and admin-query routes were dropped. " +
		"Remove the accounting.authority block and migrate request limits to enterprise_limits tiered limits " +
		"and money limits to billing spend limits")
}

func validateAccountingQuota(quota *AccountingQuotaConfig) error {
	policyConfig, err := quota.PolicyConfig()
	if err != nil {
		return err
	}
	if _, err := authority.CompileQuotaPolicy(policyConfig); err != nil {
		return fmt.Errorf("accounting.authority.quota: %w", err)
	}
	return nil
}
