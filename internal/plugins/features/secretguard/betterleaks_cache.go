package secretguard

import (
	"container/list"
	"sync"
	"unsafe"

	"golang.org/x/crypto/blake2b"
)

// betterLeaksCacheMaxEntries bounds the generation-local clean-fragment
// memo. Entries retain no fragment or match bytes: only the session scope
// and a BLAKE2b-256 digest of the fragment content that scanned clean.
const betterLeaksCacheMaxEntries = 8192

type betterLeaksCacheKey struct {
	scope string
	hash  [blake2b.Size256]byte
}

// betterLeaksFragmentCache memoizes fragment contents that the detector
// fully scanned with no findings, for one immutable scanner generation.
// A hit skips the detector for that fragment in this session; fragments
// with findings are never stored and always rescan, so every finding,
// location, cap interaction, and redaction is produced by a direct scan.
type betterLeaksFragmentCache struct {
	mu      sync.Mutex
	ll      *list.List
	entries map[betterLeaksCacheKey]*list.Element
	hits    uint64
	misses  uint64
}

type betterLeaksCacheEntry struct {
	key betterLeaksCacheKey
}

func newBetterLeaksFragmentCache() *betterLeaksFragmentCache {
	return &betterLeaksFragmentCache{
		ll:      list.New(),
		entries: make(map[betterLeaksCacheKey]*list.Element),
	}
}

// keyFor derives the memo key for one fragment's text content under a
// session scope. The digest is computed over a read-only alias of the
// content string; the alias is consumed synchronously and nothing is
// retained.
func (c *betterLeaksFragmentCache) keyFor(scope, content string) betterLeaksCacheKey {
	if len(content) == 0 {
		return c.keyForBytes(scope, nil)
	}
	return c.keyForBytes(scope, unsafe.Slice(unsafe.StringData(content), len(content)))
}

// keyForBytes derives the memo key for one fragment's raw content under a
// session scope, hashing the bytes in place.
func (c *betterLeaksFragmentCache) keyForBytes(scope string, content []byte) betterLeaksCacheKey {
	return betterLeaksCacheKey{scope: scope, hash: blake2b.Sum256(content)}
}

func (c *betterLeaksFragmentCache) get(key betterLeaksCacheKey) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.entries[key]
	if !ok {
		c.misses++
		return false
	}
	c.ll.MoveToFront(element)
	c.hits++
	return true
}

func (c *betterLeaksFragmentCache) put(key betterLeaksCacheKey) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.entries[key]; ok {
		c.ll.MoveToFront(element)
		return
	}
	c.entries[key] = c.ll.PushFront(&betterLeaksCacheEntry{key: key})
	for len(c.entries) > betterLeaksCacheMaxEntries {
		oldest := c.ll.Back()
		if oldest == nil {
			break
		}
		entry, ok := oldest.Value.(*betterLeaksCacheEntry)
		if !ok {
			break
		}
		delete(c.entries, entry.key)
		c.ll.Remove(oldest)
	}
}

func (c *betterLeaksFragmentCache) stats() (hits, misses uint64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses
}
