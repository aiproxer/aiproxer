package aipruntime_test

import (
	"context"
	"strings"
	"testing"

	bpkit "github.com/aiproxer/aiproxer/internal/testkit/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipruntime"
	"github.com/prometheus/client_golang/prometheus"
)

const pricingOnlyBlock = "accounting:\n  pricing:\n    currency: USD\n"

const liveLimitsBlock = `enterprise_limits:
  policy:
    edge:
      max_connections: 1
`

// enterpriseConfigPath appends one block to a materialized dogfood config.
func enterpriseConfigPath(t *testing.T, block string) string {
	t.Helper()
	body := mustReadFile(t, bpkit.WriteDogfoodLocalStubConfig(t))
	return writeAtomicConfig(t, t.TempDir(), "cfg.yaml", body+"\n"+block)
}

// TestBuild_EnterpriseCapabilityThreading is the public entry-point sentinel:
// declared capabilities must reach config validation; absent ones fail closed
// naming the key.
func TestBuild_EnterpriseCapabilityThreading(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pricingPath := enterpriseConfigPath(t, pricingOnlyBlock)

	if _, err := aipruntime.Build(ctx, aipruntime.Options{ConfigPath: pricingPath}); err == nil {
		t.Fatal("Build without capabilities must fail closed for pricing configuration")
	} else if !strings.Contains(err.Error(), `capability "billing"`) {
		t.Fatalf("error = %v, want the named billing capability", err)
	}
	priced, err := aipruntime.Build(ctx, aipruntime.Options{
		ConfigPath:             pricingPath,
		EnterpriseCapabilities: []aipruntime.EnterpriseCapability{aipruntime.CapabilityBilling},
	})
	if err != nil {
		t.Fatalf("Build with the billing capability: %v", err)
	}
	t.Cleanup(func() { _ = priced.Close(ctx) })
}

// TestBuildWithBilling_ImpliesBillingOnly proves the monetary entry point
// declares billing implicitly and never another Enterprise capability such as
// live-limits.
func TestBuildWithBilling_ImpliesBillingOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	counters := &lifecycleCounters{}
	rt, err := aipruntime.BuildWithBilling(ctx, aipruntime.Options{ConfigPath: enterpriseConfigPath(t, pricingOnlyBlock)}, validFacadeBinding(counters))
	if err != nil {
		t.Fatalf("BuildWithBilling must imply the billing capability: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close(ctx) })

	limitsPath := enterpriseConfigPath(t, liveLimitsBlock)
	if _, err := aipruntime.BuildWithBilling(ctx, aipruntime.Options{ConfigPath: limitsPath}, validFacadeBinding(&lifecycleCounters{})); err == nil {
		t.Fatal("BuildWithBilling must not imply the live-limits capability")
	} else if !strings.Contains(err.Error(), `capability "live-limits"`) {
		t.Fatalf("error = %v, want the named live-limits capability", err)
	}
}

// TestBuild_RegisterStartupMetricsErrorAborts proves the optional registration
// function is threaded from the public options into process construction.
func TestBuild_RegisterStartupMetricsErrorAborts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	metricsPath := enterpriseConfigPath(t, "observability:\n  metrics:\n    enabled: true\n")
	_, err := aipruntime.Build(ctx, aipruntime.Options{
		ConfigPath: metricsPath,
		RegisterStartupMetrics: func(prometheus.Registerer) error {
			return context.DeadlineExceeded
		},
	})
	if err == nil || !strings.Contains(err.Error(), "startup metrics registration") {
		t.Fatalf("registration error must abort the build: %v", err)
	}
}
