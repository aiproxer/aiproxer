package auth

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type BlockKind string

const (
	PrincipalBlock     BlockKind = "principal"
	CredentialBlock    BlockKind = "credential"
	TenantBlock        BlockKind = "tenant"
	DepartmentBlock    BlockKind = "department"
	MaxBlockTTL                  = 720 * time.Hour
	MaxBlockRules                = 4096
	MaxAutomaticBlocks           = 256
)

type BlockKey struct {
	Kind      BlockKind       `json:"kind"`
	ID        string          `json:"id"`
	Qualifier scope.Qualifier `json:"qualifier,omitzero"`
}

func (k BlockKey) Valid() bool {
	if !k.Qualifier.Valid() {
		return false
	}
	switch k.Kind {
	case PrincipalBlock, CredentialBlock, TenantBlock, DepartmentBlock:
		return k.ID != "" && len(k.ID) <= 256 && strings.TrimSpace(k.ID) == k.ID && !strings.ContainsAny(k.ID, "/\\") && safeBlockText(k.ID)
	default:
		return false
	}
}

func safeBlockText(s string) bool {
	return !strings.ContainsFunc(s, unicode.IsControl) && SanitizeScope(scope.PrincipalScopeView{PrincipalID: scope.Known(s)}) == nil
}

func (k BlockKey) Matches(principal, credential, tenant, department string) bool {
	if k.ID == "" || k.Qualifier != (scope.Qualifier{}) {
		return false
	}
	switch k.Kind {
	case PrincipalBlock:
		return k.ID == principal
	case CredentialBlock:
		return k.ID == credential
	case TenantBlock:
		return k.ID == tenant
	case DepartmentBlock:
		return k.ID == department
	default:
		return false
	}
}

