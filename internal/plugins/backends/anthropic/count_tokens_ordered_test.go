package anthropic

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	frontend "github.com/aiproxer/aiproxer/internal/plugins/frontends/anthropic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/stretchr/testify/require"
)

// judge/F1: automatic cache control must not prevent the existing count-only
// projection from reaching the provider. Cache controls are generation options,
// not part of the count endpoint payload.
func TestTokenCounter_DecodedAutomaticCacheReachesProvider(t *testing.T) {
	for _, control := range []string{"", `,"cache_control":{"type":"ephemeral"}`} {
		t.Run(control, func(t *testing.T) {
			body := `{"model":"fixture","max_tokens":64` + control + `,"system":"instructions","messages":[{"role":"user","content":"hello"}]}`
			decoded, err := frontend.DecodeMessageRequest([]byte(body), frontend.DecodeOptions{RouteSelector: "anthropic:fixture"})
			require.NoError(t, err)
			require.True(t, decoded.Call.HasItemAuthority())
			require.NotEmpty(t, decoded.Call.Items)
			var sent []byte
			calls := 0
			counter := NewTokenCounter(Config{BaseURL: "https://example.invalid", APIKey: "fixture", HTTPClient: &http.Client{Transport: countOrderedTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, "/v1/messages/count_tokens", r.URL.Path)
				var readErr error
				sent, readErr = io.ReadAll(r.Body)
				require.NoError(t, readErr)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"input_tokens":7}`)), Header: make(http.Header)}, nil
			})}})
			result, err := counter.CountCall(t.Context(), app.CountCallInput{Backend: ID, Model: "fixture", Call: *decoded.Call})
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			// Existing count API wire contract: https://platform.claude.com/docs/en/api/messages/count_tokens
			require.JSONEq(t, `{"model":"fixture","system":[{"type":"text","text":"instructions"}],"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}],"tools":null}`, string(sent))
			require.Equal(t, 7, result.InputTokens)
			require.Equal(t, 7, result.TotalTokens)
			require.True(t, result.TotalTokensPresent)
			require.Equal(t, aipapi.UsageSourceProviderCountAPI, result.Accounting.Source)
			require.Equal(t, aipapi.UsageAuthorityAuthoritative, result.Accounting.Authority)
			_, present, err := decoded.Call.AutomaticCacheControl()
			require.NoError(t, err)
			require.Equal(t, control != "", present)
			require.True(t, decoded.Call.HasItemAuthority())
		})
	}
}

type countOrderedTransport func(*http.Request) (*http.Response, error)

func (f countOrderedTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
