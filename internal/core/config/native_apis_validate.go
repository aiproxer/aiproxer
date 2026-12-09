package config

import (
	"gopkg.in/yaml.v3"
)

// CapabilityNativeBatch admits the raw native_apis configuration subtree.
const CapabilityNativeBatch = "native-batch"

// validateNativeAPIs fails closed when an OSS composition receives native API
// settings. An omitted, null, or empty mapping has no settings to admit.
func validateNativeAPIs(cfg *Config, capabilities CapabilitySet) error {
	if cfg == nil {
		return nil
	}
	node := cfg.NativeAPIs
	if node.Kind == 0 {
		return nil
	}
	if node.Kind == yaml.ScalarNode && node.Tag == "!!null" {
		return nil
	}
	if node.Kind == yaml.MappingNode && len(node.Content) == 0 {
		return nil
	}
	if !capabilities.Has(CapabilityNativeBatch) {
		return enterpriseCapabilityError("native_apis", CapabilityNativeBatch)
	}
	return nil
}
