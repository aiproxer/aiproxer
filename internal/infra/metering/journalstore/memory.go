package journalstore

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// defaultMaxRetainedFacts bounds the retained window of the memory journal.
// 10_000 matches the sibling bounded in-memory defaults: continuation
// DefaultStorageLimits.MaxRecords and controlplane
// DefaultMeteringDrainMaxFacts. Facts are deep-cloned on append, so an
// unbounded journal retained one full copy per metering checkpoint for the
// life of the process.
const defaultMaxRetainedFacts = 10_000

// MemoryConfig configures an in-memory metering journal.
type MemoryConfig struct {
	StoreID         string
	DefaultPageSize int
	MaxPageSize     int
	Now             func() time.Time
	// MaxRetainedFacts caps the facts retained in memory. When an append
	// would exceed the cap, the oldest prefix is dropped down to half the
	// cap in one compaction, so the guaranteed retained window is
	// max(1, MaxRetainedFacts/2) facts, rebuilding toward the full cap
	// before the next compaction. Zero (or negative) selects
	// defaultMaxRetainedFacts. Evicted facts leave every index: List no
	// longer returns them, a replay of an evicted fact is stored as new,
	// and a correction superseding an evicted fact fails with
	// ErrSupersessionTarget. Deployments that must keep full history use
	// DurableStore.
	MaxRetainedFacts int
	// OnEvict, when non-nil, is called synchronously after an append that
	// evicted facts, without the store lock held, with the number of facts
	// that compaction dropped. It must be cheap and non-blocking; it may
	// call back into the store.
	OnEvict func(evicted int)
}

// MemoryStore is a concurrent in-memory metering journal.
type MemoryStore struct {
	cfg             MemoryConfig
	defaultPageSize int
	maxPageSize     int
	now             func() time.Time

	mu       sync.Mutex
	seq      int64
	bySource map[string]int // source_event_key -> index in facts
	// byIdentity maps a fact's trimmed (stream, fact) identity to the first
	// stored index for it, so a collision check does not rescan the journal.
	byIdentity map[factIdentity]int
	// byFactID maps a fact's trimmed FactID to the first stored index for it,
	// and supersessionEdges holds the correction/replacement edges those rows
	// contribute. Both are maintained on insert, so supersession validation
	// reads the graph instead of rescanning and rebuilding it per correction.
	byFactID          map[string]int
	supersessionEdges map[string][]string
	facts             []storedFact
}

// factIdentity is the (stream, fact) pair the collision check compares.
type factIdentity struct {
	streamID string
	factID   string
}

type storedFact struct {
	seq    int64
	source string
	fact   metering.Fact
}

// NewMemoryStore returns a ready in-memory journal.
func NewMemoryStore(cfg MemoryConfig) (*MemoryStore, error) {
	if strings.TrimSpace(cfg.StoreID) == "" {
		return nil, fmt.Errorf("metering/journalstore: memory store id is required")
	}
	def := cfg.DefaultPageSize
	if def <= 0 {
		def = 100
	}
	maxPageSize := cfg.MaxPageSize
	if maxPageSize <= 0 {
		maxPageSize = 500
	}
	if maxPageSize < def {
		return nil, fmt.Errorf("metering/journalstore: max page size %d < default %d", maxPageSize, def)
	}
	maxRetainedFacts := cfg.MaxRetainedFacts
	if maxRetainedFacts <= 0 {
		maxRetainedFacts = defaultMaxRetainedFacts
	}
	cfg.MaxRetainedFacts = maxRetainedFacts
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &MemoryStore{
		cfg:               cfg,
		defaultPageSize:   def,
		maxPageSize:       maxPageSize,
		now:               now,
		bySource:          make(map[string]int),
		byIdentity:        make(map[factIdentity]int),
		byFactID:          make(map[string]int),
		supersessionEdges: make(map[string][]string),
	}, nil
}

// Close is a no-op for the memory store.
func (s *MemoryStore) Close() error { return nil }

// CheckReadiness always succeeds for memory.
func (s *MemoryStore) CheckReadiness(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// Append validates and stores one fact with source-key idempotency.
// SameFactReplay → no-op; same source key otherwise → ErrIdentityCollision.
func (s *MemoryStore) Append(ctx context.Context, fact metering.Fact) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fact.Validate(); err != nil {
		return fmt.Errorf("metering/journalstore: %w", err)
	}
	cloned := cloneFact(fact)
	if cloned.RecordedAt.IsZero() {
		cloned.RecordedAt = s.now().UTC()
	}
	key := cloned.SourceEventKey()
	lookupKeys := cloned.SourceEventLookupKeys()

	evicted, err := s.appendValidated(key, lookupKeys, cloned)
	if err != nil {
		return err
	}
	s.notifyEvict(evicted)
	return nil
}

