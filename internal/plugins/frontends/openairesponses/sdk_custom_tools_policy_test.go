package openairesponses_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
	"github.com/stretchr/testify/require"
)

// Approved req 2.2. The compatibility projection is configurable, and both
// losses are content-free diagnostics. The strict candidate must perform no I/O.
func TestSDKCustomToolProjectionPolicy(t *testing.T) {
	for _, strict := range []bool{false, true} {
		name := "degrade"
		if strict {
			name = "reject"
		}
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			v := customSDKVariants()[1]
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, v.collected)
			}))
			t.Cleanup(upstream.Close)
			var log bytes.Buffer
			client := customSDKClient(t, v.backend(upstream.URL+"/v1", upstream.Client()), func(ex *runtime.Executor) {
				ex.Log = slog.New(slog.NewTextHandler(&log, nil))
				if strict {
					ex.ProtocolCompatibility = config.ProtocolReject
				}
			})
			response, err := client.Responses.New(t.Context(), responses.ResponseNewParams{
				Model: "gpt-4o-mini",
				Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("apply_patch")},
				Tools: []responses.ToolUnionParam{{OfCustom: &responses.CustomToolParam{
					Name: "apply_patch", Format: shared.CustomToolInputFormatParamOfGrammar("start: \"private_example\"", "lark"),
				}}},
			})
			if strict {
				var apiErr *openai.Error
				require.ErrorAs(t, err, &apiErr)
				require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
				require.Contains(t, apiErr.Message, "custom_tools")
				require.Zero(t, requests.Load())
				require.NotContains(t, log.String(), "custom_tool_projected_to_function")
				return
			}
			require.NoError(t, err)
			require.Equal(t, "custom_tool_call", response.Output[0].Type)
			require.EqualValues(t, 1, requests.Load())
			observations := log.String()
			require.Equal(t, 1, strings.Count(observations, "reason=custom_tool_projected_to_function"))
			require.Equal(t, 1, strings.Count(observations, "reason=custom_tool_grammar_unenforced"))
			require.NotContains(t, observations, "private_example")
		})
	}
}
