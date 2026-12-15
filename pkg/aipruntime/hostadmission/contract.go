// Package hostadmission defines the neutral HTTP host attachment contract.
package hostadmission

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/netip"

	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/prometheus/client_golang/prometheus"
	"gopkg.in/yaml.v3"
)

// Input carries the process's startup configuration and observability surfaces.
type Input struct {
	Settings       yaml.Node
	RuntimePolicy  yaml.Node
	Authenticated  bool
	ClientIPSource string
	TrustedProxies []netip.Prefix
	Log            *slog.Logger
	Metrics        prometheus.Registerer
}

// Hooks is a process-lifetime transport and HTTP middleware attachment.
// A zero value leaves both serve paths unchanged. A listener wrapper requires an HTTP wrapper,
// so the host can expose control routes independently of the limited listener.
// Close transfers cleanup ownership to the host, including on startup rollback.
type Hooks struct {
	Listener func(net.Listener) net.Listener
	HTTP     func(http.Handler) http.Handler
	Close    func() error
	// PreparePolicy and BindPolicyCommands are paired optional process-policy hooks.
	PreparePolicy      PreparePolicy
	BindPolicyCommands func(PolicyCommandExecutor)
}

// PreparePolicy prepares a detached immutable candidate. The returned commit is
// local, infallible, and invoked at most once; nil means semantic no-op.
type PreparePolicy func(context.Context, yaml.Node) (commit func(), err error)

// PolicyCommand admits a preparation through the host reload coordinator.
type PolicyCommand func(context.Context, func(context.Context) (commit func(), err error)) (sdkreload.Result, error)

// PolicyCommandExecutor is the narrow capability handed to the attachment
// at bind time: it admits preparations through the coordinator without
// transferring the coordinator as a callable value.
type PolicyCommandExecutor interface {
	PolicyCommand(context.Context, func(context.Context) (commit func(), err error)) (sdkreload.Result, error)
}

// PolicyRejection is a finite, value-free reason from the process attachment.
// Category must be invalid or restart-required. Reason must not contain input values.
type PolicyRejection struct {
	Category sdkreload.ResultCategory
	Reason   string
}

func (e *PolicyRejection) Error() string { return e.Reason }

// Factory receives the validated startup snapshot once, before the first generation publishes.
// All policy, counters and refusal rendering belong to the caller.
type Factory func(Input) (Hooks, error)
