package config

import "gopkg.in/yaml.v3"

const (
	CapabilityHostAdmission = "host-admission"
	CapabilityLiveLimits    = "live-limits"
)

func validateEnterpriseOpaqueConfig(c *Config, capabilities CapabilitySet) error {
	if c.HostAdmissionConfigured() && !capabilities.Has(CapabilityHostAdmission) {
		return enterpriseCapabilityError("host_admission", CapabilityHostAdmission)
	}
	if c.RuntimePolicyConfigured() && !capabilities.Has(CapabilityLiveLimits) {
		return enterpriseCapabilityError("enterprise_limits", CapabilityLiveLimits)
	}
	return validateNativeAPIs(c, capabilities)
}

func (c *Config) RuntimePolicyConfigured() bool {
	return c != nil && c.RuntimePolicy.Kind != 0 && c.RuntimePolicy.Tag != "!!null"
}

// HostAdmissionConfigured reports whether the opaque subtree supplies settings.
func (c *Config) HostAdmissionConfigured() bool {
	if c == nil {
		return false
	}
	n := c.HostAdmission
	switch n.Kind {
	case 0:
		return false
	case yaml.ScalarNode:
		return n.Tag != "!!null"
	case yaml.MappingNode:
		return len(n.Content) != 0
	default:
		return true
	}
}
