package runtimebundle

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/stretchr/testify/require"
)

// A closer that panics must not strand the closers after it, and the panic must
// keep its typed identity so callers can classify the failed disposal.
func TestDisposeClosers_PanickingCloserKeepsSiblingsAndIdentity(t *testing.T) {
	t.Parallel()

	var order []string
	errClose := errors.New("close failed")
	err := disposeClosers([]func() error{
		func() error { order = append(order, "first"); return nil },
		func() error { order = append(order, "panicking"); panic("closer panic") },
		func() error { order = append(order, "second"); return errClose },
		func() error { order = append(order, "third"); return nil },
	})
	require.NotNil(t, err)
	require.Equal(t, []string{"third", "second", "panicking", "first"}, order)

	require.ErrorIs(t, err, errClose)
	var pe *safety.PanicError
	require.ErrorAs(t, err, &pe)
	require.Equal(t, safety.BoundaryWorker, pe.Boundary())
}

// The once-safe plugin cleanup wrapper must not record a panicking cleanup as
// successful completion: a later call would otherwise report success for work
// that never finished.
func TestRegisterPluginBuildCleanup_PanicIsRetainedNotReportedAsSuccess(t *testing.T) {
	t.Parallel()

	calls := 0
	closers := RegisterPluginBuildCleanup(nil, func() error {
		calls++
		panic("cleanup panic")
	})
	require.Len(t, closers, 1)

	first := closers[0]()
	require.NotNil(t, first)
	var pe *safety.PanicError
	require.ErrorAs(t, first, &pe)

	second := closers[0]()
	require.NotNil(t, second, "a repeated call must not report success after a panic")
	require.Equal(t, 1, calls, "cleanup still runs exactly once")
	require.Equal(t, first.Error(), second.Error())
}
