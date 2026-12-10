package engine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildCatalog_CollidingValuesRemainDistinct(t *testing.T) {
	t.Parallel()
	cat, err := buildCatalog([]CatalogInput{
		{Name: "b", Value: "value-one"},
		{Name: "a", Value: "value-one"},
		{Name: "c", Value: "value-two"},
	}, 8, func([]byte) uint64 { return 1 })
	require.NoError(t, err)
	require.Len(t, cat.entries, 2)
	assert.Equal(t, []byte("value-one"), cat.entries[0].value)
	assert.Equal(t, "a", cat.entries[0].primaryName)
	assert.Equal(t, []string{"b"}, cat.entries[0].aliases)
	assert.Equal(t, []byte("value-two"), cat.entries[1].value)
	assert.Equal(t, "c", cat.entries[1].primaryName)
}
