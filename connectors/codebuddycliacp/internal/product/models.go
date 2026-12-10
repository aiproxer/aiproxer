package product

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
)

// defaultDiscoveryTimeout bounds one-shot ACP model enumeration. It covers
// Node-based CLI cold start while staying inside the host per-backend fetch
// timeout so a stalled agent cannot strand inventory refresh.
const defaultDiscoveryTimeout = 30 * time.Second

// sessionModelsProvider enumerates CodeBuddy models by spawning the agent
// one-shot and reading the models state of the ACP session/new response. No
// prompt is sent. Successful enumeration is authoritative: exactly the
// advertised models are returned and published to the connector-owned
// allowlist. Failures are explicit operational errors, so the host can apply
// its cached-enumeration fallback and a failed refresh never replaces a valid
// inventory with an empty success.
type sessionModelsProvider struct {
	spec      *codebuddySpec
	starter   acp.ProcessStarter
	workspace string
	timeout   time.Duration
}

func newSessionModelsProvider(spec *codebuddySpec, starter acp.ProcessStarter, workspace string) sessionModelsProvider {
	return sessionModelsProvider{
		spec:      spec,
		starter:   starter,
		workspace: strings.TrimSpace(workspace),
		timeout:   defaultDiscoveryTimeout,
	}
}

func (p sessionModelsProvider) SupportsReasoning(native string) bool {
	return p.spec.SupportsReasoning(native)
}

// discoveryContext bounds one enumeration only when the caller supplied no
// deadline of its own. A caller deadline is authoritative: the host model
// inventory fetch budget must not be silently shortened by this provider.
func discoveryContext(ctx context.Context, fallback time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	if fallback <= 0 {
		fallback = defaultDiscoveryTimeout
	}
	return context.WithTimeout(ctx, fallback)
}

func (p sessionModelsProvider) LoadModels(ctx context.Context) (modelinventory.Snapshot, error) {
	if ctx == nil {
		return modelinventory.Snapshot{}, modelinventory.ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return modelinventory.Snapshot{}, err
	}
	if p.spec == nil {
		return modelinventory.Snapshot{}, &modelinventory.OperationalError{
			Code: modelinventory.ErrorCodeUnavailable,
			Err:  errors.New("codebuddy models: nil connector spec"),
		}
	}
	// Discovery sends no prompt; a neutral temp directory is enough when the
	// operator has not configured a default workspace for live turns.
	workspace := p.workspace
	if workspace == "" {
		workspace = os.TempDir()
	}
	cmd, cwd, env, err := p.spec.BuildInventoryCommand(workspace)
	if err != nil {
		return modelinventory.Snapshot{}, &modelinventory.OperationalError{
			Code: modelinventory.ErrorCodeUnavailable,
			Err:  fmt.Errorf("codebuddy models: build command: %w", err),
		}
	}
	hp := p.spec.HandshakeProfile()
	hp.SessionNewCwd = workspace
	dctx, cancel := discoveryContext(ctx, p.timeout)
	defer cancel()
	discovered, err := acp.DiscoverSessionModelsWithOptions(
		dctx, cmd, cwd, env, p.starter, hp,
		acp.TransportOptions{RefuseOutOfTurnRequests: true},
	)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return modelinventory.Snapshot{}, err
		}
		return modelinventory.Snapshot{}, &modelinventory.OperationalError{
			Code: modelinventory.ErrorCodeUnavailable,
			Err:  fmt.Errorf("codebuddy models: %w", classifyCodeBuddyRPC(err)),
		}
	}
	models := make([]modelinventory.Model, 0, len(discovered.Available))
	reasoning := make(map[string]bool, len(discovered.Available))
	defaultID := strings.TrimSpace(discovered.CurrentID)
	if p.spec.cfg.Model != "" {
		defaultID = acp.ResolveVendorModel(vendorPrefix, "", "", p.spec.cfg.Model)
	}
	for _, m := range discovered.Available {
		native := strings.TrimSpace(m.ModelID)
		if native == "" {
			continue
		}
		display := strings.TrimSpace(m.Name)
		if display == "" {
			display = native
		}
		models = append(models, modelinventory.Model{
			CanonicalID: vendorPrefix + "/" + native,
			NativeID:    native,
			DisplayName: display,
			IsDefault:   native == defaultID,
		})
		var meta struct {
			SupportsReasoning bool `json:"supportsReasoning"`
		}
		if len(m.Meta) > 0 && jsoncodec.Unmarshal(m.Meta, &meta) == nil {
			reasoning[native] = meta.SupportsReasoning
		}
	}
	if len(models) == 0 {
		return modelinventory.Snapshot{}, &modelinventory.OperationalError{
			Code: modelinventory.ErrorCodeEmpty,
			Err:  errors.New("codebuddy models: agent advertised no models"),
		}
	}
	p.spec.publishInventory(models, reasoning)
	return modelinventory.Snapshot{
		Source:   modelinventory.SourceRemote,
		LoadedAt: time.Now().UTC(),
		Models:   models,
		Warnings: []string{},
	}, nil
}
