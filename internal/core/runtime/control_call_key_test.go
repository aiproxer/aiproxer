package runtime

import (
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestControlCallCapture_BoundedExactClaimKeys(t *testing.T) {
	t.Parallel()
	short := strings.Repeat("a", 64)
	long := short + "b"
	var c controlCallCapture
	for _, id := range []string{"", "\x00", short, long} {
		already, err := c.claimID(id)
		require.NoError(t, err)
		require.False(t, already)
	}
	// The short path keeps the exact bytes; the long path keeps only SHA-256.
	assert.Equal(t, controlClaimedIDKey{size: 64, data: [64]byte([]byte(short))}, c.claimed[2])
	var longKey controlClaimedIDKey
	longKey.size = 65
	sum := sha256.Sum256([]byte(long))
	copy(longKey.data[:], sum[:])
	assert.Equal(t, longKey, c.claimed[3])
	for _, id := range []string{"", "\x00", short, long} {
		assert.True(t, c.correlates(id))
		already, err := c.claimID(id)
		require.NoError(t, err)
		assert.True(t, already)
	}
	for _, id := range []string{"\x00\x00", short[:63], short + "c", string(sum[:])} {
		assert.False(t, c.correlates(id))
	}
	c.discard()
	assert.False(t, c.correlates(short))
	assert.False(t, c.correlates(long))
}
