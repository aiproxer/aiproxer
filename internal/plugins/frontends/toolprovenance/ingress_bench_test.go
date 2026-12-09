package toolprovenance_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type carrierExecutor struct {
	check func(*aipapi.Call)
}

func (e carrierExecutor) Execute(_ context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
	e.check(call)
	return aipapi.NewFixedEventStream([]aipapi.Event{
		{Kind: aipapi.EventResponseStarted},
		{Kind: aipapi.EventMessageStarted},
		{Kind: aipapi.EventTextDelta, Delta: "ok"},
		{Kind: aipapi.EventResponseFinished},
	}), nil
}
func (carrierExecutor) CancelALeg(context.Context, aipapi.ALegCancelRequest) error { return nil }
func (carrierExecutor) WallClock() func() time.Time                                { return nil }

func carrierHandler(protocol string, exec carrierExecutor) (http.Handler, string) {
	switch protocol {
	case "chat":
		return &openailegacy.Handler{Exec: exec, DefaultRouteSelector: "stub:m"}, "/v1/chat/completions"
	case "responses":
		return &openairesponses.Handler{Exec: exec, DefaultRouteSelector: "stub:m"}, "/v1/responses"
	default:
		return &anthropic.Handler{Exec: exec, DefaultRouteSelector: "stub:m"}, "/v1/messages"
	}
}

func carrierDeclaration(protocol, schema string) string {
	switch protocol {
	case "chat":
		return `[{"type":"function","function":{"name":"f","description":"original","parameters":` + schema + `}}]`
	case "responses":
		return `[{"type":"function","name":"f","description":"original","parameters":` + schema + `}]`
	default:
		return `[{"name":"f","description":"original","input_schema":` + schema + `}]`
	}
}

func carrierEnvelope(protocol, history, members string) string {
	field := "messages"
	if protocol == "responses" {
		field = "input"
	}
	return `{"model":"m","max_tokens":32,"` + field + `":` + history + members + `}`
}

// BenchmarkCarrierIngress uses the stock handlers through preflight, decode,
// call validation and a fixed executor response. Messages smaller than the
// spill fragment threshold exercise exact replay when a ledger is installed.
func BenchmarkCarrierIngress(b *testing.B) {
	for _, protocol := range []string{"chat", "responses", "messages"} {
		for _, size := range []int{64 << 10, 1 << 20, 4 << 20} {
			members := `,"tools":` + carrierDeclaration(protocol, `{"type":"object"}`)
			const pre, post = `{"role":"user","content":"`, `"}`
			count := size / (8 << 10)
			padding := size - len(carrierEnvelope(protocol, "[]", members)) - count*(len(pre)+len(post)) - (count - 1)
			items := make([]string, count)
			for i := range items {
				n := padding / count
				if i == 0 {
					n += padding % count
				}
				items[i] = pre + strings.Repeat("x", n) + post
			}
			body := []byte(carrierEnvelope(protocol, "["+strings.Join(items, ",")+"]", members))
			for _, mode := range []string{"buffered", "capture"} {
				b.Run(fmt.Sprintf("%s/%dKiB/%s", protocol, size>>10, mode), func(b *testing.B) {
					ctx := b.Context()
					if mode == "capture" {
						ctx = frontendpipe.WithCanonicalSpillLedger(ctx, spill.NewLedger())
					}
					calls := 0
					h, path := carrierHandler(protocol, carrierExecutor{check: func(call *aipapi.Call) {
						calls++
						if len(call.Tools) != 1 {
							b.Fatalf("tools=%d", len(call.Tools))
						}
						if digest, status := call.Tools[0].OriginalSchemaDigest(true); digest == "" || status != "valid" {
							b.Fatalf("certificate %q %q", digest, status)
						}
					}})
					b.SetBytes(int64(len(body)))
					b.ReportAllocs()
					for b.Loop() {
						rec := httptest.NewRecorder()
						h.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body)))
						if rec.Code != http.StatusOK {
							b.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
						}
					}
					if calls != b.N {
						b.Fatalf("calls=%d iterations=%d", calls, b.N)
					}
				})
			}
		}
	}
}
