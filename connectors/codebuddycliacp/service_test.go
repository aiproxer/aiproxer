package codebuddycliacp_test

import (
	"context"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/connectors/codebuddycliacp/internal/service"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func TestDescribe_kind(t *testing.T) {
	t.Parallel()
	d, err := service.New().Describe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if d.ProtocolMajor != backendplugin.ProtocolMajorV2 || d.ProtocolMinor != backendplugin.ProtocolMinorRawToolResult {
		t.Fatalf("protocol offer = %d.%d, want %d.%d", d.ProtocolMajor, d.ProtocolMinor, backendplugin.ProtocolMajorV2, backendplugin.ProtocolMinorRawToolResult)
	}
	hasOrderedItems := false
	for _, feat := range d.Features {
		if feat.Name == backendplugin.FeatureOrderedItems {
			hasOrderedItems = true
			if feat.Required {
				t.Fatalf("FeatureOrderedItems must be optional (Required false) in %v", d.Features)
			}
		}
	}
	if !hasOrderedItems {
		t.Fatalf("missing FeatureOrderedItems in described features %v", d.Features)
	}
	if len(d.Factories) != 1 || d.Factories[0].Kind != "codebuddycliacp" {
		t.Fatalf("%+v", d.Factories)
	}
	if d.Factories[0].AccessScope != backendplugin.AccessScopeLocalOnly {
		t.Fatalf("scope=%s", d.Factories[0].AccessScope)
	}
	if d.Factories[0].ProcessSharing != backendplugin.ProcessSharingPerInstance {
		t.Fatalf("sharing=%s", d.Factories[0].ProcessSharing)
	}
	if d.Factories[0].CredentialMode != backendplugin.CredentialModeNone {
		t.Fatalf("credential=%s", d.Factories[0].CredentialMode)
	}
	if d.ProtocolMinor < backendplugin.ProtocolMinorProxyOwnedSessionID ||
		!slices.ContainsFunc(d.Features, func(f backendplugin.Feature) bool { return f.Name == backendplugin.FeatureProxyOwnedSessionID }) {
		t.Fatal("connector must negotiate authoritative session IDs for runtime reuse")
	}
	if !d.Factories[0].SupportsDynamicInventory {
		t.Fatal("dynamic inventory must be advertised")
	}
}
