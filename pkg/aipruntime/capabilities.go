package aipruntime

import "github.com/aiproxer/aiproxer/internal/infra/runtimebundle"

// EnterpriseCapability gates Enterprise accounting.pricing and accounting.billing configuration.
type EnterpriseCapability string

const (
	// CapabilityBilling is the monetary billing composition capability.
	CapabilityBilling    EnterpriseCapability = "billing"
	CapabilityLiveLimits EnterpriseCapability = "live-limits"
)

// AdminMount is an operator handler for a protected admin path.
type AdminMount = runtimebundle.AdminMount

// AdminGeneration is the narrow generation-owned protected mount projection.
type AdminGeneration = runtimebundle.AdminGeneration