// appendValidated checks idempotency and supersession, then stores one owned
// fact under s.mu. It returns how many facts compaction evicted; callers notify
// OnEvict after this returns so the hook runs without the lock held.
func (s *MemoryStore) appendValidated(key string, lookupKeys []string, cloned metering.Fact) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Resolve the existing row in the established precedence order: the
	// earliest matching source key wins, and the identity index is consulted
	// only when no source key matches. A stored row is not always reachable
	// through the incoming fact's own source keys: legacy/preload rows are
	// seeded under an explicit key. The identity index keeps those rows
	// reachable without rescanning the whole journal, so appending stays
	// constant-time as the journal grows. It holds the earliest row for each
	// identity, which is the row the former scan returned first.
	existingIdx, hasExisting := 0, false
	for _, candidate := range lookupKeys {
		if idx, ok := s.bySource[candidate]; ok {
			existingIdx, hasExisting = idx, true
			break
		}
	}
	if !hasExisting {
		existingIdx, hasExisting = s.byIdentity[identityOf(cloned)]
	}
	// An exact replay of a retained fact is a no-op even when a fact it
	// supersedes was evicted: the replay was validated when first stored,
	// and its target leaving the retained window must not turn a retry
	// into ErrSupersessionTarget. Non-replays keep the established
	// precedence below: supersession validation before collision.
	if hasExisting && metering.SameFactReplay(s.facts[existingIdx].fact, cloned) {
		return 0, nil
	}

	// Only corrections and replacements reference earlier identities, and the
	// durable store short-circuits the same way
	// (DurableStore.validateDurableSupersession). Validating every append used to
	// copy the whole journal into a fact slice and rebuild the full supersession
	// graph per write, so a growing memory journal paid O(n) bytes on facts that
	// cannot extend a supersession graph. The target lookup and the edge graph
	// are now insert-maintained indexes (appendStored), seeded rows included, so
	// a correction validates against exactly the graph a full rebuild would
	// produce.
	if cloned.Kind.RequiresSupersedes() {
		lookup := func(factID string) (metering.Fact, bool) {
			idx, ok := s.byFactID[factID]
			if !ok {
				return metering.Fact{}, false
			}
			return s.facts[idx].fact, true
		}
		if err := validateSupersessionGraph(cloned, lookup, s.supersessionEdges); err != nil {
			return 0, err
		}
	}

	if hasExisting {
		return 0, s.replayOrCollision(existingIdx, cloned)
	}

	return s.appendStored(key, cloned), nil
}

// replayOrCollision applies the idempotency rule to one stored row: a
// content-equal replay is a no-op, any other reuse of the identity is a
// collision.
func (s *MemoryStore) replayOrCollision(idx int, cloned metering.Fact) error {
	existing := s.facts[idx].fact
	if metering.SameFactReplay(existing, cloned) {
		return nil
	}
	return fmt.Errorf("%w: stream_id=%q fact_id=%q stored_seq=%d new_seq=%d",
		ErrIdentityCollision, cloned.StreamID, cloned.FactID, existing.Sequence, cloned.Sequence)
}

// appendStored records one owned fact and returns how many facts the
// append evicted (0 when none; see evictOldestLocked). Caller holds s.mu.
func (s *MemoryStore) appendStored(source string, fact metering.Fact) int {
	s.seq++
	row := storedFact{seq: s.seq, source: source, fact: fact}
	s.facts = append(s.facts, row)
	if len(s.facts) > s.cfg.MaxRetainedFacts {
		return s.evictOldestLocked()
	}
	s.indexRowLocked(len(s.facts)-1, row)
	return 0
}

// indexRowLocked maintains every index for one stored row: source key
// (last row wins), trimmed identity and trimmed FactID (first row wins),
// and the supersession edges the row contributes. Every index keeps the
// first row stored for a key, which is the row a journal-wide scan would
// have returned first. Caller holds s.mu.
func (s *MemoryStore) indexRowLocked(idx int, row storedFact) {
	s.bySource[row.source] = idx
	identity := identityOf(row.fact)
	if _, ok := s.byIdentity[identity]; !ok {
		s.byIdentity[identity] = idx
	}
	factID := strings.TrimSpace(row.fact.FactID)
	if _, ok := s.byFactID[factID]; !ok {
		s.byFactID[factID] = idx
	}
	if row.fact.Kind.RequiresSupersedes() {
		for _, raw := range row.fact.Supersedes {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			s.supersessionEdges[factID] = append(s.supersessionEdges[factID], id)
		}
	}
}

