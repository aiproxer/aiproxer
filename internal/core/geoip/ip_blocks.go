package geoip

import (
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

const (
	MaxIPBlocks          = 4096
	MaxAutomaticIPBlocks = 1024
	MaxBlockTTL          = 720 * time.Hour
)

var (
	ErrInvalidIPBlock     = errors.New("invalid IP block")
	ErrIPBlockCapacity    = errors.New("IP block capacity reached")
	ErrIPBlockUnavailable = errors.New("admin state unavailable")
)

type IPBlock struct {
	Prefix    netip.Prefix `json:"prefix"`
	ExpiresAt *time.Time   `json:"expires_at,omitempty"`
}

// IPBlockRule carries the private reason alongside the public rule shape.
type IPBlockRule struct {
	IPBlock
	Reason string
}

type IPBlocks struct {
	mu        sync.RWMutex
	rules     map[netip.Prefix]ipBlockRule
	automatic map[netip.Prefix]ipBlockRule
	effective map[netip.Prefix]ipBlockRule
	now       func() time.Time
	denials   atomic.Uint64
	revision  int64
}

type ipBlockRule struct {
	expiry time.Time
	reason string
}

// PreparedIPBlocks is an immutable automatic aggregate; its zero value clears it.
// Preparation retains no caller-owned slices or deadline pointers.
type PreparedIPBlocks struct {
	rules map[netip.Prefix]ipBlockRule
}

// PrepareAutomaticIPBlocks validates the entire lane without changing any owner.
// Prefixes must be canonical, deadlines finite and absolute. Duplicate prefixes
// combine by latest deadline; expired deadlines are never renewed.
func PrepareAutomaticIPBlocks(rules []IPBlock) (PreparedIPBlocks, error) {
	if len(rules) == 0 {
		return PreparedIPBlocks{}, nil
	}
	next := make(map[netip.Prefix]ipBlockRule, min(len(rules), MaxAutomaticIPBlocks))
	for _, rule := range rules {
		if _, err := NewIPBlockRule(rule.Prefix, 0, "", time.Time{}); err != nil {
			return PreparedIPBlocks{}, err
		}
		if rule.ExpiresAt == nil || rule.ExpiresAt.IsZero() {
			return PreparedIPBlocks{}, ErrInvalidIPBlock
		}
		prior, exists := next[rule.Prefix]
		if !exists || prior.expiry.Before(*rule.ExpiresAt) {
			next[rule.Prefix] = ipBlockRule{expiry: *rule.ExpiresAt}
		}
		if len(next) > MaxAutomaticIPBlocks {
			return PreparedIPBlocks{}, ErrIPBlockCapacity
		}
	}
	return PreparedIPBlocks{rules: next}, nil
}

// InstallAutomatic cannot fail after preparation and composes with the current
// manual lane under its lock, without changing manual revisions or ownership.
func (s *IPBlocks) InstallAutomatic(prepared PreparedIPBlocks) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.automatic = prepared.rules
	s.composeLocked()
}

func (s *IPBlocks) composeLocked() {
	if len(s.automatic) == 0 {
		s.effective = s.rules
		return
	}
	next := maps.Clone(s.rules)
	for p, rule := range s.automatic {
		manual, exists := next[p]
		if !exists || (!manual.expiry.IsZero() && manual.expiry.Before(rule.expiry)) {
			next[p] = rule
		}
	}
	s.effective = next
}

func NewIPBlocks(now func() time.Time) *IPBlocks {
	rules := make(map[netip.Prefix]ipBlockRule)
	return &IPBlocks{rules: rules, effective: rules, now: now}
}

func ParseIPBlock(key string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(key)
	if err != nil {
		a, e := netip.ParseAddr(key)
		if e != nil || a.Zone() != "" {
			return netip.Prefix{}, ErrInvalidIPBlock
		}
		p = netip.PrefixFrom(a, a.BitLen())
	}
	if p.Addr().Is4In6() {
		if p.Bits() < 96 {
			return netip.Prefix{}, ErrInvalidIPBlock
		}
		p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
	}
	return p.Masked(), nil
}

