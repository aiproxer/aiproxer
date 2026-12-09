package repair

import (
	"bytes"
	"context"
	"hash/maphash"
	"slices"
	"sync"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"golang.org/x/sync/singleflight"
)

type cacheEntry struct {
	key    uint64
	raw    []byte
	schema *CompiledSchema
	prev   *cacheEntry
	next   *cacheEntry
}

type SchemaCache struct {
	mu      sync.Mutex
	limits  SchemaLimits
	entries map[uint64][]*cacheEntry
	count   int
	head    *cacheEntry
	tail    *cacheEntry
	bytes   int
	group   singleflight.Group
	hash    func([]byte) uint64
	// compile is the schema compiler seam. Production constructs it with
	// compileSchema; tests replace it to hold one shared flight open.
	compile func(context.Context, jsoncodec.RawMessage, SchemaLimits) (*CompiledSchema, error)
}

func NewSchemaCache(limits SchemaLimits) *SchemaCache {
	seed := maphash.MakeSeed()
	return &SchemaCache{
		limits:  limits.normalized(),
		entries: make(map[uint64][]*cacheEntry),
		hash:    func(raw []byte) uint64 { return maphash.Bytes(seed, raw) },
		compile: compileSchema,
	}
}

// Limits returns a snapshot of the cache's normalized schema limits.
func (c *SchemaCache) Limits() SchemaLimits {
	if c == nil {
		return DefaultSchemaLimits()
	}
	return c.limits
}

func (c *SchemaCache) GetOrCompile(schema jsoncodec.RawMessage) (*CompiledSchema, error) {
	return c.GetOrCompileWithContext(context.Background(), schema)
}

func (c *SchemaCache) GetOrCompileWithContext(ctx context.Context, schema jsoncodec.RawMessage) (cs *CompiledSchema, err error) {
	defer func() {
		if r := recover(); r != nil {
			cs = nil
			err = schemaErr(SchemaKindInvalid, ReasonCompilePanic, "")
		}
	}()
	if c == nil {
		return compileSchema(ctx, schema, DefaultSchemaLimits())
	}
	if err := ctx.Err(); err != nil {
		return nil, schemaErr(SchemaKindInvalid, ReasonCanceled, "")
	}
	if len(schema) > c.limits.MaxSchemaBytes {
		return nil, schemaErr(SchemaKindLimitExceeded, ReasonSchemaTooLarge, "")
	}
	digest := c.hash(schema)
	if cached := c.lookup(digest, schema); cached != nil {
		return cached, nil
	}

	// One shared compile serves every concurrent caller, so it must not
	// inherit any single caller's cancellation: a request that disconnects
	// would otherwise fail the compile for every peer waiting on the same
	// schema. SchemaLimits bound the work; each caller still stops waiting on
	// its own context below. DoChan, rather than Do, makes that wait
	// cancelable instead of blocking until the shared compile finishes.
	compileCtx := context.WithoutCancel(ctx)
	// A flight shares both success and error, so its key must be the exact
	// schema, not the bucket hash. Own the bytes before the caller can cancel.
	key := string(schema)
	resultCh := c.group.DoChan(key, func() (v any, err error) {
		// DoChan runs the shared function on its own goroutine, where a raw
		// panic would terminate the process instead of reaching the
		// caller-facing recovery. Keep that boundary here.
		defer func() {
			if recover() != nil {
				v = nil
				err = schemaErr(SchemaKindInvalid, ReasonCompilePanic, "")
			}
		}()
		raw := jsoncodec.RawMessage(key)
		if cached := c.lookup(digest, raw); cached != nil {
			return cached, nil
		}

		compiled, err := c.compileShared(compileCtx, raw)
		if err != nil {
			return nil, err
		}

		c.mu.Lock()
		defer c.mu.Unlock()
		c.addLocked(digest, raw, compiled)
		return compiled, nil
	})

	var v any
	select {
	case <-ctx.Done():
		return nil, schemaErr(SchemaKindInvalid, ReasonCanceled, "")
	case result := <-resultCh:
		if result.Err != nil {
			return nil, result.Err
		}
		v = result.Val
	}
	out, _ := v.(*CompiledSchema)
	if out == nil {
		return nil, schemaErr(SchemaKindInvalid, ReasonInvalidSchema, "")
	}
	return out, nil
}

// compileShared runs one compile through the production compiler or the test
// seam. Its caller owns the panic boundary because it runs on the singleflight
// goroutine.
func (c *SchemaCache) compileShared(ctx context.Context, schema jsoncodec.RawMessage) (*CompiledSchema, error) {
	if c.compile != nil {
		return c.compile(ctx, schema, c.limits)
	}
	return compileSchema(ctx, schema, c.limits)
}

func (c *SchemaCache) lookup(digest uint64, raw []byte) *CompiledSchema {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.entries[digest] {
		if bytes.Equal(e.raw, raw) {
			c.moveToFrontLocked(e)
			return e.schema
		}
	}
	return nil
}

func (c *SchemaCache) addLocked(digest uint64, raw []byte, compiled *CompiledSchema) {
	approx := len(raw)
	for (c.count >= c.limits.MaxCacheEntries || c.bytes+approx > c.limits.MaxCacheBytes) && c.tail != nil {
		c.evictTailLocked()
	}
	if approx > c.limits.MaxCacheBytes {
		return
	}
	e := &cacheEntry{key: digest, raw: raw, schema: compiled}
	c.entries[digest] = append(c.entries[digest], e)
	c.count++
	c.bytes += approx
	c.pushFrontLocked(e)
}

func (c *SchemaCache) evictTailLocked() {
	e := c.tail
	if e == nil {
		return
	}
	bucket := slices.DeleteFunc(c.entries[e.key], func(entry *cacheEntry) bool { return entry == e })
	if len(bucket) == 0 {
		delete(c.entries, e.key)
	} else {
		c.entries[e.key] = bucket
	}
	c.count--
	c.bytes -= len(e.raw)
	if e.prev != nil {
		e.prev.next = nil
	} else {
		c.head = nil
	}
	c.tail = e.prev
	e.prev = nil
	e.next = nil
}

func (c *SchemaCache) pushFrontLocked(e *cacheEntry) {
	e.prev = nil
	e.next = c.head
	if c.head != nil {
		c.head.prev = e
	} else {
		c.tail = e
	}
	c.head = e
}

func (c *SchemaCache) moveToFrontLocked(e *cacheEntry) {
	if c.head == e {
		return
	}
	if e.prev != nil {
		e.prev.next = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	}
	if c.tail == e {
		c.tail = e.prev
	}
	e.prev = nil
	e.next = c.head
	if c.head != nil {
		c.head.prev = e
	}
	c.head = e
	if c.tail == nil {
		c.tail = e
	}
}

var packageSchemaCache = sync.OnceValue(func() *SchemaCache {
	return NewSchemaCache(DefaultSchemaLimits())
})
