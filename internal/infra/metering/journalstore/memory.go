package journalstore

import (
	"context"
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
)

// MemoryConfig configures an in-memory metering journal.
type MemoryConfig struct {
	StoreID         string
	DefaultPageSize int
	MaxPageSize     int
	Now             func() time.Time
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

	s.mu.Lock()
	defer s.mu.Unlock()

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
			return err
		}
	}

	for _, candidate := range lookupKeys {
		idx, ok := s.bySource[candidate]
		if !ok {
			continue
		}
		return s.replayOrCollision(idx, cloned)
	}
	// A stored row is not always reachable through the incoming fact's own
	// source keys: legacy/preload rows are seeded under an explicit key. The
	// identity index keeps those rows reachable without rescanning the whole
	// journal, so appending stays constant-time as the journal grows. It holds
	// the earliest row for each identity, which is the row the former scan
	// returned first.
	if idx, ok := s.byIdentity[identityOf(cloned)]; ok {
		return s.replayOrCollision(idx, cloned)
	}

	s.appendStored(key, cloned)
	return nil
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

// appendStored records one owned fact and maintains the indexes it feeds:
// source key, trimmed identity, trimmed FactID, and the supersession edges the
// row contributes. Every index keeps the first row stored for a key, which is
// the row a journal-wide scan would have returned first.
func (s *MemoryStore) appendStored(source string, fact metering.Fact) {
	s.seq++
	idx := len(s.facts)
	s.bySource[source] = idx
	identity := identityOf(fact)
	if _, ok := s.byIdentity[identity]; !ok {
		s.byIdentity[identity] = idx
	}
	factID := strings.TrimSpace(fact.FactID)
	if _, ok := s.byFactID[factID]; !ok {
		s.byFactID[factID] = idx
	}
	if fact.Kind.RequiresSupersedes() {
		for _, raw := range fact.Supersedes {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			s.supersessionEdges[factID] = append(s.supersessionEdges[factID], id)
		}
	}
	s.facts = append(s.facts, storedFact{seq: s.seq, source: source, fact: fact})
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.bySource[key]; ok {
		return fmt.Errorf("metering/journalstore: seed source key already present")
	}
	s.appendStored(key, cloned)
	return nil
}

// List returns a bounded page of facts matching the query.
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
	offset := 0
	if cur := strings.TrimSpace(q.Cursor); cur != "" {
		n, err := strconv.Atoi(cur)
		if err != nil || n < 0 {
			return metering.Page{}, fmt.Errorf("metering/journalstore: invalid cursor")
		}
		offset = n
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	matched := make([]metering.Fact, 0)
	for _, row := range s.facts {
		if !metering.FactMatchesQuery(row.fact, q) {
			continue
		}
		matched = append(matched, cloneFact(row.fact))
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if matched[i].StreamID != matched[j].StreamID {
			return matched[i].StreamID < matched[j].StreamID
		}
		return matched[i].Sequence < matched[j].Sequence
	})
	if offset > len(matched) {
		offset = len(matched)
	}
	end := min(offset+limit, len(matched))
	page := metering.Page{
		Facts:       matched[offset:end],
		Unsupported: append([]metering.UnsupportedFilter(nil), unsupported...),
	}
	if end < len(matched) {
		page.NextCursor = strconv.Itoa(end)
	}
	return page, nil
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
