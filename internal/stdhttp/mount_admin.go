package stdhttp

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/config"
	cpadmin "github.com/aiproxer/aiproxer/internal/stdhttp/admin/controlplane"
	adminkeepwarm "github.com/aiproxer/aiproxer/internal/stdhttp/admin/keepwarm"
	adminaccounting "github.com/aiproxer/aiproxer/internal/stdhttp/admin/tokenaccounting"
	stdauth "github.com/aiproxer/aiproxer/internal/stdhttp/auth"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/transport/httpauth"
)

type mountAccountingAdminInput struct {
	LogCtx     context.Context
	Mux        *http.ServeMux
	Cfg        *config.Config
	Log        *slog.Logger
	Operations HTTPOperationsInput
}

type adminMountsInput struct {
	LogCtx    context.Context
	Mux       *http.ServeMux
	Cfg       *config.Config
	Log       *slog.Logger
	Mounts    []AdminMount
	Providers []httpauth.Provider
}

// adminMountBuiltinPaths reserves the built-in operator paths.
var adminMountBuiltinPaths = []string{"/admin/keepwarm", "/admin/session-features"}

// mountAdminMounts validates all caller routes then mounts them behind admin auth.
// An empty secret mounts nothing: wrapDiagnostics would otherwise pass through.
// callMount catches any residual mux conflict.
func mountAdminMounts(in adminMountsInput) error {
	if in.Mux == nil || in.Cfg == nil || len(in.Mounts) == 0 {
		return nil
	}
	mounts, err := validateAdminMounts(in.Mounts, in.Cfg)
	if err != nil {
		return err
	}
	for _, mount := range mounts {
		if !mount.ScopeAuthenticated && strings.TrimSpace(in.Cfg.Diagnostics.SharedSecret) == "" {
			if in.Log != nil {
				in.Log.WarnContext(in.LogCtx, "admin mount skipped: diagnostics shared_secret is empty", slog.String("path", mount.Path))
			}
			continue
		}
		handler := http.StripPrefix(mount.Path, mount.Handler)
		var protected http.Handler
		if mount.ScopeAuthenticated {
			protected = httpcontract.ControlRoute(stdauth.ManagementGrantGuard(in.Providers, handler))
		} else {
			protected = wrapDiagnostics(in.Cfg, handler)
		}
		path := mount.Path
		if err := callMount(func() error {
			in.Mux.Handle(path, protected)
			in.Mux.Handle(path+"/", protected)
			return nil
		}); err != nil {
			return err
		}
		if in.Log != nil {
			in.Log.InfoContext(in.LogCtx, "protected admin mount served", "path", path)
		}
	}
	return nil
}

// validateAdminMounts rejects collisions with the literal and configured route inventory.
func validateAdminMounts(mounts []AdminMount, cfg *config.Config) ([]AdminMount, error) {
	normalized := make([]AdminMount, 0, len(mounts))
	reserved := adminMountReservedPaths(cfg)
	for _, mount := range mounts {
		if mount.Handler == nil {
			return nil, fmt.Errorf("stdhttp: admin mount %q has no handler", mount.Path)
		}
		path, err := normalizeAdminMountPath(mount.Path)
		if err != nil {
			return nil, fmt.Errorf("stdhttp: admin mount %q: %w", mount.Path, err)
		}
		for _, other := range normalized {
			if adminMountPathsOverlap(path, other.Path) {
				return nil, fmt.Errorf("stdhttp: admin mount %q overlaps the registered admin mount %q", path, other.Path)
			}
		}
		for _, existing := range reserved {
			if adminMountPathsOverlap(path, existing) {
				return nil, fmt.Errorf("stdhttp: admin mount %q overlaps the protected operator path %q", path, existing)
			}
		}
		normalized = append(normalized, AdminMount{Path: path, Handler: mount.Handler, ScopeAuthenticated: mount.ScopeAuthenticated})
	}
	return normalized, nil
}

// adminMountReservedPaths excludes the configured billing reports path so its
// Enterprise registration can mount it; duplicate registrations remain invalid.
func adminMountReservedPaths(cfg *config.Config) []string {
	reserved := append([]string(nil), adminMountBuiltinPaths...)
	reportsPath := strings.TrimSuffix(strings.TrimSpace(cfg.Accounting.Billing.ReportsPath), "/")
	for _, configured := range config.ConfiguredDataPlanePaths(cfg) {
		if reportsPath != "" && configured == reportsPath {
			continue
		}
		reserved = append(reserved, configured)
	}
	return reserved
}

