package featurehost

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	corestate "github.com/aiproxer/aiproxer/internal/core/state"
	compactionstate "github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/state"
	aipstate "github.com/aiproxer/aiproxer/pkg/aipsdk/state"
	"github.com/stretchr/testify/require"
)

func TestStockCompactionPairSelectsAndReopensRegistry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0).UTC()
	clock := func() time.Time { return now }
	store := corestate.NewMem(clock)
	cfg := compactionstate.Config{Store: store, Now: clock, TTL: time.Minute}
	legacy, err := compactionstate.NewBranchCoordinator(ctx, cfg)
	require.NoError(t, err)
	key, err := compactionstate.NewBranchKey("session", "a-leg", "")
	require.NoError(t, err)
	old, err := legacy.CaptureBranch(ctx, key)
	require.NoError(t, err)
	want, err := legacy.CommitCapsule(ctx, old, 0, []byte(`{"legacy":1}`), [32]byte{1}, "watermark")
	require.NoError(t, err)

	const ns = "aip.compaction-continuity/branch-coordinator/v1"
	var v1 json.RawMessage
	found, deadline, err := corestate.GetMemWithDeadline(ctx, store, aipstate.ScopeGlobal, ns, "process", &v1)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, now.Add(time.Minute), deadline)
	// The backing selector expires before the persisted branch in this arm.
	const legacyTTL = 10 * time.Second
	require.NoError(t, store.Put(ctx, aipstate.ScopeGlobal, ns, "process", v1, legacyTTL))

	reads := 0
	exact := func(ctx context.Context, scope aipstate.Scope, namespace, key string, out any) (bool, time.Time, error) {
		reads++
		return corestate.GetMemWithDeadline(ctx, store, scope, namespace, key, out)
	}
	selected, firstPort, err := newCompactionPair(ctx, cfg, exact)
	require.NoError(t, err)
	require.Equal(t, 1, reads)
	got, found, err := selected.Snapshot(ctx, key)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, want, got)
	_, err = compactionstate.NewBranchCoordinator(ctx, cfg)
	require.ErrorIs(t, err, compactionstate.ErrInvalidState)

	now = now.Add(legacyTTL - time.Nanosecond)
	reopened, secondPort, err := newCompactionPair(ctx, cfg, exact)
	require.NoError(t, err)
	require.Equal(t, 2, reads)
	require.NotSame(t, firstPort, secondPort)
	_, found, err = reopened.Snapshot(ctx, key)
	require.NoError(t, err)
	require.True(t, found)
	now = now.Add(time.Nanosecond)
	_, found, err = reopened.Snapshot(ctx, key)
	require.NoError(t, err)
	require.False(t, found)
}

func TestStockCompactionPairRefusesMalformedSelectedRegistry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	clock := func() time.Time { return time.Unix(1_700_000_000, 0).UTC() }
	store := corestate.NewMem(clock)
	cfg := compactionstate.Config{Store: store, Now: clock}
	const selectorNS = "aip.compaction-continuity/branch-coordinator/v1"
	corrupt := json.RawMessage(`{"version":2,"slots":1024,"entries":[]}`)
	require.NoError(t, store.Put(ctx, aipstate.ScopeGlobal, selectorNS, "process", corrupt, 0))
	exact := func(ctx context.Context, scope aipstate.Scope, namespace, key string, out any) (bool, time.Time, error) {
		return corestate.GetMemWithDeadline(ctx, store, scope, namespace, key, out)
	}
	selected, port, err := newCompactionPair(ctx, cfg, exact)
	require.ErrorIs(t, err, compactionstate.ErrInvalidState)
	require.Nil(t, selected)
	require.Nil(t, port)
	var retained json.RawMessage
	found, deadline, err := exact(ctx, aipstate.ScopeGlobal, selectorNS, "process", &retained)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, corrupt, retained)
	require.Zero(t, deadline)
}
