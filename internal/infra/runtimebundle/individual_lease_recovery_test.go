package runtimebundle_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/stretchr/testify/require"
)

func TestBuild_IndividualLeaseRecoveryThroughGenerationLimiter(t *testing.T) {
	t.Parallel()
	provider := newIndividualReleaseProvider()
	_, candidate, query := startIndividualLeaseRecovery(t, provider)
	generation := runtimebundle.CandidateSnapshotGeneration(candidate).CurrentExecutable()
	require.Equal(t, "L1", query.LeaseID)
	require.Equal(t, "individual-lease", query.RequestID)
	require.EqualValues(t, 1, generation.LiveRefs())
	close(provider.confirm)
	require.Eventually(t, func() bool { return generation.LiveRefs() == 0 }, time.Second, time.Millisecond)
}

func TestHostClose_IndividualLeaseRecoveryDeadlineLeavesProcessOpen(t *testing.T) {
	t.Parallel()
	provider := newIndividualReleaseProvider()
	provider.ignoreCancellation = true
	unblock := sync.OnceFunc(func() { close(provider.confirm) })
	defer unblock()
	process, _, _ := startIndividualLeaseRecovery(t, provider)
	var tracingClosed bool
	host := runtimebundle.NewHostForCloseTest(runtimebundle.HostCloseTestInput{
		Process: process,
		ShutdownTracing: func(context.Context) error {
			tracingClosed = true
			return nil
		},
	})

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- host.Close(ctx) }()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "drain individual lease recovery")
	case <-time.After(2 * time.Second):
		t.Fatal("Host.Close did not return after its context expired")
	}
	require.False(t, process.Closed())
	require.False(t, tracingClosed)

	unblock()
	retry, cancelRetry := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelRetry()
	require.NoError(t, host.Close(retry))
	require.True(t, process.Closed())
	require.True(t, tracingClosed)
}

func newIndividualReleaseProvider() *individualReleaseProvider {
	return &individualReleaseProvider{
		phase53Conc: phase53Conc{id: "conc"},
		releaseErr:  errors.New("lease release response lost"),
		queries:     make(chan authority.LeaseQuery, 1),
		confirm:     make(chan struct{}),
	}
}

func startIndividualLeaseRecovery(t *testing.T, provider *individualReleaseProvider) (*runtimebundle.ProcessServices, *runtimebundle.CandidateHTTPCompile, authority.LeaseQuery) {
	t.Helper()
	cfg := phase5ConcCfg(2, "individual-lease")
	cfg.Plugins.Backends = []config.PluginConfig{{Kind: "stub", ID: "stub", Enabled: true}}
	opts := baseAuthorityOptions(t)
	opts.Production.ConcurrencyRegistration = &authority.ConcurrencyRegistration{
		Descriptor: provider.Describe(),
		Provider:   provider,
	}
	process, candidate := mustProcessAndCandidate(t, cfg, opts)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stream, err := candidate.Executor().Execute(ctx, &aipapi.Call{
		ID:    "individual-lease",
		Route: aipapi.RouteIntent{Selector: "stub:test-model"},
		Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}},
	})
	require.NoError(t, err)
	_, err = aipapi.Collect(ctx, stream)
	require.ErrorIs(t, err, provider.releaseErr)
	select {
	case query := <-provider.queries:
		return process, candidate, query
	case <-ctx.Done():
		t.Fatal("generation limiter did not forward lease confirmation")
		return nil, nil, authority.LeaseQuery{}
	}
}

type individualReleaseProvider struct {
	phase53Conc
	releaseErr         error
	queries            chan authority.LeaseQuery
	confirm            chan struct{}
	ignoreCancellation bool
}

func (p *individualReleaseProvider) ReleaseLease(context.Context, authority.LeaseRelease) error {
	return p.releaseErr
}

func (p *individualReleaseProvider) QueryLeases(ctx context.Context, query authority.LeaseQuery) (authority.LeasePage, error) {
	if p.ignoreCancellation {
		ctx = context.WithoutCancel(ctx)
	}
	select {
	case p.queries <- query:
	case <-ctx.Done():
		return authority.LeasePage{}, ctx.Err()
	}
	select {
	case <-p.confirm:
		return authority.LeasePage{Leases: []authority.LeaseRecord{{
			LeaseID: query.LeaseID, RequestID: query.RequestID, State: authority.LeaseStateReleased,
		}}}, nil
	case <-ctx.Done():
		return authority.LeasePage{}, ctx.Err()
	}
}