// notifyEvict reports a compaction's dropped-fact count to the configured
// OnEvict hook. Callers invoke it without s.mu held so the hook may safely
// call back into the store.
func (s *MemoryStore) notifyEvict(evicted int) {
	if evicted > 0 && s.cfg.OnEvict != nil {
		s.cfg.OnEvict(evicted)
	}
}

// evictOldestLocked drops the oldest facts down to half the retention cap
// and rebuilds every index from the retained window. Indexes store slice
// positions, so a prefix drop shifts every retained position; rebuilding
// from the retained rows restores the first-row-per-key semantics
// indexRowLocked maintains incrementally. Evicting half the cap at a time
// makes the O(cap) rebuild O(1) amortized per append. Returns the number
// of dropped facts. Caller holds s.mu.
func (s *MemoryStore) evictOldestLocked() int {
	keep := s.cfg.MaxRetainedFacts / 2
	if keep < 1 {
		keep = 1
	}
	evict := len(s.facts) - keep
	copy(s.facts, s.facts[evict:])
	clear(s.facts[keep:len(s.facts)])
	s.facts = s.facts[:keep]
	clear(s.bySource)
	clear(s.byIdentity)
	clear(s.byFactID)
	clear(s.supersessionEdges)
	for idx, row := range s.facts {
		s.indexRowLocked(idx, row)
	}
	return evict
}

// identityOf is the exact identity comparison the collision check uses:
// trimmed stream and fact identifiers.
func identityOf(fact metering.Fact) factIdentity {
	return factIdentity{streamID: strings.TrimSpace(fact.StreamID), factID: strings.TrimSpace(fact.FactID)}
}

// SeedSourceKeyForTest indexes fact under an explicit source_event_key for
// process-local legacy/preload replay tests. It does not rewrite durable rows.
func (s *MemoryStore) SeedSourceKeyForTest(key string, fact metering.Fact) error {
	if s == nil {
		return fmt.Errorf("metering/journalstore: nil store")
	}
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("metering/journalstore: seed source key is required")
	}
	cloned := cloneFact(fact)
	evicted, err := s.seedSourceKey(key, cloned)
	if err != nil {
		return err
	}
	s.notifyEvict(evicted)
	return nil
}

// seedSourceKey stores one seeded row under s.mu and returns how many facts
// compaction evicted; the caller notifies OnEvict after the lock is released.
func (s *MemoryStore) seedSourceKey(key string, cloned metering.Fact) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.bySource[key]; ok {
		return 0, fmt.Errorf("metering/journalstore: seed source key already present")
	}
	return s.appendStored(key, cloned), nil
}