// normalizeAdminMountPath requires a literal path strictly below /admin/.
func normalizeAdminMountPath(path string) (string, error) {
	if err := httpcontract.ValidateOperatorRoutePath("admin mount path", path); err != nil {
		return "", err
	}
	normalized, err := httpcontract.NormalizePath(path)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(normalized, "/admin/") {
		return "", fmt.Errorf("must be a literal path below /admin/")
	}
	return normalized, nil
}

func adminMountPathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func mountKeepwarmAdmin(in mountAccountingAdminInput) {
	if in.Mux == nil || in.Cfg == nil || !in.Operations.KeepwarmAdminEnabled || in.Operations.KeepwarmAdmin.Service == nil {
		return
	}
	// Keep-warm mutates session policy, so an empty secret must leave it unmounted.
	if strings.TrimSpace(in.Cfg.Diagnostics.SharedSecret) == "" {
		if in.Log != nil {
			in.Log.WarnContext(in.LogCtx, "keep-warm admin disabled: diagnostics shared_secret is empty")
		}
		return
	}
	path := "/admin/keepwarm"
	opts := in.Operations.KeepwarmAdmin
	h := adminkeepwarm.NewHandler(opts)
	in.Mux.Handle(path, wrapDiagnostics(in.Cfg, http.StripPrefix(path, h)))
	in.Mux.Handle(path+"/", wrapDiagnostics(in.Cfg, http.StripPrefix(path, h)))
	if opts.ReconciliationMounted != nil && opts.Enabled && opts.Reconciliation != nil && opts.ResolveALegID != nil {
		opts.ReconciliationMounted()
	}
	if in.Log != nil {
		in.Log.InfoContext(in.LogCtx, "keep-warm admin mounted", "path", path)
	}
}

func mountAccountingAdmin(in mountAccountingAdminInput) {
	mux, cfg, log, ops := in.Mux, in.Cfg, in.Log, in.Operations
	logCtx := in.LogCtx
	if !cfg.Accounting.Admin.Enabled {
		return
	}
	path := strings.TrimSpace(cfg.Accounting.Admin.Path)
	if path == "" {
		return
	}
	h := adminaccounting.NewHandler(adminaccounting.Options{
		Enabled:      true,
		MaxBodyBytes: cfg.Accounting.Admin.MaxBodyBytes,
		Service:      ops.TokenAccountingAdmin,
	})
	mux.Handle(path, wrapDiagnostics(cfg, h))
	log.InfoContext(logCtx, "token accounting admin mounted", "path", path)
}

type controlPlaneQueryMount struct {
	LogCtx     context.Context
	Mux        *http.ServeMux
	Cfg        *config.Config
	Log        *slog.Logger
	Operations HTTPOperationsInput
}

// mountControlPlaneQuery exposes protected operator queries only when enabled
// and authenticated; absent capability, service or secret leaves the route unmounted.
func mountControlPlaneQuery(in controlPlaneQueryMount) {
	mux, cfg, log, ops := in.Mux, in.Cfg, in.Log, in.Operations
	logCtx := in.LogCtx
	if mux == nil || cfg == nil {
		return
	}
	if !config.ControlPlaneQueryEffectivelyExposed(cfg) {
		return
	}
	if strings.TrimSpace(cfg.Diagnostics.SharedSecret) == "" {
		if log != nil {
			log.WarnContext(
				logCtx, "control-plane query config enabled but diagnostics shared_secret is empty; mounting disabled (query surface would be unauthenticated)",
				slog.String("component", "control_plane"),
				slog.String("notice", "shared_secret_required"),
			)
		}
		return
	}
	if ops.ControlPlaneQueries == nil {
		if log != nil {
			log.WarnContext(
				logCtx, "control-plane query config enabled but no query service wired; mounting disabled",
				slog.String("component", "control_plane"),
				slog.String("notice", "query_service_unavailable"),
			)
		}
		return
	}
	base := strings.TrimSuffix(strings.TrimSpace(cfg.ControlPlane.Query.PathPrefix), "/")
	if base == "" {
		return
	}
	handler := cpadmin.NewHandler(cpadmin.Options{
		Queries:         ops.ControlPlaneQueries,
		ReadinessReport: ops.ReadinessReport,
	})
	protected := wrapDiagnostics(cfg, http.StripPrefix(base, handler))
	mux.Handle(base, protected)
	mux.Handle(base+"/", protected)
	if log != nil {
		log.InfoContext(logCtx, "control-plane query mounted", "path", base)
	}
}

