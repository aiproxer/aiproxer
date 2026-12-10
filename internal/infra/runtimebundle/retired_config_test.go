package runtimebundle_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/stretchr/testify/require"
)

func TestRetiredLargePayloadConfigRejected(t *testing.T) {
	t.Parallel()
	const key = "large_payload_fast_path"
	writeRetiredConfig := func(t *testing.T, path string) {
		t.Helper()
		writeDogfood(t, path, "", func(raw []byte) []byte {
			require.Contains(t, string(raw), "server:\n")
			return bytes.Replace(raw, []byte("server:\n"), []byte("server:\n  "+key+":\n    enabled: false\n"), 1)
		})
	}
	buildInput := func(path string) runtimebundle.BuildHostInput {
		return runtimebundle.BuildHostInput{
			ConfigPath:      path,
			Mandatory:       aipsdk.StandardDistributionRequirements(),
			LogWriter:       io.Discard,
			HandlerComposer: stdhttp.ComposeStandardHTTP,
		}
	}
	t.Run("startup", func(t *testing.T) {
		path := newDogfoodConfig(t, "")
		writeRetiredConfig(t, path)
		host, err := runtimebundle.BuildHost(t.Context(), buildInput(path))
		hostServeCleanup(t, host)
		var loadErr *config.LoadError
		require.ErrorAs(t, err, &loadErr)
		require.Equal(t, config.CategoryUnknownCoreField, loadErr.Category)
		require.ErrorContains(t, err, key)
		require.Nil(t, host)
	})
	t.Run("reload", func(t *testing.T) {
		path := newDogfoodConfig(t, "")
		host, err := runtimebundle.BuildHost(t.Context(), buildInput(path))
		require.NoError(t, err)
		hostServeCleanup(t, host)
		active := host.ActiveGenerationID()
		request := func() *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			host.HTTPHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
			return rec
		}
		before := request()
		require.Equal(t, http.StatusOK, before.Code)

		writeRetiredConfig(t, path)
		res := reloadHost(t, host, "retired-config")
		require.Equal(t, sdkreload.ResultInvalid, res.Category)
		require.Equal(t, "load", res.ReasonCategory)
		require.Equal(t, active, res.ActiveGeneration)
		require.Equal(t, active, host.ActiveGenerationID())
		after := request()
		require.Equal(t, http.StatusOK, after.Code)
		require.JSONEq(t, before.Body.String(), after.Body.String())
	})
}
