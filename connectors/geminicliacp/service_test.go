package geminicliacp_test

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/connectors/geminicliacp/internal/service"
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
	if len(d.Factories) != 1 || d.Factories[0].Kind != "geminicliacp" {
		t.Fatalf("%+v", d.Factories)
	}
	if d.Factories[0].AccessScope != backendplugin.AccessScopeLocalOnly {
		t.Fatalf("scope=%s", d.Factories[0].AccessScope)
	}
}
