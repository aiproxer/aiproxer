package service

import (
	"context"
	"fmt"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/connectors/codebuddycliacp/internal/product"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
)

// Service is the executable plugin service for the CodeBuddy CLI ACP backend.
type Service struct {
	Starter acp.ProcessStarter
}

// New returns the plugin service.
func New() *Service { return &Service{} }

func (s *Service) Describe(context.Context) (backendplugin.PluginDescriptor, error) {
	return backendplugin.PluginDescriptor{
		ProtocolMajor: backendplugin.ProtocolMajorV2, ProtocolMinor: backendplugin.ProtocolMinorRawToolResult,
		PluginID: "com.aiproxer.backend.codebuddycliacp", Version: "0.1.0", BuildID: "localdev",
		Features: []backendplugin.Feature{
			{Name: backendplugin.FeatureRawToolResult},
			{Name: backendplugin.FeatureCancellationHandshake},
			{Name: backendplugin.FeatureProxyOwnedSessionID},
			{Name: backendplugin.FeatureOrderedItems},
		},
		Factories: []backendplugin.FactoryDescriptor{{
			Kind: FactoryKind, DisplayName: "CodeBuddy CLI ACP",
			Description:              "External CodeBuddy CLI ACP connector",
			CredentialMode:           backendplugin.CredentialModeNone,
			AccessScope:              backendplugin.AccessScopeLocalOnly,
			RoutePrefixes:            []string{FactoryKind},
			SupportsDynamicInventory: true,
			ProcessSharing:           backendplugin.ProcessSharingPerInstance,
			StaticCapabilities:       backendplugin.CapabilitySummary{Streaming: true},
			TransportCapabilities:    backendplugin.TransportCapabilitySummary{Cancellation: true, BidirectionalStream: true},
		}},
	}, nil
}

func (s *Service) Configure(_ context.Context, req backendplugin.ConfigureRequest) (backendplugin.ConfiguredInstance, error) {
	if req.FactoryKind != "" && req.FactoryKind != FactoryKind {
		return nil, fmt.Errorf("codebuddycliacp: unexpected factory kind %q", req.FactoryKind)
	}
	cfg, err := ParseConfigYAML(req.ConfigYAML)
	if err != nil {
		return nil, err
	}
	cfg.DefaultWorkspace, err = acp.LocalWorkspace(cfg.DefaultWorkspace, FactoryKind, req.InstanceID)
	if err != nil {
		return nil, err
	}
	pc, err := cfg.toProduct()
	if err != nil {
		return nil, err
	}
	var eng *product.Engine
	if s != nil && s.Starter != nil {
		eng = product.NewWithStarter(pc, s.Starter)
	} else {
		eng, err = product.New(pc)
		if err != nil {
			return nil, err
		}
	}
	return &instance{eng: eng}, nil
}

type instance struct {
	eng *product.Engine
}

func (i *instance) Resolve(_ context.Context, model *string) (backendplugin.ResolvedProfile, error) {
	var id string
	if model != nil {
		id = *model
	}
	return backendplugin.ResolvedProfile{
		Capabilities:             backendplugin.CapabilitySummary{Streaming: true, Reasoning: i.eng.SupportsReasoning(id)},
		TransportCapabilities:    backendplugin.TransportCapabilitySummary{Cancellation: true, BidirectionalStream: true},
		SupportsDynamicInventory: true,
		RoutePrefixes:            []string{FactoryKind},
		EvidenceSource:           "codebuddycliacp",
		ProfileVersion:           "1",
	}, nil
}

type modelReasoningProvider interface {
	SupportsReasoning(native string) bool
}

func (i *instance) ListModels(ctx context.Context, max uint32) (backendplugin.ListModelsResponse, error) {
	if i.eng == nil || i.eng.Inventory == nil {
		return backendplugin.ListModelsResponse{}, nil
	}
	snap, err := i.eng.Inventory.LoadModels(ctx)
	if err != nil {
		return backendplugin.ListModelsResponse{}, err
	}
	capabilities, _ := i.eng.Inventory.(modelReasoningProvider)
	out := make([]backendplugin.ModelDescriptor, 0, len(snap.Models))
	for _, m := range snap.Models {
		caps := backendplugin.CapabilitySummary{Streaming: true}
		if capabilities != nil {
			caps.Reasoning = capabilities.SupportsReasoning(m.NativeID)
		}
		out = append(out, backendplugin.ModelDescriptor{
			CanonicalModelID: m.CanonicalID, NativeModelID: m.NativeID, FactoryKind: FactoryKind,
			Capabilities: caps, IsDefault: m.IsDefault,
		})
		// The response bound truncates this response only. The connector-owned
		// allowlist was already replaced by the full snapshot in LoadModels.
		if max > 0 && uint32(len(out)) >= max {
			break
		}
	}
	return backendplugin.ListModelsResponse{Models: out, InventorySource: "codebuddycliacp", FetchedUnixMS: snap.LoadedAt.UnixMilli()}, nil
}

func (i *instance) Close(context.Context) error {
	if i.eng == nil {
		return nil
	}
	return i.eng.Close()
}

func (i *instance) Execute(stream backendplugin.ExecuteStream) error {
	return backendplugin.ForwardExecute(stream, func(ctx context.Context, _ backendplugin.Invocation, call aipapi.Call) (aipapi.ManagedEventStream, error) {
		if i == nil || i.eng == nil {
			return nil, fmt.Errorf("codebuddycliacp: engine not configured")
		}
		return i.eng.Open(ctx, &call)
	})
}

var (
	_ backendplugin.Service            = (*Service)(nil)
	_ backendplugin.ConfiguredInstance = (*instance)(nil)
)
