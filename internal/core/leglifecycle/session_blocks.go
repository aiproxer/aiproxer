package leglifecycle

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

var (
	ErrSessionBlocked          = errors.New("session blocked by operator")
	ErrSessionBlockCapacity    = errors.New("session block capacity reached")
	ErrSessionBlockTTL         = errors.New("invalid session block ttl")
	ErrSessionBlockUnavailable = errors.New("session block state unavailable")
)

const (
	maxSessionBlocks          = 4096
	maxSessionBlockTTL        = 720 * time.Hour
	MaxAutomaticSessionBlocks = 256
)

// SessionBlockKey preserves the original target namespace and trusted ownership.
type SessionBlockKey struct {
	ALegID    string
	Qualifier scope.Qualifier
}

func (k SessionBlockKey) valid() bool {
	return k.Qualifier.Valid() && k.ALegID != "" && strings.TrimSpace(k.ALegID) == k.ALegID && !strings.ContainsFunc(k.ALegID, unicode.IsControl)
}

func (k SessionBlockKey) matches(call LiveCall) bool {
	return call.ALegID == k.ALegID && k.Qualifier.Matches(call.principalScope())
}

func (k SessionBlockKey) unit() terminationUnit {
	if k.Qualifier == (scope.Qualifier{}) {
		return unitLineage
	}
	return unitExecution
}

type SessionBlock struct {
	Qualifier scope.Qualifier `json:"qualifier,omitzero"`
	ALegID    string          `json:"a_leg_id"`
	ExpiresAt *time.Time      `json:"expires_at,omitempty"`
	Reason    string          `json:"reason,omitempty"`
}

// AutomaticSessionBlock restricts the original qualified session namespace until
// a finite absolute deadline, without withdrawing already admitted work.
type AutomaticSessionBlock struct {
	SessionBlockKey
	ExpiresAt time.Time
}

// PreparedSessionBlocks is an immutable aggregate; its zero value clears it.
type PreparedSessionBlocks struct {
	rules map[SessionBlockKey]time.Time
}

// PrepareAutomaticSessionBlocks validates the entire aggregate before publication.
// Duplicate full keys combine by latest deadline, independently of input order.
func PrepareAutomaticSessionBlocks(rules []AutomaticSessionBlock) (PreparedSessionBlocks, error) {
	next := make(map[SessionBlockKey]time.Time, min(len(rules), MaxAutomaticSessionBlocks))
	for _, rule := range rules {
		if !rule.valid() || rule.ExpiresAt.IsZero() {
			return PreparedSessionBlocks{}, ErrSessionBlockUnavailable
		}
		prior, exists := next[rule.SessionBlockKey]
		if !exists || prior.Before(rule.ExpiresAt) {
			next[rule.SessionBlockKey] = rule.ExpiresAt
		}
		if len(next) > MaxAutomaticSessionBlocks {
			return PreparedSessionBlocks{}, ErrSessionBlockCapacity
		}
	}
	return PreparedSessionBlocks{rules: next}, nil
}

// InstallAutomaticSessionBlocks cannot fail after preparation. It composes with
// current manual state under the registration lock, without a manual revision.
func (c *Coordinator) InstallAutomaticSessionBlocks(prepared PreparedSessionBlocks) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.automaticSessionBlocks = prepared.rules
	c.composeSessionBlocksLocked()
}

func (c *Coordinator) composeSessionBlocksLocked() {
	if len(c.automaticSessionBlocks) == 0 {
		c.effectiveSessionBlocks = c.sessionBlocks
		return
	}
	next := make(map[SessionBlockKey]SessionBlock, len(c.sessionBlocks)+len(c.automaticSessionBlocks))
	maps.Copy(next, c.sessionBlocks)
	for key, expiry := range c.automaticSessionBlocks {
		manual, exists := next[key]
		if !exists || (manual.ExpiresAt != nil && manual.ExpiresAt.Before(expiry)) {
			next[key] = SessionBlock{ALegID: key.ALegID, Qualifier: key.Qualifier, ExpiresAt: &expiry}
		}
	}
	c.effectiveSessionBlocks = next
}