// List returns a bounded page of facts matching the query. The returned
// cursor is a keyset cursor over (stream, sequence, store seq): a page
// fetched with a cursor resumes after its row even if eviction compacted
// the journal meanwhile. Rows evicted before being returned are absent.
func (s *MemoryStore) List(ctx context.Context, q metering.Query) (metering.Page, error) {
	if err := ctx.Err(); err != nil {
		return metering.Page{}, err
	}
	unsupported := metering.QueryUnsupported(q)
	if err := metering.ValidateQuery(q); err != nil {
		return metering.Page{}, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = s.defaultPageSize
	}
	if limit > s.maxPageSize {
		limit = s.maxPageSize
	}
	var cursor *memoryListCursor
	if cur := strings.TrimSpace(q.Cursor); cur != "" {
		c, err := decodeMemoryListCursor(cur)
		if err != nil {
			return metering.Page{}, err
		}
		cursor = &c
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	matched := make([]int, 0)
	for i, row := range s.facts {
		if metering.FactMatchesQuery(row.fact, q) {
			matched = append(matched, i)
		}
	}
	sort.Slice(matched, func(a, b int) bool {
		ra, rb := s.facts[matched[a]], s.facts[matched[b]]
		if ra.fact.StreamID != rb.fact.StreamID {
			return ra.fact.StreamID < rb.fact.StreamID
		}
		if ra.fact.Sequence != rb.fact.Sequence {
			return ra.fact.Sequence < rb.fact.Sequence
		}
		return ra.seq < rb.seq
	})
	start := 0
	if cursor != nil {
		start = sort.Search(len(matched), func(k int) bool {
			row := s.facts[matched[k]]
			if row.fact.StreamID != cursor.StreamID {
				return row.fact.StreamID > cursor.StreamID
			}
			if row.fact.Sequence != cursor.Sequence {
				return row.fact.Sequence > cursor.Sequence
			}
			return row.seq > cursor.Seq
		})
	}
	end := min(start+limit, len(matched))
	facts := make([]metering.Fact, 0, end-start)
	for _, idx := range matched[start:end] {
		facts = append(facts, cloneFact(s.facts[idx].fact))
	}
	page := metering.Page{
		Facts:       facts,
		Unsupported: append([]metering.UnsupportedFilter(nil), unsupported...),
	}
	if end < len(matched) {
		last := s.facts[matched[end-1]]
		page.NextCursor = encodeMemoryListCursor(memoryListCursor{
			StreamID: last.fact.StreamID,
			Sequence: last.fact.Sequence,
			Seq:      last.seq,
		})
	}
	return page, nil
}

const memoryListCursorPrefix = "mem1."

// memoryListCursor is the opaque keyset cursor for MemoryStore.List: the
// (stream, sequence, store seq) tuple of the last returned row. Keyset
// (rather than offset) paging keeps retained rows reachable after
// eviction compacts s.facts.
type memoryListCursor struct {
	StreamID string `json:"stream_id"`
	Sequence int64  `json:"sequence"`
	Seq      int64  `json:"seq"`
}

func encodeMemoryListCursor(c memoryListCursor) string {
	b, _ := jsoncodec.Marshal(c)
	return memoryListCursorPrefix + base64.RawURLEncoding.EncodeToString(b)
}

func decodeMemoryListCursor(raw string) (memoryListCursor, error) {
	invalid := fmt.Errorf("metering/journalstore: invalid cursor")
	if !strings.HasPrefix(raw, memoryListCursorPrefix) {
		return memoryListCursor{}, invalid
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(raw, memoryListCursorPrefix))
	if err != nil {
		return memoryListCursor{}, invalid
	}
	var c memoryListCursor
	if err := jsoncodec.Unmarshal(b, &c); err != nil || c.Seq <= 0 {
		return memoryListCursor{}, invalid
	}
	return c, nil
}

// cloneFact deep-copies f field by field, reproducing the normalization the
// former JSON round-trip applied: empty slices become nil, invalid UTF-8
// bytes become U+FFFD, and RecordedAt loses its monotonic reading. Scope
// keeps the former behavior of a verbatim Scope.Clone() deep copy.
func cloneFact(f metering.Fact) metering.Fact {
	out := f
	out.FactID = coerceJSONUTF8(f.FactID)
	out.StreamID = coerceJSONUTF8(f.StreamID)
	out.SourceEventKind = coerceJSONUTF8(f.SourceEventKind)
	out.SourceID = coerceJSONUTF8(f.SourceID)
	out.Kind = metering.FactKind(coerceJSONUTF8(string(f.Kind)))
	out.Perspective = metering.EconomicPerspective(coerceJSONUTF8(string(f.Perspective)))
	out.Boundary = metering.Boundary(coerceJSONUTF8(string(f.Boundary)))
	out.Lifecycle = metering.LifecycleScope(coerceJSONUTF8(string(f.Lifecycle)))
	// Coerce Correlation fields in place on the copy out := f already made,
	// never via a struct literal: a literal would silently zero any field
	// added to Correlation after this clone was written.
	out.Correlation.RequestID = coerceJSONUTF8(f.Correlation.RequestID)
	out.Correlation.ALegID = coerceJSONUTF8(f.Correlation.ALegID)
	out.Correlation.BLegID = coerceJSONUTF8(f.Correlation.BLegID)
	out.Correlation.AttemptID = coerceJSONUTF8(f.Correlation.AttemptID)
	out.Correlation.TraceID = coerceJSONUTF8(f.Correlation.TraceID)
	out.Correlation.SessionID = coerceJSONUTF8(f.Correlation.SessionID)
	out.Scope = f.Scope.Clone()
	out.FrontendID = coerceJSONUTF8(f.FrontendID)
	out.BackendID = coerceJSONUTF8(f.BackendID)
	out.Model = coerceJSONUTF8(f.Model)
	out.AttemptOutcome = metering.AttemptOutcome(coerceJSONUTF8(string(f.AttemptOutcome)))
	out.Surfaced = metering.SurfacedState(coerceJSONUTF8(string(f.Surfaced)))
	if len(f.Quantities) > 0 {
		out.Quantities = slices.Clone(f.Quantities)
		for i := range out.Quantities {
			out.Quantities[i].Component = coerceJSONUTF8(out.Quantities[i].Component)
			out.Quantities[i].Unit = coerceJSONUTF8(out.Quantities[i].Unit)
			out.Quantities[i].Schema = coerceJSONUTF8(out.Quantities[i].Schema)
		}
	} else {
		out.Quantities = nil
	}
	if f.Money != nil {
		money := *f.Money
		money.Currency = coerceJSONUTF8(money.Currency)
		money.Source = metering.Source(coerceJSONUTF8(string(money.Source)))
		out.Money = &money
	}
	out.Source = metering.Source(coerceJSONUTF8(string(f.Source)))
	out.Authority = metering.Authority(coerceJSONUTF8(string(f.Authority)))
	out.Presence = metering.Presence(coerceJSONUTF8(string(f.Presence)))
	out.Supersedes = cloneStringSlice(f.Supersedes)
	out.PolicyVersion.ID = coerceJSONUTF8(f.PolicyVersion.ID)
	out.PolicyVersion.Version = coerceJSONUTF8(f.PolicyVersion.Version)
	out.RecordedAt = f.RecordedAt.Round(0)
	return out
}

func cloneStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	for i := range out {
		out[i] = coerceJSONUTF8(out[i])
	}
	return out
}

