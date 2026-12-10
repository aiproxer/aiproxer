package runtimebundle_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

func TestDiscoveredConnector_RequestBodyLimit(t *testing.T) {
	t.Parallel()
	path := runtimebundle.MaterializeExampleConfigForTest(t, dogfoodLocalStubRelPath)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	configAt := func(limit string) string {
		return strings.Replace(string(raw), "server:\n", "server:\n  max_request_body_bytes: "+limit+"\n", 1)
	}
	atomicReplaceFile(t, path, configAt("4096"))
	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      path,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       io.Discard,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
	})
	if err != nil {
		t.Fatal(err)
	}
	hostServeCleanup(t, host)

	post := func(t *testing.T, size, wantStatus int) {
		t.Helper()
		const prefix = `{"model":"stub-default","messages":[{"role":"user","content":"`
		const suffix = `"}]}`
		body := prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		host.HTTPHandler().ServeHTTP(rec, req)
		if rec.Code != wantStatus || (wantStatus == http.StatusOK && !strings.Contains(rec.Body.String(), "[dogfood] local stub")) {
			t.Fatalf("body of %d bytes: status=%d want %d, response=%s", size, rec.Code, wantStatus, rec.Body.String())
		}
	}

	t.Run("encoding overhead", func(t *testing.T) {
		post(t, 4097, http.StatusRequestEntityTooLarge)
		post(t, 4060, http.StatusOK)
	})
	t.Run("reload with the same connector config", func(t *testing.T) {
		post(t, 256<<10, http.StatusRequestEntityTooLarge)
		atomicReplaceFile(t, path, configAt("262144"))
		if result := host.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI}); result.Category != sdkreload.ResultPublished {
			t.Fatalf("reload: %+v", result)
		}
		post(t, 250<<10, http.StatusOK)
	})
	t.Run("negotiated frames above the default gRPC receive limit", func(t *testing.T) {
		atomicReplaceFile(t, path, configAt("6291456"))
		if result := host.Reload(t.Context(), sdkreload.Trigger{Kind: sdkreload.TriggerAPI}); result.Category != sdkreload.ResultPublished {
			t.Fatalf("reload: %+v", result)
		}
		post(t, 5<<20, http.StatusOK)
	})
}
