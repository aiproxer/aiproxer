package diag

import (
	"net/http"
	"net/http/pprof"
	"runtime/metrics"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// PprofHandler serves standard library pprof endpoints under prefix (e.g. "/debug/pprof").
// prefix must be non-empty after trimming; trailing slashes are stripped. Returns nil if prefix is empty.
//
// Mount with mux.Handle(prefix+"/", h) so the index page resolves at prefix+"/".
func PprofHandler(prefix string) http.Handler {
	prefix = strings.TrimSpace(prefix)
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix == "" {
		return nil
	}
	m := http.NewServeMux()
	m.HandleFunc("/", pprof.Index)
	m.HandleFunc("/cmdline", pprof.Cmdline)
	m.HandleFunc("/profile", pprof.Profile)
	m.HandleFunc("/symbol", pprof.Symbol)
	m.HandleFunc("/trace", pprof.Trace)
	m.Handle("/allocs", pprof.Handler("allocs"))
	m.Handle("/block", pprof.Handler("block"))
	m.Handle("/goroutine", pprof.Handler("goroutine"))
	m.Handle("/heap", pprof.Handler("heap"))
	m.Handle("/mutex", pprof.Handler("mutex"))
	m.Handle("/threadcreate", pprof.Handler("threadcreate"))
	m.HandleFunc("GET /runtime-cpu", runtimeCPUHandler)
	return http.StripPrefix(prefix, m)
}

func runtimeCPUHandler(w http.ResponseWriter, _ *http.Request) {
	samples := []metrics.Sample{
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
		{Name: "/cpu/classes/total:cpu-seconds"},
		{Name: "/cpu/classes/idle:cpu-seconds"},
	}
	metrics.Read(samples)
	for _, s := range samples {
		if s.Value.Kind() != metrics.KindFloat64 {
			http.Error(w, "runtime CPU metrics unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = jsoncodec.NewEncoder(w).Encode(map[string]float64{
		"gc_seconds":    samples[0].Value.Float64(),
		"total_seconds": samples[1].Value.Float64(),
		"idle_seconds":  samples[2].Value.Float64(),
	})
}
