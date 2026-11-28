package runtime

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicompat"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestWireUpstreamHTTPErrorKeepsBodyOutOfAttemptDiagnostics(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	const privateText = "synthetic-private-provider-text"
	const summary = "test-provider: upstream HTTP 400"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, privateText)
	}))
	t.Cleanup(upstream.Close)

	ex, _, store := setupTestExecutor(t)
	attempts := &attemptSpyStore{Store: store}
	ex.Store = attempts
	wire := openaicompat.WireOpenPrimitives{
		ProviderID: "test-provider",
		BaseURL:    upstream.URL,
		Flavor:     openaicompat.FlavorChat,
		HTTPClient: upstream.Client(),
	}
	ex.Backends = map[string]execbackend.Backend{"default": {OpenWire: wire.OpenWire}}
	src := newTestSource(`{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}]}`)
	acc := makeTestAcceptedAssessment(t, "gen-1", "openai-chat", src, true)
	ctx := execview.WithPrincipal(t.Context(), execview.PrincipalView{ID: "usr-1"})

	_, err := ex.ExecuteLargeBody(ctx, acc, src)
	var upstreamErr *openaicompat.HTTPError
	require.ErrorAs(t, err, &upstreamErr)
	require.Equal(t, summary, upstreamErr.Error())
	status, ok := aipapi.ProviderAnswerStatus(err)
	require.True(t, ok)
	require.Equal(t, http.StatusBadRequest, status)

	rows := attempts.Records()
	require.Len(t, rows, 1)
	require.Equal(t, aipapi.AttemptSurfacedFailure, rows[0].Outcome)
	require.Equal(t, summary, rows[0].Reason)

	handler, err := diag.AttemptsHandler(store)
	require.NoError(t, err)
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/attempts?a_leg_id="+url.QueryEscape(rows[0].ALegID), nil)
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), summary)
	require.NotContains(t, rec.Body.String(), privateText)

	var exceptionMessages []string
	for _, span := range spans.Ended() {
		if span.Name() != "aip.executor.backend_wire_open" {
			continue
		}
		for _, event := range span.Events() {
			for _, attr := range event.Attributes {
				if attr.Key == "exception.message" {
					exceptionMessages = append(exceptionMessages, attr.Value.AsString())
				}
			}
		}
	}
	require.Equal(t, []string{summary}, exceptionMessages)
}
