package stdhttp

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

func TestHostAdmission_ControlOnlyUsesMountedRoute(t *testing.T) {
	mux := http.NewServeMux()
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.Handle("/custom/metrics", httpcontract.ControlRoute(ok))
	mux.Handle("POST /v1/responses/{id}/cancel", httpcontract.ControlRoute(ok))
	mux.Handle(aLegCancelPrefix, httpcontract.ControlRouteWhen(ok, func(r *http.Request) bool {
		_, valid := aLegIDFromCancelPath(r.URL.Path)
		return r.Method == http.MethodPost && valid
	}))
	mux.Handle("/healthz/inference", ok)
	mux.Handle("/v1/responses", ok)
	mux.Handle("/admin/unknown", ok)
	denied := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	}
	if err := mountAdmissionProbes(mux, &config.Config{}, denied); err != nil {
		t.Fatal(err)
	}
	gate := hostAdmissionHandler(mux, denied, mux)
	for _, tc := range []struct {
		method, path  string
		data, control int
	}{
		{http.MethodGet, "/healthz", 200, 200},
		{http.MethodGet, "/readyz", 200, 200},
		{http.MethodGet, "/custom/metrics", 204, 204},
		{http.MethodPost, "/v1/responses/id/cancel", 204, 204},
		{http.MethodPost, "/aip/v1/a-legs/id/cancel", 204, 204},
		{http.MethodGet, "/aip/v1/a-legs/id/cancel", 503, 404},
		{http.MethodPost, "/aip/v1/a-legs/id/unknown", 503, 404},
		{http.MethodGet, "/v1/responses/id/cancel", 503, 404},
		{http.MethodPost, "/v1/responses", 503, 404},
		{http.MethodPost, "/healthz/inference", 503, 404},
		{http.MethodPost, "/admin/unknown", 503, 404},
		{http.MethodOptions, "/v1/responses", 204, 404},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			for _, srv := range []struct {
				h    http.Handler
				want int
			}{{gate, tc.data}, {controlOnlyHandler(gate), tc.control}} {
				w := httptest.NewRecorder()
				srv.h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
				if w.Code != srv.want {
					t.Fatalf("status = %d, want %d", w.Code, srv.want)
				}
			}
		})
	}
}

func TestHostAdmission_DisabledReturnsOriginalHandler(t *testing.T) {
	mux := http.NewServeMux()
	if err := mountAdmissionProbes(mux, &config.Config{}, nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/healthz", "/readyz"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("disabled admission mounted %s: status = %d", path, w.Code)
		}
	}
	if got := hostAdmissionHandler(mux, nil, mux); got != mux {
		t.Fatal("disabled wraps handler")
	}
}
