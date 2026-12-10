package runtimebundle

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/aiproxer/aiproxer/internal/core/modelregistry"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	modelregistryfile "github.com/aiproxer/aiproxer/internal/infra/modelregistry/filestore"
	"github.com/aiproxer/aiproxer/internal/pluginreg"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
)

// modelRuntime holds the catalog, built backends, route prefixes, and
// model-registry runtime produced by [buildModelRuntime].
type modelRuntime struct {
	Catalog         *modelcatalog.CatalogRuntime
	Backends        map[string]execbackend.Backend
	RoutePrefixes   []string
	RegistryRuntime *modelregistry.Runtime
	Registry        *modelregistry.Registry
	// BackendKinds maps instance IDs to factory kinds frozen for this generation.
	BackendKinds   map[string]string
	NativeBindings map[string]nativeBinding
}

// buildModelRuntime runs catalog -> backends -> registry -> strict-accounting.
// Generation-owned cleanup is registered solely on bctx.Ledger (req Resource Ledger).
func buildModelRuntime(ctx context.Context, bctx buildContext, upstream *http.Client, profiles *standardplugins.PreparedProviderProfiles, authority *modelregistryfile.WriteAuthority) (_ *modelRuntime, err error) {
	// The caller owns the ledger and must receive an error to roll it back.
	defer func() {
		if r := recover(); r != nil {
			err = safety.Capture(safety.BoundaryBackend, "build_model_runtime", r)
		}
	}()
	cfg, parent, reg := bctx.Cfg, bctx.Parent, bctx.Opts.PluginRegistry
	catalog, err := startModelCatalog(parent, cfg, upstream, bctx.Log, bctx.Ledger)
	if err != nil {
		return nil, err
	}
	// Backend factories and native enrollment share one candidate credential
	// snapshot; serving paths never read credentials from the environment.
	credSnapshot, err := standardplugins.SnapshotCandidateCredentials(bctx.HostEnv, cfg)
	if err != nil {
		return nil, fmt.Errorf("runtimebundle: upstream credentials: %w", err)
	}

	backends, inventories, routePrefixes, err := buildBackends(ctx, cfg, reg, upstream, pluginreg.BackendFactoryDeps{
		Identity:            cfg.Identity,
		MaxRequestBodyBytes: cfg.Server.EffectiveMaxRequestBodyBytesForBudget(),
		PreparedSendProfile: bctx.Opts.Production.BillingPreparedSendProfile,
		Credentials:         credSnapshot,
	}, bctx.Ledger, profiles)
	if err != nil {
		return nil, fmt.Errorf("runtimebundle: %w", err)
	}
	// Post-activation ownership: merge resolved external route prefixes and
	// reject collisions before any GenerationRuntime publication.
	if err := validateCandidateResolvedOwnership(cfg, reg, inventories); err != nil {
		return nil, err
	}
	nativeBindings, err := compileNativeBindings(cfg.NativeAPIs, bctx.Opts.Production.NativeEnrollment, backends, credSnapshot, upstream, time.Now())
	if err != nil {
		return nil, err
	}
	modelRegistryRuntime, modelRegistry, err := startModelRegistryRuntime(ctx, parent, cfg.ModelInventory, inventories, routePrefixes, bctx.Log, bctx.Ledger, authority)
	if err != nil {
		return nil, fmt.Errorf("runtimebundle: model registry: %w", err)
	}
	modelRegistryRuntime.GuardBackendOpens(backends)
	if cfg.Accounting.StrictAuthoritative {
		for id, be := range backends {
			if be.FinalizeBilling == nil {
				return nil, fmt.Errorf("runtimebundle: accounting strict_authoritative requires billing finalizer for backend %q", id)
			}
		}
	}
	return &modelRuntime{
		Catalog:         catalog,
		Backends:        backends,
		RoutePrefixes:   routePrefixes,
		RegistryRuntime: modelRegistryRuntime,
		Registry:        modelRegistry,
		BackendKinds:    backendKindInventory(inventories),
		NativeBindings:  nativeBindings,
	}, nil
}

// backendKindInventory copies the trusted per-instance factory kinds out of the
// build inventories into an immutable generation-owned map. Rebuilding the map
// per generation keeps published generations isolated from later reloads.
func backendKindInventory(inventories []modelregistry.BackendInventory) map[string]string {
	if len(inventories) == 0 {
		return nil
	}
	kinds := make(map[string]string, len(inventories))
	for _, inv := range inventories {
		id := strings.TrimSpace(inv.BackendID)
		if id == "" {
			continue
		}
		kinds[id] = inv.Kind
	}
	if len(kinds) == 0 {
		return nil
	}
	return kinds
}