func (c *Coordinator) sessionAdmissionBlockedLocked(key SessionBlockKey, now time.Time) bool {
	if len(c.automaticSessionBlocks) == 0 {
		return c.sessionKeyBlockedLocked(key, now)
	}
	if manual, ok := c.sessionBlocks[key]; ok && manual.expired(now) {
		delete(c.sessionBlocks, key)
		if expiry, ok := c.automaticSessionBlocks[key]; ok {
			c.effectiveSessionBlocks[key] = SessionBlock{ALegID: key.ALegID, Qualifier: key.Qualifier, ExpiresAt: &expiry}
		} else {
			delete(c.effectiveSessionBlocks, key)
		}
	}
	block, ok := c.effectiveSessionBlocks[key]
	return ok && !block.expired(now)
}

func (c *Coordinator) sessionClock() time.Time {
	if c.cfg.Now != nil {
		return c.cfg.Now().UTC()
	}
	return time.Now().UTC()
}

func (b SessionBlock) expired(now time.Time) bool {
	return b.ExpiresAt != nil && !now.Before(*b.ExpiresAt)
}

func (c *Coordinator) sessionBlockedLocked(id string, now time.Time) bool {
	return c.sessionAdmissionBlockedLocked(SessionBlockKey{ALegID: id}, now)
}

func (c *Coordinator) sessionKeyBlockedLocked(key SessionBlockKey, now time.Time) bool {
	block, ok := c.sessionBlocks[key]
	if ok && block.expired(now) {
		delete(c.sessionBlocks, key)
		return false
	}
	return ok
}

func (c *Coordinator) SampleSessionBlockRefusal() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.sessionClock()
	if !c.lastSessionRefusal.IsZero() && now.Sub(c.lastSessionRefusal) < time.Second {
		return false
	}
	c.lastSessionRefusal = now
	return true
}

func (c *Coordinator) SessionBlocked(id string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionBlockedLocked(id, c.sessionClock())
}

// SessionBlockedFor checks only global and applicable qualified keys, never all rules.
func (c *Coordinator) SessionBlockedFor(id string, view scope.PrincipalScopeView) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionBlockedForLocked(id, view, c.sessionClock())
}

func (c *Coordinator) sessionBlockedForLocked(id string, view scope.PrincipalScopeView, now time.Time) bool {
	for _, q := range [3]scope.Qualifier{{}, {Tenant: view.TenantID}, {Tenant: view.TenantID, Department: view.DepartmentID}} {
		if q.Valid() && q.Matches(view) && c.sessionAdmissionBlockedLocked(SessionBlockKey{ALegID: id, Qualifier: q}, now) {
			return true
		}
	}
	return false
}

// putSessionBlockLocked is called at live operator withdrawal acceptance while
// the same lock excludes registration of later work for the lineage.
func (c *Coordinator) putSessionBlockLocked(id, reason string, ttl time.Duration) error {
	return c.putQualifiedSessionBlockLocked(SessionBlockKey{ALegID: id}, reason, ttl)
}

func (c *Coordinator) putQualifiedSessionBlockLocked(key SessionBlockKey, reason string, ttl time.Duration) error {
	if !key.valid() {
		return ErrSessionBlockUnavailable
	}
	if ttl < 0 || ttl > maxSessionBlockTTL {
		return ErrSessionBlockTTL
	}
	now := c.sessionClock()
	for key, block := range c.sessionBlocks {
		if block.expired(now) {
			delete(c.sessionBlocks, key)
		}
	}
	if _, ok := c.sessionBlocks[key]; !ok && len(c.sessionBlocks) >= maxSessionBlocks {
		return ErrSessionBlockCapacity
	}
	block := SessionBlock{ALegID: key.ALegID, Qualifier: key.Qualifier, Reason: reason}
	if ttl != 0 {
		expires := now.Add(ttl)
		block.ExpiresAt = &expires
	}
	if c.sessionBlocks == nil {
		c.sessionBlocks = make(map[SessionBlockKey]SessionBlock)
	}
	c.sessionBlocks[key] = block
	c.composeSessionBlocksLocked()
	return nil
}

func (c *Coordinator) TerminateSession(ctx context.Context, id, reason string, ttl time.Duration) (TerminationResult, error) {
	return c.TerminateSessionQualified(ctx, SessionBlockKey{ALegID: id}, reason, ttl)
}

