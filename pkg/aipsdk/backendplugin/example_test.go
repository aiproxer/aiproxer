package backendplugin_test

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

func ExamplePluginDescriptor_Validate() {
	descriptor := backendplugin.PluginDescriptor{
		ProtocolMajor: backendplugin.ProtocolMajorV2,
		ProtocolMinor: backendplugin.ProtocolMinorOrderedItems,
		PluginID:      "com.example.backend",
		Version:       "0.1.0",
		Features:      []backendplugin.Feature{{Name: backendplugin.FeatureOrderedItems}},
		Factories: []backendplugin.FactoryDescriptor{{
			Kind:           "example",
			CredentialMode: backendplugin.CredentialModeNone,
			AccessScope:    backendplugin.AccessScopeAny,
			ProcessSharing: backendplugin.ProcessSharingPerInstance,
		}},
	}
	if err := descriptor.Validate(); err != nil {
		fmt.Println("invalid:", err)
		return
	}
	fmt.Println("valid")
	// Output: valid
}

func ExampleNegotiate() {
	host := backendplugin.ProtocolOffer{
		Major:                   backendplugin.ProtocolMajorV2,
		Minor:                   backendplugin.ProtocolMinorStreamingBlobs,
		DisableTransportRetries: true,
		Features: []backendplugin.Feature{
			{Name: backendplugin.FeatureOrderedItems},
			{Name: backendplugin.FeatureCancellationHandshake},
		},
	}
	plugin := backendplugin.ProtocolOffer{
		Major:                   backendplugin.ProtocolMajorV2,
		Minor:                   backendplugin.ProtocolMinorCancellationHandshake,
		DisableTransportRetries: true,
		Features: []backendplugin.Feature{
			{Name: backendplugin.FeatureOrderedItems},
			{Name: backendplugin.FeatureCancellationHandshake},
		},
	}
	negotiation, err := backendplugin.Negotiate(host, plugin)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(negotiation.Compatible, negotiation.NegotiatedMinor, negotiation.EnabledFeatures)
	// Output: true 8 [cancellation_handshake_v1 ordered_items]
}
