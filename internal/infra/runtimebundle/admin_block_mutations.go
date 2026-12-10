package runtimebundle

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/infra/adminblocks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

// adminBlockMutations borrows the repository and local owners. Process startup
// alone supplies this optional binding; nil preserves process-local mutations.
type adminBlockMutations struct {
	repository adminblocks.Repository
	scope      string
	identity   *coreauth.BlockSet
	address    *coregeoip.IPBlocks
	session    *leglifecycle.Coordinator
	mu         sync.Mutex
	closing    bool
	commits    sync.WaitGroup
	cancel     context.CancelFunc
	worker     sync.WaitGroup
}

func (h *Host) PutIdentityBlock(ctx context.Context, key coreauth.BlockKey, reason string, ttl time.Duration) (coreauth.BlockRule, error) {
	if h.process.AdminBlocks == nil {
		return h.IdentityBlocks().Put(key, reason, ttl)
	}
	binding := h.process.AdminBlocks
	done, err := binding.begin()
	if err != nil {
		return coreauth.BlockRule{}, coreauth.ErrBlockUnavailable
	}
	defer done()
	now := time.Now()
	rule, err := coreauth.NewBlockRule(key, reason, ttl, now)
	if err != nil {
		return coreauth.BlockRule{}, err
	}
	stored := adminblocks.Rule{Kind: adminblocks.Identity, Key: string(key.Kind) + "/" + key.ID, Qualifier: key.Qualifier, Reason: rule.Reason}
	if rule.ExpiresAt != nil {
		stored.ExpiresAt = *rule.ExpiresAt
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	snapshot, err := binding.repository.Put(ctx, binding.scope, stored, now)
	if err != nil {
		return coreauth.BlockRule{}, adminBlockError(err)
	}
	if err := binding.applyIdentitySnapshot(snapshot); err != nil {
		return coreauth.BlockRule{}, coreauth.ErrBlockUnavailable
	}
	return rule, nil
}

func (h *Host) DeleteIdentityBlock(ctx context.Context, key coreauth.BlockKey) (bool, error) {
	if !key.Valid() {
		return false, coreauth.ErrInvalidBlock
	}
	if h.process.AdminBlocks == nil {
		return h.IdentityBlocks().Delete(key), nil
	}
	binding := h.process.AdminBlocks
	done, err := binding.begin()
	if err != nil {
		return false, coreauth.ErrBlockUnavailable
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result, err := binding.repository.DeleteQualified(ctx, binding.scope, adminblocks.Identity, string(key.Kind)+"/"+key.ID, key.Qualifier, time.Now())
	if err != nil {
		return false, adminBlockError(err)
	}
	if err := binding.applyIdentitySnapshot(result.Snapshot); err != nil {
		return false, coreauth.ErrBlockUnavailable
	}
	return result.Found, nil
}

func (h *Host) PutIPBlock(ctx context.Context, prefix netip.Prefix, ttl time.Duration, reason string) (coregeoip.IPBlock, error) {
	if h.process.AdminBlocks == nil {
		return h.IPBlocks().Put(prefix, ttl, reason)
	}
	binding := h.process.AdminBlocks
	done, err := binding.begin()
	if err != nil {
		return coregeoip.IPBlock{}, coregeoip.ErrIPBlockUnavailable
	}
	defer done()
	now := time.Now()
	rule, err := coregeoip.NewIPBlockRule(prefix, ttl, reason, now)
	if err != nil {
		return coregeoip.IPBlock{}, err
	}
	stored := adminblocks.Rule{Kind: adminblocks.Address, Key: prefix.String(), Reason: reason}
	if rule.ExpiresAt != nil {
		stored.ExpiresAt = *rule.ExpiresAt
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	snapshot, err := binding.repository.Put(ctx, binding.scope, stored, now)
	if err != nil {
		if errors.Is(err, adminblocks.ErrCapacity) {
			return coregeoip.IPBlock{}, coregeoip.ErrIPBlockCapacity
		}
		return coregeoip.IPBlock{}, coregeoip.ErrIPBlockUnavailable
	}
	if err := binding.applyAddressSnapshot(snapshot); err != nil {
		return coregeoip.IPBlock{}, coregeoip.ErrIPBlockUnavailable
	}
	return rule.IPBlock, nil
}

func (h *Host) DeleteIPBlock(ctx context.Context, prefix netip.Prefix) (removed, reasonSupplied bool, err error) {
	if _, err := coregeoip.NewIPBlockRule(prefix, 0, "", time.Time{}); err != nil {
		return false, false, err
	}
	if h.process.AdminBlocks == nil {
		removed, reasonSupplied = h.IPBlocks().Delete(prefix)
		return removed, reasonSupplied, nil
	}
	binding := h.process.AdminBlocks
	done, err := binding.begin()
	if err != nil {
		return false, false, coregeoip.ErrIPBlockUnavailable
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result, err := binding.repository.Delete(ctx, binding.scope, adminblocks.Address, prefix.String(), time.Now())
	if err != nil {
		return false, false, coregeoip.ErrIPBlockUnavailable
	}
	if err := binding.applyAddressSnapshot(result.Snapshot); err != nil {
		return false, false, coregeoip.ErrIPBlockUnavailable
	}
	return result.Found, result.ReasonSupplied, nil
}

func adminBlockError(err error) error {
	if errors.Is(err, adminblocks.ErrCapacity) {
		return coreauth.ErrBlockCapacity
	}
	return coreauth.ErrBlockUnavailable
}

func (b *adminBlockMutations) applyIdentitySnapshot(snapshot adminblocks.Snapshot) error {
	if snapshot.Kind != adminblocks.Identity {
		return coreauth.ErrInvalidBlock
	}
	rules := make([]coreauth.BlockRule, 0, len(snapshot.Rules))
	for _, stored := range snapshot.Rules {
		if stored.Kind != adminblocks.Identity {
			return coreauth.ErrInvalidBlock
		}
		kind, id, _ := strings.Cut(stored.Key, "/")
		rule := coreauth.BlockRule{BlockKey: coreauth.BlockKey{Kind: coreauth.BlockKind(kind), ID: id, Qualifier: stored.Qualifier}, Reason: stored.Reason}
		if !stored.ExpiresAt.IsZero() {
			expiry := stored.ExpiresAt
			rule.ExpiresAt = &expiry
		}
		rules = append(rules, rule)
	}
	return b.identity.ApplySnapshot(snapshot.Revision, rules)
}

func (b *adminBlockMutations) applyAddressSnapshot(snapshot adminblocks.Snapshot) error {
	if snapshot.Kind != adminblocks.Address {
		return coregeoip.ErrInvalidIPBlock
	}
	rules := make([]coregeoip.IPBlockRule, 0, len(snapshot.Rules))
	for _, stored := range snapshot.Rules {
		prefix, err := coregeoip.ParseIPBlock(stored.Key)
		if err != nil || stored.Kind != adminblocks.Address || stored.Qualifier != (scope.Qualifier{}) || prefix.String() != stored.Key {
			return coregeoip.ErrInvalidIPBlock
		}
		rule := coregeoip.IPBlockRule{IPBlock: coregeoip.IPBlock{Prefix: prefix}, Reason: stored.Reason}
		if !stored.ExpiresAt.IsZero() {
			expiry := stored.ExpiresAt
			rule.ExpiresAt = &expiry
		}
		rules = append(rules, rule)
	}
	return b.address.ApplySnapshot(snapshot.Revision, rules)
}