func (c *Coordinator) TerminateSessionQualified(ctx context.Context, key SessionBlockKey, reason string, ttl time.Duration) (TerminationResult, error) {
	if !key.valid() {
		return TerminationResult{}, ErrSessionBlockUnavailable
	}
	return c.terminate(ctx, key.matches, key.unit(), func() error {
		// Retain only a safe category, never free-form operator input.
		if reason != "" {
			reason = "provided"
		}
		return c.putQualifiedSessionBlockLocked(key, reason, ttl)
	})
}

// SessionBlockCommitter persists outside the coordinator's lifecycle locks.
// An error may mean an unknown commit outcome; it never authorizes cancellation.
type SessionBlockCommitter interface {
	CommitSessionBlock(context.Context, SessionBlock) (int64, []SessionBlock, error)
	DeleteSessionBlock(context.Context, SessionBlockKey) (int64, []SessionBlock, bool, error)
}

// sessionReservation retains acceptance even if the observed work ends during SQL.
type sessionReservation struct {
	accepted TerminationResult
	done     chan struct{}
}

func (c *Coordinator) sessionOperation(ctx context.Context, key SessionBlockKey) (*sessionReservation, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		prior := c.sessionOperations[key]
		if prior == nil {
			token := &sessionReservation{done: make(chan struct{})}
			if c.sessionOperations == nil {
				c.sessionOperations = make(map[SessionBlockKey]*sessionReservation)
			}
			c.sessionOperations[key] = token
			c.mu.Unlock()
			return token, nil
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-prior.done:
		}
	}
}

func (c *Coordinator) releaseSessionOperation(key SessionBlockKey, token *sessionReservation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionOperations[key] == token {
		delete(c.sessionOperations, key)
		close(token.done)
	}
}

func (c *Coordinator) reserveSessionLocked(key SessionBlockKey, token *sessionReservation) {
	scopes := make(map[*aLegLifecycle]struct{})
	for o := range c.live {
		if !key.matches(LiveCall{ALegID: o.id, LiveFacts: o.facts}) || o.operatorContext.Err() != nil {
			continue
		}
		if o.scope != nil {
			a := o.scope.aLegLifecycle
			a.mu.Lock()
			active := !a.canceled && !a.ended
			a.mu.Unlock()
			if !active {
				continue
			}
			if _, accepted := scopes[a]; accepted && key.unit() == unitLineage {
				continue
			}
			scopes[a] = struct{}{}
		}
		token.accepted.Scopes++
		token.accepted.ALegIDs = append(token.accepted.ALegIDs, o.id)
	}
}

// TerminateSessionDurable accepts live work before SQL, then installs the newest
// snapshot and withdraws registered-first work under the admission lock.
func (c *Coordinator) TerminateSessionDurable(ctx context.Context, id, reason string, ttl time.Duration, committer SessionBlockCommitter) (TerminationResult, error) {
	return c.TerminateSessionQualifiedDurable(ctx, SessionBlockKey{ALegID: id}, reason, ttl, committer)
}

