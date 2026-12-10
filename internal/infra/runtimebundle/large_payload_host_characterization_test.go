package runtimebundle_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

type declinedNativeResponsesSeam struct{}

func (declinedNativeResponsesSeam) ServeNativeResponses(context.Context, http.ResponseWriter, *http.Request, aipsdk.NativeResponsesSeamRequest) bool {
	return false
}

func TestStandardHTTPBorrowsProcessSpillLedgerAcrossReload(t *testing.T) {
	t.Parallel()
	path := newDogfoodConfig(t, "")
	const decodeBudget = 128 << 10
	writeConfig := func(headers string) {
		writeDogfood(t, path, "", func(raw []byte) []byte {
			return bytes.Replace(raw, []byte("server:\n"), []byte("server:\n  max_request_body_bytes: 131072\n  max_inflight_decode_bytes: 131072\n"+headers), 1)
		})
	}
	writeConfig("")
	type projection struct {
		spill *spill.Ledger
		gzip  *semaphore.Weighted
	}
	projections := make(chan projection, 2)
	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:             path,
		Mandatory:              aipsdk.StandardDistributionRequirements(),
		LogWriter:              io.Discard,
		EnterpriseCapabilities: config.CapabilitySet{config.CapabilityNativeBatch: true},
		Production:             runtimebundle.ProductionOptions{NativeResponsesSeam: declinedNativeResponsesSeam{}},
		HandlerComposer: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
			native, _ := in.Frontends.NativeResponsesSeam.(httpcontract.NativeResponsesMount)
			projections <- projection{spill: in.Frontends.SpillLedger, gzip: native.GzipReplayBudget}
			return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
		},
	})
	require.NoError(t, err)
	hostServeCleanup(t, host)
	require.NotNil(t, hostActiveExecutor(t, host))
	first := <-projections
	require.NotNil(t, first.spill)
	require.Same(t, runtimebundle.HostProcess(host).SpillLedger, first.spill)
	require.NotNil(t, first.gzip)
	require.False(t, first.gzip.TryAcquire(decodeBudget+1))
	require.True(t, first.gzip.TryAcquire(decodeBudget))
	defer first.gzip.Release(decodeBudget)

	writeConfig("  pre_request_keepalive:\n    enabled: true\n    interval: 4s\n")
	res := reloadHost(t, host, "spill-ledger-projection")
	require.Equal(t, sdkreload.ResultPublished, res.Category)
	second := <-projections
	require.Same(t, first.spill, second.spill)
	require.Same(t, first.gzip, second.gzip)
}
