package runtimebundle

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/core/controlplane"
	"github.com/aiproxer/aiproxer/internal/infra/osenv"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
)

func BuildOptionalUsageHostForTest(ctx context.Context, input BuildHostInput, store controlplane.Store) (*Host, error) {
	ops := defaultHostBuildOps()
	ops.process = func(ctx context.Context, in processBuildInput) (*ProcessServices, error) {
		return NewProcessServices(ctx, ProcessServicesInput{
			Cfg: in.Cfg, Log: in.Logger, HostEnv: in.HostEnv, Tracing: in.Tracing,
			PluginHost: in.PluginHost, PluginArtifacts: in.PluginArtifacts,
			PluginResourcePool: in.PluginResourcePool, PluginStagingDir: in.PluginStagingDir,
			Opts: &BuildOptions{
				PluginRegistry: in.Registry, Production: in.Production,
				Infra:   InfraOptions{OutboundTracing: in.Tracing.Active, ProcessTracing: in.Tracing},
				Testing: TestingOptions{ControlPlaneStoreOverride: store},
			},
		})
	}
	return buildHost(ctx, input, ops, osenv.Process{})
}

func OptionalUsageObserverForTest(host *Host) usage.Observer {
	return host.process.controlPlane.usageObserver()
}