// coerceJSONUTF8 replaces each invalid UTF-8 byte with U+FFFD, matching the
// string coercion encoding/json applies when marshaling. Valid strings are
// returned unchanged without allocating.
func coerceJSONUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && size == 1 {
			b.WriteRune('\uFFFD')
			s = s[1:]
			continue
		}
		b.WriteString(s[:size])
		s = s[size:]
	}
	return b.String()
}

// filterPairs returns safe indexed projections for durable filter rows.
func filterPairs(f metering.Fact) [][2]string {
	pairs := [][2]string{
		{"stream_id", strings.TrimSpace(f.StreamID)},
		{"request_id", strings.TrimSpace(f.Correlation.RequestID)},
		{"a_leg_id", strings.TrimSpace(f.Correlation.ALegID)},
		{"b_leg_id", strings.TrimSpace(f.Correlation.BLegID)},
		{"attempt_id", strings.TrimSpace(f.Correlation.AttemptID)},
		{"trace_id", strings.TrimSpace(f.Correlation.TraceID)},
		{"session_id", strings.TrimSpace(f.Correlation.SessionID)},
		{"perspective", string(f.Perspective)},
		{"boundary", string(f.Boundary)},
		{"lifecycle", string(f.Lifecycle)},
		{"kind", string(f.Kind)},
		{"presence", string(f.Presence)},
		{"source", string(f.Source)},
		{"authority", string(f.Authority)},
		{"identity_version", strconv.Itoa(f.EffectiveIdentityVersion())},
		{"frontend_id", strings.TrimSpace(f.FrontendID)},
		{"backend_id", strings.TrimSpace(f.BackendID)},
		{"model", strings.TrimSpace(f.Model)},
	}
	addScope := func(name string, v scope.Value) {
		if v.IsKnown() && strings.TrimSpace(v.Value) != "" {
			pairs = append(pairs, [2]string{name, strings.TrimSpace(v.Value)})
		}
	}
	addScope("principal_id", f.Scope.PrincipalID)
	addScope("credential_id", f.Scope.CredentialID)
	addScope("tenant_id", f.Scope.TenantID)
	addScope("organization_id", f.Scope.OrganizationID)
	addScope("workspace_id", f.Scope.WorkspaceID)
	addScope("project_id", f.Scope.ProjectID)
	addScope("department_id", f.Scope.DepartmentID)
	addScope("cost_center_id", f.Scope.CostCenterID)
	if id := strings.TrimSpace(f.PolicyVersion.ID); id != "" {
		pairs = append(pairs, [2]string{"rule_id", id})
	}
	out := make([][2]string, 0, len(pairs))
	for _, p := range pairs {
		if p[1] == "" {
			continue
		}
		out = append(out, p)
	}
	return out
}

var (
	_ metering.Recorder = (*MemoryStore)(nil)
	_ metering.Querier  = (*MemoryStore)(nil)
)
