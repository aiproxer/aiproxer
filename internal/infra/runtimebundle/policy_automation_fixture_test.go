package runtimebundle

import (
	"context"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/infra/osenv"
)

// BuildPolicyAutomationHostForTest supplies only the existing private outbound
// client seam; all authorities and stock Host construction stages remain real.
func BuildPolicyAutomationHostForTest(ctx context.Context, in BuildHostInput, client *http.Client) (*Host, error) {
	ops := defaultHostBuildOps()
	ops.process = func(ctx context.Context, in processBuildInput) (*ProcessServices, error) {
		return NewProcessServices(ctx, ProcessServicesInput{
			Cfg: in.Cfg, Log: in.Logger, HostEnv: in.HostEnv, Tracing: in.Tracing,
			Opts:               &BuildOptions{PluginRegistry: in.Registry, Infra: InfraOptions{HTTPClient: client, ProcessTracing: in.Tracing}, Production: in.Production},
			PluginResourcePool: in.PluginResourcePool, PluginHost: in.PluginHost, PluginArtifacts: in.PluginArtifacts, PluginStagingDir: in.PluginStagingDir,
		})
	}
	return buildHost(ctx, in, ops, osenv.Process{})
}
