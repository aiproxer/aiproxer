package runtimebundle

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/osenv"
	"github.com/aiproxer/aiproxer/pkg/aipruntime/hostadmission"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"gopkg.in/yaml.v3"
)

func TestLivePolicyAttachmentStartupRefusal(t *testing.T) {
	t.Setenv("AIP_RELOAD_MANAGEMENT_ADDRESS", "")
	path := MaterializeExampleConfigForTest(t, filepath.Join("..", "..", "..", "config", "examples", "dogfood-local-stub.yaml"))
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(body, []byte("\nenterprise_limits: {startup: {}}\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                         string
		capable, factory, prep, bind bool
	}{
		{name: "oss"},
		{name: "no factory", capable: true},
		{name: "missing pair", capable: true, factory: true},
		{name: "prepare only", capable: true, factory: true, prep: true},
		{name: "bind only", capable: true, factory: true, bind: true},
		{name: "no management", capable: true, factory: true, prep: true, bind: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := hostBuildInput{ConfigPath: path, LogWriter: io.Discard, Mandatory: aipsdk.StandardDistributionRequirements(), HandlerComposer: stubHandlerComposer}
			var closed int
			if tc.capable {
				in.EnterpriseCapabilities = config.CapabilitySet{config.CapabilityLiveLimits: true}
			}
			if tc.factory {
				in.HostAdmission = func(hostadmission.Input) (hostadmission.Hooks, error) {
					h := hostadmission.Hooks{Close: func() error { closed++; return nil }}
					if tc.prep {
						h.PreparePolicy = func(context.Context, yaml.Node) (func(), error) { return nil, nil }
					}
					if tc.bind {
						h.BindPolicyCommands = func(hostadmission.PolicyCommandExecutor) {}
					}
					return h, nil
				}
			}
			host, err := buildHost(t.Context(), in, defaultHostBuildOps(), osenv.Process{})
			if err == nil || host != nil {
				cleanupHost(t, host)
				t.Fatalf("invalid startup accepted: host=%p error=%v", host, err)
			}
			if tc.factory && closed != 1 || !tc.factory && closed != 0 {
				t.Fatalf("cleanup count=%d", closed)
			}
		})
	}
}

func TestHostAdmission_AttachmentCleanupOnRollbackAndClose(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"factory error", "invalid hooks", "compile error", "close"} {
		t.Run(stage, func(t *testing.T) {
			path := MaterializeExampleConfigForTest(t, filepath.Join("..", "..", "..", "config", "examples", "dogfood-local-stub.yaml"))
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(body, []byte("\nhost_admission: {enabled: true}\n")...), 0o600); err != nil {
				t.Fatal(err)
			}
			var built, closed int
			fault := errors.New("injected attachment fault")
			in := hostBuildInput{
				ConfigPath: path, LogWriter: io.Discard, Mandatory: aipsdk.StandardDistributionRequirements(),
				HandlerComposer: stubHandlerComposer,
				HostAdmission: func(hostadmission.Input) (hostadmission.Hooks, error) {
					built++
					hooks := hostadmission.Hooks{
						HTTP: func(next http.Handler) http.Handler { return next },
						Close: func() error {
							closed++
							return nil
						},
					}
					switch stage {
					case "factory error":
						return hooks, fault
					case "invalid hooks":
						hooks.HTTP = nil
						hooks.Listener = func(l net.Listener) net.Listener { return l }
					}
					return hooks, nil
				},
			}
			ops := defaultHostBuildOps()
			if stage == "compile error" {
				ops.compile = func(context.Context, *ProcessServices, *config.Config, HandlerComposer) (GenerationRuntime, error) {
					return nil, fault
				}
			}
			host, err := buildHost(t.Context(), in, ops, osenv.Process{})
			if stage == "close" {
				if err != nil || closed != 0 {
					t.Fatalf("build=%v premature closes=%d", err, closed)
				}
				for range 2 {
					if err := host.Close(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
			} else if err == nil || host != nil {
				cleanupHost(t, host)
				t.Fatalf("%s did not roll back: host=%p err=%v", stage, host, err)
			}
			if built != 1 || closed != 1 {
				t.Fatalf("attachment built %d times, closed %d times; want one of each", built, closed)
			}
		})
	}
}