func (c *Coordinator) TerminateSessionQualifiedDurable(ctx context.Context, key SessionBlockKey, reason string, ttl time.Duration, committer SessionBlockCommitter) (TerminationResult, error) {
	if !key.valid() {
		return TerminationResult{}, ErrSessionBlockUnavailable
	}
	if ttl < 0 || ttl > maxSessionBlockTTL {
		return TerminationResult{}, ErrSessionBlockTTL
	}
	if c == nil {
		return TerminationResult{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return TerminationResult{}, err
	}
	token, err := c.sessionOperation(ctx, key)
	if err != nil {
		return TerminationResult{}, err
	}
	defer c.releaseSessionOperation(key, token)
	c.mu.Lock()
	c.reserveSessionLocked(key, token)
	now := c.sessionClock()
	c.mu.Unlock()
	if token.accepted.Scopes == 0 {
		return TerminationResult{}, nil
	}
	block := SessionBlock{ALegID: key.ALegID, Qualifier: key.Qualifier}
	if reason != "" {
		block.Reason = "provided"
	}
	if ttl != 0 {
		expiry := now.Add(ttl)
		block.ExpiresAt = &expiry
	}
	revision, blocks, err := committer.CommitSessionBlock(ctx, block)
	if err != nil {
		return TerminationResult{}, err
	}
	c.mu.Lock()
	if c.sessionOperations[key] != token {
		c.mu.Unlock()
		return TerminationResult{}, ErrSessionBlockUnavailable
	}
	if err := c.applySessionSnapshotLocked(revision, blocks); err != nil {
		c.mu.Unlock()
		return TerminationResult{}, err
	}
	result, cleanups, err := c.terminateLocked(key.matches, key.unit(), nil)
	c.mu.Unlock()
	if err != nil {
		return TerminationResult{}, err
	}
	if result.Scopes == 0 {
		result = token.accepted
	}
	return finishTermination(ctx, result, cleanups)
}

func (c *Coordinator) DeleteSessionBlockDurable(ctx context.Context, id string, committer SessionBlockCommitter) (bool, error) {
	return c.DeleteSessionBlockQualifiedDurable(ctx, SessionBlockKey{ALegID: id}, committer)
}

func (c *Coordinator) DeleteSessionBlockQualifiedDurable(ctx context.Context, key SessionBlockKey, committer SessionBlockCommitter) (bool, error) {
	if !key.valid() {
		return false, ErrSessionBlockUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	token, err := c.sessionOperation(ctx, key)
	if err != nil {
		return false, err
	}
	defer c.releaseSessionOperation(key, token)
	revision, blocks, found, err := committer.DeleteSessionBlock(ctx, key)
	if err != nil {
		return false, err
	}
	if err := c.ApplySessionSnapshot(revision, blocks); err != nil {
		return false, err
	}
	return found, nil
}

// ApplySessionSnapshot never cancels live work; propagation is admission-only.
func (c *Coordinator) ApplySessionSnapshot(revision int64, blocks []SessionBlock) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.applySessionSnapshotLocked(revision, blocks)
}

func (c *Coordinator) applySessionSnapshotLocked(revision int64, blocks []SessionBlock) error {
	if revision <= c.sessionRevision {
		return nil
	}
	if len(blocks) > maxSessionBlocks {
		return ErrSessionBlockCapacity
	}
	next := make(map[SessionBlockKey]SessionBlock, len(blocks))
	for _, block := range blocks {
		key := SessionBlockKey{ALegID: block.ALegID, Qualifier: block.Qualifier}
		if !key.valid() {
			return ErrSessionBlockUnavailable
		}
		if block.ExpiresAt != nil {
			expiry := *block.ExpiresAt
			block.ExpiresAt = &expiry
		}
		next[key] = block
	}
	c.sessionBlocks, c.sessionRevision = next, revision
	c.composeSessionBlocksLocked()
	return nil
}

func (c *Coordinator) SessionBlocks() []SessionBlock {
	blocks := []SessionBlock{}
	if c == nil {
		return blocks
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.sessionClock()
	for id, block := range c.sessionBlocks {
		if c.sessionKeyBlockedLocked(id, now) {
			if block.ExpiresAt != nil {
				expires := *block.ExpiresAt
				block.ExpiresAt = &expires
			}
			blocks = append(blocks, block)
		}
	}
	c.composeSessionBlocksLocked()
	slices.SortFunc(blocks, func(a, b SessionBlock) int {
		return cmp.Or(cmp.Compare(a.ALegID, b.ALegID), cmp.Compare(a.Qualifier.Tenant.Value, b.Qualifier.Tenant.Value), cmp.Compare(a.Qualifier.Department.Value, b.Qualifier.Department.Value))
	})
	return blocks
}

func (c *Coordinator) RemoveSessionBlock(id string) bool {
	return c.RemoveSessionBlockQualified(SessionBlockKey{ALegID: id})
}

func (c *Coordinator) RemoveSessionBlockQualified(key SessionBlockKey) bool {
	if c == nil || !key.valid() {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	found := c.sessionKeyBlockedLocked(key, c.sessionClock())
	delete(c.sessionBlocks, key)
	c.composeSessionBlocksLocked()
	return found
}