func buildBackends(
	ctx context.Context,
	cfg *config.Config,
	reg *pluginreg.Registry,
	upstream *http.Client,
	backendDeps pluginreg.BackendFactoryDeps,
	ledger *ResourceLedger,
	profiles *standardplugins.PreparedProviderProfiles,
) (map[string]execbackend.Backend, []modelregistry.BackendInventory, []string, error) {
	backends := make(map[string]execbackend.Backend, len(cfg.Plugins.Backends))
	inventories := make([]modelregistry.BackendInventory, 0, len(cfg.Plugins.Backends))
	rawPrefixes := make([]string, 0, len(cfg.Plugins.Backends))
	var nilLedgerRollback []func() error
	if err := resolveEnabledBackendFactories(cfg, reg); err != nil {
		return nil, nil, nil, err
	}
	modelInventoryFetchTimeout := cfg.ModelInventory.FetchTimeoutDuration()
	for _, p := range cfg.Plugins.Backends {
		if !p.Enabled {
			continue
		}
		fid := p.FactoryID()
		iid := p.InstanceID()
		res, err := profiles.BuildBackendWithLifecycleContext(ctx, reg, fid, iid, p.Config, upstream, backendDeps.ForInstance(iid))
		if res.Cleanup != nil {
			cleanup := res.Cleanup
			// Once-safe + transport-gone normalization before ledger ownership so
			// generation Close/Rollback share one cleanup owner with assembly.
			safe := func() error {
				return normalizePluginCleanupErr(cleanup())
			}
			if ledger != nil {
				ledger.AddClose("plugin-cleanup:"+iid, PhaseClose, safe)
			} else {
				nilLedgerRollback = RegisterPluginBuildCleanup(nilLedgerRollback, cleanup)
			}
		}
		be := res.Backend
		hooks := optionalBackendHooksFromBackend(be)
		inst := WrapBackendInstance(be, hooks)
		owns := be.Close != nil || hooks.Start != nil || hooks.Stop != nil || hooks.CleanupIdleTransports != nil
		if owns {
			if ledger != nil {
				ledger.AddClose("backend:"+iid, PhaseClose, inst.Close)
			} else {
				nilLedgerRollback = append(nilLedgerRollback, inst.Close)
			}
		}
		if err != nil {
			buildErr := fmt.Errorf("backend instance %s (factory %s): %w", iid, fid, err)
			if ledger == nil {
				return nil, nil, nil, withDisposedClosers(buildErr, nilLedgerRollback)
			}
			return nil, nil, nil, buildErr
		}
		wrapped := inst.AsBackend()
		wrapped.IgnoreOptionalClientTools = acpBackendDefault(p.IgnoreOptionalClientTools, fid)
		wrapped.OmitClientSystemPrompt = acpBackendDefault(p.OmitClientSystemPrompt, fid)
		wrapped.UseContextWorkspace = isACPBackend(fid)
		wrapped.Start = nil
		wrapped.Stop = nil
		wrapped.CleanupIdleTransports = nil
		wrapped.PreflightCapability = nil
		if hooks.PreflightCapability != nil {
			wrapped.PreflightCapability = func(ctx context.Context) (execbackend.CapabilityPreflight, error) {
				res, err := inst.PreflightCapability(ctx)
				return execbackend.CapabilityPreflight{
					Ready: res.Ready, Billable: res.Billable, Description: res.Description,
				}, err
			}
		}

		if ledger != nil {
			if hooks.Start != nil {
				ledger.AddAction("backend:"+iid+":start", PhasePrepare, inst.Start, nil)
			}
			wrapped.Close = nil
		} else if owns {
			wrapped.Close = inst.Close
		}
		backends[iid] = wrapped
		rawPrefixes = append(rawPrefixes, be.BackendPrefixes...)
		inventories = append(inventories, modelregistry.BackendInventory{
			BackendID: iid, Kind: fid, BackendPrefixes: be.BackendPrefixes,
			Provider: be.ModelInventory, FetchTimeout: modelInventoryFetchTimeout,
		})
	}
	return backends, inventories, routing.FilterRoutePrefixes(rawPrefixes), nil
}

func optionalBackendHooksFromBackend(be execbackend.Backend) OptionalBackendHooks {
	hooks := OptionalBackendHooks{
		Start: be.Start, Stop: be.Stop, CleanupIdleTransports: be.CleanupIdleTransports,
	}
	if be.PreflightCapability != nil {
		preflight := be.PreflightCapability
		hooks.PreflightCapability = func(ctx context.Context) (BackendPreflightResult, error) {
			res, err := preflight(ctx)
			if err != nil {
				return BackendPreflightResult{}, err
			}
			return BackendPreflightResult{
				Ready: res.Ready, Billable: res.Billable, Description: res.Description,
			}, nil
		}
	}
	return hooks
}

func resolveEnabledBackendFactories(cfg *config.Config, reg *pluginreg.Registry) error {
	if cfg == nil {
		return fmt.Errorf("runtimebundle: nil config")
	}
	enabled := make([]string, 0, len(cfg.Plugins.Backends))
	for _, p := range cfg.Plugins.Backends {
		if !p.Enabled {
			continue
		}
		enabled = append(enabled, p.FactoryID())
	}
	if err := pluginreg.ResolveEnabledAgainstRegistry(enabled, reg); err != nil {
		return fmt.Errorf("runtimebundle: %w", err)
	}
	return nil
}
