package featurehost

// Process-close containment coverage. The process owns the feature resources a
// generation borrows, so a panicking release must neither unwind the caller
// (runtimebundle calls Close from its own shutdown path) nor strand the memory
// databases released after the registered closers.

import (
	"errors"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/infra/db"
	"github.com/aiproxer/aiproxer/internal/infra/featuredb"
	"github.com/aiproxer/aiproxer/internal/plugins/features/proxymemory"
	"github.com/stretchr/testify/require"
)

// A panicking closer keeps its typed panic identity, does not stop the closers
// after it from running, and does not stop the process-owned memory databases
// from closing.
func TestProcessClose_PanickingCloserDoesNotStrandSiblingsOrDatabases(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	process, err := NewProcess(ctx, ProcessInput{Logger: slog.Default()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = process.Close() })

	handle, err := db.OpenSQLiteBun(ctx, filepath.Join(t.TempDir(), "memory.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Close() })
	_, err = process.proxyMemoryDatabases.acquire(ctx, featuredb.Spec{FeatureID: proxymemory.ID},
		&proxyMemorySameHandleOpener{handle: handle})
	require.NoError(t, err)
	require.NoError(t, handle.PingContext(ctx))

	var order []string
	process.registerCloser(func() error {
		order = append(order, "outer")
		return nil
	})
	process.registerCloser(func() error {
		order = append(order, "panicking")
		panic("feature closer panic")
	})
	process.registerCloser(func() error {
		order = append(order, "inner")
		return errors.New("inner close failed")
	})

	closeErr := process.Close()
	require.NotNil(t, closeErr)
	require.Equal(t, []string{"inner", "panicking", "outer"}, order,
		"every registered closer must still run in reverse acquisition order")

	var pe *safety.PanicError
	require.ErrorAs(t, closeErr, &pe)
	require.Equal(t, safety.BoundaryWorker, pe.Boundary())
	require.Error(t, handle.PingContext(ctx), "process shutdown must close the memory database after a closer panics")
}
