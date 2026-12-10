package frontendpipe

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/frontends/jsonguard"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
)

const benchModel = "wire-backend:bench-model"

// benchIngressBody builds a representative create envelope: the model member
// first, then a messages array of small role/content pairs. Bodies of these
// sizes carry many values, so tracker work that scales with token count shows
// up instead of hiding behind one large opaque string.
func benchIngressBody(size int) []byte {
	const (
		head    = `{"model":"` + benchModel + `","messages":[`
		tail    = `]}`
		itemPre = `{"role":"user","content":"`
		itemSuf = `"},`
		filler  = 192
	)
	perItem := len(itemPre) + filler + len(itemSuf)
	n := max(0, (size-len(head)-len(tail))/perItem)
	body := make([]byte, 0, size)
	body = append(body, head...)
	for i := range n {
		if i > 0 {
			body = append(body, ',')
		}
		body = append(body, itemPre...)
		body = append(body, strings.Repeat("x", filler)...)
		body = append(body, `"}`...)
	}
	return append(body, tail...)
}

// BenchmarkIngressRouteModel measures the standard shared ingress route
// decision for one body: the JSON preflight the pipeline already runs plus the
// model extraction it feeds. legacy_route pays a second full-body
// map[string]json.RawMessage decode; scanned_route reuses the preflight scan.
func BenchmarkIngressRouteModel(b *testing.B) {
	ctx := context.Background()
	prefixes := routeselect.NewPrefixSet([]string{"wire-backend"})
	const defaultRoute = "wire-backend:default-model"
	limits := jsonguard.Limits{MaxBytes: 32 << 20}
	spec := &Spec[struct{}]{
		Config:             Config{RoutePrefixes: prefixes, DefaultRouteSelector: defaultRoute},
		RouteFromBodyModel: true,
	}

	for _, size := range []int{64 << 10, 1 << 20, 4 << 20} {
		body := benchIngressBody(size)
		name := strconv.Itoa(size>>10) + "KiB"
		if size >= 1<<20 {
			name = strconv.Itoa(size>>20) + "MiB"
		}
		b.Run(name, func(b *testing.B) {
			b.SetBytes(int64(len(body)))

			b.Run("preflight_only", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := jsonguard.PreflightWithContext(ctx, body, limits); err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("preflight_model_tracker", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, _, _, err := preflightBody(ctx, body, limits, true); err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run("legacy_route", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := jsonguard.PreflightWithContext(ctx, body, limits); err != nil {
						b.Fatal(err)
					}
					model, _ := routeselect.ModelFromBody(body)
					_ = prefixes.ResolveNamedModel(ctx, model, defaultRoute)
				}
			})

			b.Run("scanned_route", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					span, ok, _, err := preflightBody(ctx, body, limits, true)
					if err != nil {
						b.Fatal(err)
					}
					_ = namedModelRoute(ctx, spec, body, modelFromSpan(body, span, ok))
				}
			})
		})
	}
}
