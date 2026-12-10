package stdhttp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	mgmtreload "github.com/aiproxer/aiproxer/internal/stdhttp/admin/configreload"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

func admissionListener(host GenerationServeHost) func(net.Listener) net.Listener {
	if admission, ok := host.(interface {
		AdmissionListener() func(net.Listener) net.Listener
	}); ok {
		return admission.AdmissionListener()
	}
	return nil
}

func startGenerationManagement(ctx context.Context, in *GenerationHostInput, handler http.Handler, isolatedControl bool) error {
	unavailable := errors.New("stdhttp: socket admission requires a separate management listener (set " + mgmtreload.AddressEnv + " and required bearer)")
	if isolatedControl && (!in.ManagementFromEnvironment || in.Management != nil) {
		return unavailable
	}
	if !in.ManagementFromEnvironment || in.Management != nil {
		return nil
	}
	coord, ok := in.Host.(mgmtreload.ReloadCoordinator)
	if !ok {
		return errors.New("stdhttp: host does not support management")
	}
	var control http.Handler
	if isolatedControl {
		control = controlOnlyHandler(handler)
	}
	management, err := mgmtreload.StartFromEnvironmentWithAuthorizer(ctx, in.Config, in.Log, coord, control, in.ManagementAuthorizer)
	if management != nil {
		in.Management = management
	}
	if err == nil && isolatedControl && management == nil {
		return unavailable
	}
	return err
}

func hostAdmissionHandler(mux *http.ServeMux, wrap func(http.Handler) http.Handler, next http.Handler) http.Handler {
	if wrap == nil {
		return next
	}
	limited := wrap(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, _ := mux.Handler(r)
		control := httpcontract.IsControlRoute(h, r)
		if r.Context().Value(controlOnlyKey{}) != nil && !control {
			if r.ProtoMajor == 1 && r.ContentLength != 0 {
				w.Header().Set("Connection", "close")
				_ = http.NewResponseController(w).SetReadDeadline(time.Now())
			}
			http.NotFound(w, r)
			return
		}
		if control || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		limited.ServeHTTP(w, r)
	})
}

func mountAdmissionProbes(mux *http.ServeMux, cfg *config.Config, wrap func(http.Handler) http.Handler) error {
	if wrap == nil {
		return nil
	}
	healthPath := cfg.Diagnostics.HealthPath
	if healthPath == "" {
		healthPath = defaultHealthPath
	}
	return callMount(func() error {
		for _, path := range []string{defaultHealthPath, "/readyz"} {
			if cfg.Diagnostics.Enabled && healthPath == path {
				continue
			}
			mux.Handle(path, httpcontract.ControlRoute(diag.HealthHandler()))
		}
		return nil
	})
}

type controlOnlyKey struct{}

// Only the separate process management listener sets this restriction. Every
// generation still uses its normal auth and exact mounted-route selection.
func controlOnlyHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), controlOnlyKey{}, true)))
	})
}

func serveHTTP(srv *http.Server, wrap func(net.Listener) net.Listener) error {
	if wrap == nil {
		return listenAndServe(srv)
	}
	addr := srv.Addr
	if addr == "" {
		addr = ":http"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer func() {
		if ln != nil {
			_ = ln.Close()
		}
	}()
	wrapped := wrap(ln)
	if wrapped == nil {
		return errors.New("stdhttp: admission returned a nil listener")
	}
	ln = nil // Server.Serve owns the wrapped listener from here.
	return srv.Serve(wrapped)
}
