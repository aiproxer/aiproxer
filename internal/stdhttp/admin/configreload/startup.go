package configreload

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/core/accessmode"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
)

// TokenEnv is the dedicated startup-fixed bearer source for the
// management reload API (req 12.5). It is never taken from data-plane cookies,
// local API keys, or request bodies.
const TokenEnv = "AIP_RELOAD_MANAGEMENT_TOKEN"

// AddressEnv is the explicit startup-fixed management bind.
// Empty disables the optional listener, preserving existing startup behavior and
// allowing multiple proxy instances on one host without a fixed-port collision.
const AddressEnv = "AIP_RELOAD_MANAGEMENT_ADDRESS"

// resolveStartupOptions builds startup-fixed management options. An empty
// address disables management. Single-user loopback may use local trust;
// multi-user or non-loopback requires a dedicated strong bearer. An explicit
// non-loopback address is the required bind opt-in.
func resolveStartupOptions(cfg *config.Config) (Options, bool, error) {
	if cfg == nil {
		return Options{}, false, fmt.Errorf("aipstd: nil config")
	}
	mode, err := cfg.EffectiveAccessMode()
	if err != nil {
		return Options{}, false, fmt.Errorf("aipstd: access mode: %w", err)
	}
	address := strings.TrimSpace(os.Getenv(AddressEnv))
	if address == "" {
		return Options{}, false, nil
	}

	loopback := config.IsExplicitLoopbackListenAddress(address)
	token := strings.TrimSpace(os.Getenv(TokenEnv))
	needsBearer := mode == accessmode.ModeMultiUser || !loopback
	if needsBearer && token == "" {
		return Options{}, false, nil
	}
	if token != "" && utf8.RuneCountInString(token) < MinBearerSecretRunes {
		return Options{}, false, fmt.Errorf(
			"aipstd: %s bearer token must be at least %d Unicode code points",
			TokenEnv, MinBearerSecretRunes,
		)
	}

	opts := Options{
		Address:          address,
		AccessMode:       mode,
		AllowNonLoopback: !loopback,
	}
	switch mode {
	case accessmode.ModeMultiUser:
		opts.AuthMode = AuthModeBearer
		opts.BearerToken = token
	case accessmode.ModeSingleUser:
		if loopback && token == "" {
			opts.AuthMode = AuthModeLocalTrust
		} else {
			opts.AuthMode = AuthModeBearer
			opts.BearerToken = token
		}
	default:
		return Options{}, false, fmt.Errorf("aipstd: unknown access mode %q", mode)
	}
	if err := opts.Validate(); err != nil {
		return Options{}, false, err
	}
	return opts, true, nil
}

// RequirePolicyManagement checks the protected control-plane startup contract
// before a host can publish a process-policy attachment.
func RequirePolicyManagement(cfg *config.Config) error {
	opts, enabled, err := resolveStartupOptions(cfg)
	if err != nil {
		return err
	}
	if !enabled || opts.AuthMode != AuthModeBearer || strings.TrimSpace(cfg.Diagnostics.SharedSecret) == "" {
		return fmt.Errorf("aipstd: process policy requires separate management with strong bearer and diagnostics shared secret")
	}
	if config.IsExplicitLoopbackListenAddress(cfg.Server.Address) && !config.IsExplicitLoopbackListenAddress(opts.Address) {
		return fmt.Errorf("aipstd: control-plane fallback cannot widen a loopback data-plane bind")
	}
	return nil
}

// StartFromEnvironment starts the opt-in process management listener.
// It returns (nil, nil) when disabled or a required bearer is absent.
func StartFromEnvironment(ctx context.Context, cfg *config.Config, log *slog.Logger, coord ReloadCoordinator, control http.Handler) (*Server, error) {
	return StartFromEnvironmentWithAuthorizer(ctx, cfg, log, coord, control, nil)
}

// StartFromEnvironmentWithAuthorizer starts the opt-in process management
// listener with an attached startup-fixed grant authorizer. A nil authorizer
// preserves the legacy authentication behavior.
func StartFromEnvironmentWithAuthorizer(ctx context.Context, cfg *config.Config, log *slog.Logger, coord ReloadCoordinator, control http.Handler, authorizer management.Authorizer) (*Server, error) {
	if coord == nil {
		return nil, fmt.Errorf("aipstd: nil reload coordinator")
	}
	if cfg.RuntimePolicyConfigured() {
		if err := RequirePolicyManagement(cfg); err != nil {
			return nil, err
		}
	}
	opts, enable, err := resolveStartupOptions(cfg)
	if err != nil {
		return nil, err
	}
	if authorizer != nil && strings.TrimSpace(os.Getenv(AddressEnv)) != "" && strings.TrimSpace(os.Getenv(TokenEnv)) == "" {
		return nil, fmt.Errorf("aipstd: attached management authorizer requires %s", TokenEnv)
	}
	if !enable {
		if log != nil {
			log.WarnContext(
				ctx,
				"management reload API disabled: set "+AddressEnv+
					" and, for multi_user/non-loopback, "+TokenEnv,
			)
		}
		return nil, nil
	}
	if control != nil && config.IsExplicitLoopbackListenAddress(cfg.Server.Address) && !config.IsExplicitLoopbackListenAddress(opts.Address) {
		return nil, fmt.Errorf("aipstd: control-plane fallback cannot widen a loopback data-plane bind")
	}
	opts.ControlHandler = control
	opts.Authorizer = authorizer
	srv, err := New(opts, coord)
	if err != nil {
		return nil, err
	}
	if log != nil {
		srv.handler.log = log
	}
	if err := srv.Start(ctx); err != nil {
		return nil, err
	}
	if log != nil {
		log.InfoContext(
			ctx, "management listening",
			"addr", srv.Addr(),
			"auth_mode", string(opts.AuthMode),
		)
	}
	return srv, nil
}