// NewIPBlockRule validates a canonical prefix and fixes its absolute deadline once.
func NewIPBlockRule(p netip.Prefix, ttl time.Duration, reason string, now time.Time) (IPBlockRule, error) {
	if !p.IsValid() || p != p.Masked() || p.Addr().Is4In6() || ttl < 0 || ttl > MaxBlockTTL || len(reason) > 256 || strings.ContainsFunc(reason, unicode.IsControl) {
		return IPBlockRule{}, ErrInvalidIPBlock
	}
	var expiry time.Time
	if ttl > 0 {
		expiry = now.Add(ttl).UTC()
	}
	return IPBlockRule{IPBlock: ipBlockDTO(p, expiry), Reason: reason}, nil
}

func (s *IPBlocks) Put(p netip.Prefix, ttl time.Duration, reason string) (IPBlock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	rule, err := NewIPBlockRule(p, ttl, reason, now)
	if err != nil {
		return IPBlock{}, err
	}
	for k, v := range s.rules {
		if !activeIPBlock(v.expiry, now) {
			delete(s.rules, k)
		}
	}
	if _, ok := s.rules[p]; !ok && len(s.rules) >= MaxIPBlocks {
		return IPBlock{}, ErrIPBlockCapacity
	}
	var expiry time.Time
	if rule.ExpiresAt != nil {
		expiry = *rule.ExpiresAt
	}
	s.rules[p] = ipBlockRule{expiry: expiry, reason: reason}
	s.composeLocked()
	return rule.IPBlock, nil
}

// ApplySnapshot atomically replaces rules only for a newer revision, without renewing expiry.
func (s *IPBlocks) ApplySnapshot(revision int64, rules []IPBlockRule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if revision <= s.revision {
		return nil
	}
	now := s.now()
	next := make(map[netip.Prefix]ipBlockRule, len(rules))
	for _, rule := range rules {
		if _, err := NewIPBlockRule(rule.Prefix, 0, rule.Reason, now); err != nil {
			return err
		}
		var expiry time.Time
		if rule.ExpiresAt != nil {
			expiry = *rule.ExpiresAt
		}
		if activeIPBlock(expiry, now) {
			next[rule.Prefix] = ipBlockRule{expiry: expiry, reason: rule.Reason}
		}
	}
	if len(next) > MaxIPBlocks {
		return ErrIPBlockCapacity
	}
	s.rules, s.revision = next, revision
	s.composeLocked()
	return nil
}

func (s *IPBlocks) Delete(p netip.Prefix) (removed, reasonSupplied bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rule, ok := s.rules[p]
	delete(s.rules, p)
	s.composeLocked()
	return ok && activeIPBlock(rule.expiry, s.now()), rule.reason != ""
}

func (s *IPBlocks) List() []IPBlock {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]IPBlock, 0, len(s.rules))
	now := s.now()
	for p, v := range s.rules {
		if activeIPBlock(v.expiry, now) {
			out = append(out, ipBlockDTO(p, v.expiry))
		}
	}
	slices.SortFunc(out, func(a, b IPBlock) int { return strings.Compare(a.Prefix.String(), b.Prefix.String()) })
	return out
}

// Denied rejects unknown sources only while an active rule exists.
func (s *IPBlocks) Denied(addr netip.Addr) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.effective) == 0 {
		return false
	}
	now := s.now()
	for p, v := range s.effective {
		if activeIPBlock(v.expiry, now) && (!addr.IsValid() || p.Contains(addr.Unmap())) {
			return true
		}
	}
	return false
}

func (s *IPBlocks) RecordDenial() uint64       { return s.denials.Add(1) }
func activeIPBlock(expiry, now time.Time) bool { return expiry.IsZero() || now.Before(expiry) }
func ipBlockDTO(p netip.Prefix, expiry time.Time) IPBlock {
	row := IPBlock{Prefix: p}
	if !expiry.IsZero() {
		row.ExpiresAt = &expiry
	}
	return row
}