type accountingAuthorityQueryMount struct {
	LogCtx     context.Context
	Mux        *http.ServeMux
	Cfg        *config.Config
	Log        *slog.Logger
	Security   HTTPSecurityInput
	Operations HTTPOperationsInput
}

// mountAccountingAuthorityQuery requires explicit authority exposure and a shared secret.
func mountAccountingAuthorityQuery(in accountingAuthorityQueryMount) {
	mux, cfg, log, sec, ops := in.Mux, in.Cfg, in.Log, in.Security, in.Operations
	logCtx := in.LogCtx
	if mux == nil || cfg == nil {
		return
	}
	if !config.AuthorityQueryEffectivelyExposed(cfg) {
		return
	}
	if strings.TrimSpace(cfg.Diagnostics.SharedSecret) == "" {
		if log != nil {
			log.WarnContext(
				logCtx, "accounting authority query config enabled but diagnostics shared_secret is empty; mounting disabled",
				slog.String("component", "accounting_authority"),
				slog.String("notice", "shared_secret_required"),
			)
		}
		return
	}
	if sec.UsageAuthority == nil {
		if log != nil {
			log.WarnContext(
				logCtx, "accounting authority query config enabled but no authority service wired; mounting disabled",
				slog.String("component", "accounting_authority"),
				slog.String("notice", "authority_service_unavailable"),
			)
		}
		return
	}
	base := strings.TrimSuffix(strings.TrimSpace(cfg.Accounting.Authority.Query.PathPrefix), "/")
	if base == "" {
		return
	}
	accHandler := cpadmin.NewAccountingAuthorityHandler(cpadmin.AuthorityOptions{
		Queries:         sec.UsageAuthority,
		DefaultPageSize: cfg.Accounting.Authority.Query.DefaultPageSize,
		MaxPageSize:     cfg.Accounting.Authority.Query.MaxPageSize,
	})
	handler := http.Handler(accHandler)
	if ops.ConcurrencyProvider != nil {
		leaseHandler := cpadmin.NewConcurrencyAuthorityHandler(cpadmin.ConcurrencyOptions{
			Provider:        ops.ConcurrencyProvider,
			Service:         sec.ConcurrencyAuthority,
			DefaultPageSize: cfg.Accounting.Authority.Query.DefaultPageSize,
			MaxPageSize:     cfg.Accounting.Authority.Query.MaxPageSize,
		})
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := strings.TrimPrefix(r.URL.Path, "/")
			if strings.HasPrefix(path, "leases") {
				leaseHandler.ServeHTTP(w, r)
				return
			}
			accHandler.ServeHTTP(w, r)
		})
	}
	protected := wrapDiagnostics(cfg, http.StripPrefix(base, handler))
	mux.Handle(base, protected)
	mux.Handle(base+"/", protected)
	if log != nil {
		log.InfoContext(logCtx, "accounting authority query mounted", "path", base)
	}
}

type routeOverrideAdminMount struct {
	LogCtx     context.Context
	Mux        *http.ServeMux
	Cfg        *config.Config
	Log        *slog.Logger
	Operations HTTPOperationsInput
}

// mountRouteOverrideAdmin uses the generation-bound handler and normal access-auth stack.
func mountRouteOverrideAdmin(in routeOverrideAdminMount) {
	mux, cfg, log, ops := in.Mux, in.Cfg, in.Log, in.Operations
	if mux == nil || cfg == nil || ops.RouteOverrideAdmin == nil {
		return
	}
	if !cfg.Routing.OverrideAdmin.Enabled {
		return
	}
	prefix := strings.TrimSuffix(config.RoutingOverrideAdminPathPrefix(cfg), "/")
	if prefix == "" {
		return
	}
	protected := wrapDiagnostics(cfg, http.StripPrefix(prefix, ops.RouteOverrideAdmin))
	mux.Handle(prefix, protected)
	mux.Handle(prefix+"/", protected)
	if log != nil {
		log.InfoContext(in.LogCtx, "routing override admin mounted", "path", prefix)
	}
}
