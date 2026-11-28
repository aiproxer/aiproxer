package pluginreg

import (
	"errors"
	"net/http"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestBuildBackendWithLifecyclePreservesPartialLegacyBackend(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()
	buildErr := errors.New("configuration failed")
	require.NoError(t, reg.RegisterBackend("test-backend", func(yaml.Node, *http.Client, BackendFactoryDeps) (execbackend.Backend, error) {
		return execbackend.Backend{Close: func() error { return nil }}, buildErr
	}))
	result, err := reg.BuildBackendWithLifecycle("test-backend", "instance", yaml.Node{}, nil, BackendFactoryDeps{})
	require.ErrorIs(t, err, buildErr)
	require.NotNil(t, result.Backend.Close)
}

func TestWrapLifecycleBackend_RejectsNilWrapperResult(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()
	const factoryID = "test-backend"

	err := reg.RegisterLifecycleBackend(factoryID, func(instanceID string, n yaml.Node, upstreamHTTP *http.Client, deps BackendFactoryDeps) (BackendBuildResult, error) {
		return BackendBuildResult{}, nil
	})
	require.NoError(t, err)

	// Wrapping with a function that returns a nil factory must return an error and preserve the original factory.
	err = reg.WrapLifecycleBackend(factoryID, func(orig ContextLifecycleBackendFactory) ContextLifecycleBackendFactory {
		return nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "nil")

	// Building should still succeed using the original non-nil factory, rather than panicking on nil function.
	res, err := reg.BuildBackendWithLifecycle(factoryID, "inst-1", yaml.Node{}, nil, BackendFactoryDeps{})
	require.NoError(t, err)
	_ = res
}
