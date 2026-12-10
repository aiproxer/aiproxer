package repair

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchemaCache_CollidingSchemasHaveIndependentLRUEntries(t *testing.T) {
	t.Parallel()
	limits := DefaultSchemaLimits()
	limits.MaxCacheEntries = 2
	cache := NewSchemaCache(limits)
	cache.hash = func([]byte) uint64 { return 1 }
	a := json.RawMessage(`{"type":"string"}`)
	b := json.RawMessage(`{"type":"number"}`)
	c := json.RawMessage(`{"type":"boolean"}`)
	first, err := cache.GetOrCompile(a)
	require.NoError(t, err)
	second, err := cache.GetOrCompile(b)
	require.NoError(t, err)
	require.NoError(t, first.Validate([]byte(`"value"`)))
	require.NoError(t, second.Validate([]byte(`3`)))
	assert.Error(t, second.Validate([]byte(`"value"`)))

	// The cache owns the raw key, not the caller's mutable slice.
	a[0] = ' '
	hit, err := cache.GetOrCompile(json.RawMessage(`{"type":"string"}`))
	require.NoError(t, err)
	require.Same(t, first, hit)
	_, err = cache.GetOrCompile(c)
	require.NoError(t, err)
	hit, err = cache.GetOrCompile(json.RawMessage(`{"type":"string"}`))
	require.NoError(t, err)
	require.Same(t, first, hit)
	recompiled, err := cache.GetOrCompile(b)
	require.NoError(t, err)
	assert.NotSame(t, second, recompiled)
}

func TestSchemaCache_CollidingFlightsDoNotShareResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := NewSchemaCache(DefaultSchemaLimits())
		cache.hash = func([]byte) uint64 { return 1 }
		a := json.RawMessage(`{"type":"string"}`)
		b := json.RawMessage(`{"type":"number"}`)
		started, release := make(chan struct{}), make(chan struct{})
		cache.compile = func(ctx context.Context, raw json.RawMessage, limits SchemaLimits) (*CompiledSchema, error) {
			if string(raw) == string(a) {
				close(started)
				<-release
			}
			return compileSchema(ctx, raw, limits)
		}
		firstDone, secondDone := make(chan error, 1), make(chan error, 1)
		go func() {
			cs, err := cache.GetOrCompile(a)
			if err == nil {
				err = cs.Validate([]byte(`"value"`))
			}
			firstDone <- err
		}()
		<-started
		go func() {
			cs, err := cache.GetOrCompile(b)
			if err == nil {
				err = cs.Validate([]byte(`3`))
			}
			secondDone <- err
		}()
		synctest.Wait()
		select {
		case err := <-secondDone:
			assert.NoError(t, err)
		default:
			t.Error("different schema waited for a colliding flight")
		}
		close(release)
		assert.NoError(t, <-firstDone)
	})
}