type BlockRule struct {
	BlockKey
	Reason    string     `json:"reason,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

var (
	ErrBlockCapacity    = errors.New("block-capacity")
	ErrInvalidBlock     = errors.New("invalid-block")
	ErrBlockUnavailable = errors.New("admin-state-unavailable")
)

// AutomaticBlock is a neutral identity contribution with a finite absolute deadline.
// Source identity is not part of its genuine tenant/department qualifier.
type AutomaticBlock struct {
	BlockKey
	ExpiresAt time.Time
}

// PreparedBlocks is an immutable automatic aggregate; its zero value clears it.
type PreparedBlocks struct {
	rules map[BlockKey]time.Time
}

// PrepareAutomaticBlocks validates the entire aggregate without changing admission.
// Duplicate full keys combine by latest deadline, independently of input order.
func PrepareAutomaticBlocks(rules []AutomaticBlock) (PreparedBlocks, error) {
	next := make(map[BlockKey]time.Time, min(len(rules), MaxAutomaticBlocks))
	for _, rule := range rules {
		if !rule.Valid() || rule.ExpiresAt.IsZero() {
			return PreparedBlocks{}, ErrInvalidBlock
		}
		prior, exists := next[rule.BlockKey]
		if !exists || prior.Before(rule.ExpiresAt) {
			next[rule.BlockKey] = rule.ExpiresAt
		}
		if len(next) > MaxAutomaticBlocks {
			return PreparedBlocks{}, ErrBlockCapacity
		}
	}
	return PreparedBlocks{rules: next}, nil
}

// InstallAutomatic cannot fail after preparation. It composes with the current
// manual lane under its lock, without changing manual revisions or ownership.
func (s *BlockSet) InstallAutomatic(prepared PreparedBlocks) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.automatic = prepared.rules
	s.composeLocked()
}

func (s *BlockSet) composeLocked() {
	if len(s.automatic) == 0 {
		s.effective = s.rules
		return
	}
	next := maps.Clone(s.rules)
	for key, expiry := range s.automatic {
		manual, exists := next[key]
		if !exists || (manual.ExpiresAt != nil && manual.ExpiresAt.Before(expiry)) {
			next[key] = BlockRule{BlockKey: key, ExpiresAt: &expiry}
		}
	}
	s.effective = next
}

type BlockSet struct {
	mu          sync.Mutex
	rules       map[BlockKey]BlockRule
	automatic   map[BlockKey]time.Time
	effective   map[BlockKey]BlockRule
	revision    int64
	now         func() time.Time
	lastRefusal time.Time
	onRefusal   func()
}

func NewBlockSet(now func() time.Time, onRefusal func()) *BlockSet {
	if now == nil {
		now = time.Now
	}

	rules := make(map[BlockKey]BlockRule)
	return &BlockSet{rules: rules, effective: rules, now: now, onRefusal: onRefusal}
}

// active reports whether the rule still applies at now.
func (r BlockRule) active(now time.Time) bool {
	return r.ExpiresAt == nil || now.Before(*r.ExpiresAt)
}

func (s *BlockSet) prune(now time.Time) {
	for k, r := range s.rules {
		if !r.active(now) {
			delete(s.rules, k)
		}
	}
}

// NewBlockRule validates a mutation and computes its absolute deadline without changing enforcement.
func NewBlockRule(key BlockKey, reason string, ttl time.Duration, now time.Time) (BlockRule, error) {
	if !key.Valid() || len(reason) > 256 || !safeBlockText(reason) || ttl < 0 || ttl > MaxBlockTTL {
		return BlockRule{}, ErrInvalidBlock
	}
	rule := BlockRule{BlockKey: key, Reason: reason}
	if ttl > 0 {
		expiry := now.Add(ttl).UTC()
		rule.ExpiresAt = &expiry
	}
	return rule, nil
}

func (s *BlockSet) Put(key BlockKey, reason string, ttl time.Duration) (BlockRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	rule, err := NewBlockRule(key, reason, ttl, now)
	if err != nil {
		return BlockRule{}, err
	}
	s.prune(now)
	if _, ok := s.rules[key]; !ok && len(s.rules) >= MaxBlockRules {
		return BlockRule{}, ErrBlockCapacity
	}
	s.rules[key] = rule
	s.composeLocked()
	return cloneBlock(rule), nil
}

// ApplySnapshot replaces all identity namespaces atomically, only for a newer revision.
// Deadlines are absolute; expired rules are discarded without renewing their lifetime.
func (s *BlockSet) ApplySnapshot(revision int64, rules []BlockRule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if revision <= s.revision {
		return nil
	}
	next := make(map[BlockKey]BlockRule, len(rules))
	now := s.now()
	for _, rule := range rules {
		if !rule.Valid() || len(rule.Reason) > 256 || !safeBlockText(rule.Reason) {
			return ErrInvalidBlock
		}
		if rule.active(now) {
			next[rule.BlockKey] = cloneBlock(rule)
		}
	}
	if len(next) > MaxBlockRules {
		return ErrBlockCapacity
	}
	s.rules, s.revision = next, revision
	s.composeLocked()
	return nil
}

func cloneBlock(r BlockRule) BlockRule {
	if r.ExpiresAt != nil {
		expiry := *r.ExpiresAt
		r.ExpiresAt = &expiry
	}
	return r
}

func (s *BlockSet) Delete(key BlockKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(s.now())
	_, ok := s.rules[key]
	delete(s.rules, key)
	s.composeLocked()
	return ok
}

func (s *BlockSet) List() []BlockRule {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(s.now())
	s.composeLocked()
	out := make([]BlockRule, 0, len(s.rules))
	for _, r := range s.rules {
		out = append(out, cloneBlock(r))
	}
	slices.SortFunc(out, func(a, b BlockRule) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID),
			cmp.Compare(a.Qualifier.Tenant.Value, b.Qualifier.Tenant.Value),
			cmp.Compare(a.Qualifier.Department.Value, b.Qualifier.Department.Value))
	})
	return out
}

func (s *BlockSet) Refused(view scope.PrincipalScopeView) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	now := s.now()
	qualifiers := [3]scope.Qualifier{
		{},
		{Tenant: view.TenantID},
		{Tenant: view.TenantID, Department: view.DepartmentID},
	}
	matched := s.blockedLocked(PrincipalBlock, view.PrincipalID, qualifiers, now) ||
		s.blockedLocked(CredentialBlock, view.CredentialID, qualifiers, now) ||
		s.blockedLocked(TenantBlock, view.TenantID, qualifiers, now) ||
		s.blockedLocked(DepartmentBlock, view.DepartmentID, qualifiers, now)
	emit := matched && (s.lastRefusal.IsZero() || now.Sub(s.lastRefusal) >= time.Second)
	if emit {
		s.lastRefusal = now
	}
	s.mu.Unlock()
	if emit && s.onRefusal != nil {
		s.onRefusal()
	}
	return matched
}

// blockedLocked matches one scope value against the active rules. The caller
// holds s.mu.
func (s *BlockSet) blockedLocked(kind BlockKind, value scope.Value, qualifiers [3]scope.Qualifier, now time.Time) bool {
	if !value.IsKnown() {
		return false
	}
	for _, qualifier := range qualifiers {
		if !qualifier.Valid() {
			continue
		}
		rule, ok := s.effective[BlockKey{Kind: kind, ID: value.String(), Qualifier: qualifier}]
		if ok && rule.active(now) {
			return true
		}
	}
	return false
}

type (
	blockAdmissionKey struct{}
	blockAdmission    struct {
		set  *BlockSet
		view scope.PrincipalScopeView
	}
)

func WithBlockAdmission(ctx context.Context, set *BlockSet, view scope.PrincipalScopeView) context.Context {
	return context.WithValue(ctx, blockAdmissionKey{}, blockAdmission{set, view})
}

func BlockedAdmission(ctx context.Context) bool {
	admission, ok := ctx.Value(blockAdmissionKey{}).(blockAdmission)
	return ok && admission.set.Refused(admission.view)
}
