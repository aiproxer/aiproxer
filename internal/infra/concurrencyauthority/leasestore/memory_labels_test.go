package leasestore

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/app"
	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/domain"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestMemoryStore_LabelOwnership(t *testing.T) {
	const ttl = time.Minute
	const label = "plan"
	for _, path := range []string{
		"single-input", "single-acquire", "single-replay", "single-renew", "single-release", "single-release-replay", "single-query",
		"set-input", "set-acquire", "set-replay", "set-renew", "set-release", "set-release-replay", "set-query", "empty-input", "empty-output",
	} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			now := time.Unix(1000, 0)
			shared := NewMemoryState()
			s := NewMemory(MemoryConfig{StoreID: "local", State: shared})
			observer := NewMemory(MemoryConfig{StoreID: "local", State: shared})
			dims := func(plan string) domain.Dimensions {
				d := domain.Dimensions{Principal: scope.Known("target"), PolicyLabels: make(map[string]scope.Value)}
				if plan != "" {
					d.PolicyLabels[label] = scope.Known(plan)
				}
				return d
			}
			makeLease := func(id, rule, plan string) domain.Lease {
				return domain.NewLease(domain.NewLeaseParams{LeaseID: id, RuleID: rule, LogicalID: id, Now: now, TTL: ttl, Dimensions: dims(plan)})
			}
			query := func() domain.Lease {
				r, err := observer.Query(ctx, app.QueryCommand{LeaseID: "holder", Now: now})
				require.NoError(t, err)
				require.Len(t, r.Leases, 1)
				return r.Leases[0]
			}
			acquire := func(via *MemoryStore, lease domain.Lease) app.AcquireResult {
				r, err := via.Acquire(ctx, app.AcquireCommand{Lease: lease, RuleID: lease.RuleID, Dimensions: lease.Dimensions, Now: now, Limit: 1})
				require.NoError(t, err)
				return r
			}
			acquireSet := func(lease domain.Lease, id string, includeA bool) app.AcquireSetResult {
				member := func(l domain.Lease) app.AcquireSetMember {
					return app.AcquireSetMember{Lease: l, RuleID: l.RuleID, Dimensions: l.Dimensions, Limit: 1, Mode: domain.RuleModeStrict}
				}
				members := []app.AcquireSetMember{member(lease)}
				if includeA {
					members = append(members, member(makeLease(id+"-a", "A", "independent")))
				}
				r, err := s.AcquireSet(ctx, app.AcquireSetCommand{SetID: id, RequestID: id, Members: members, Now: now, TTL: ttl, RenewBefore: 15 * time.Second})
				require.NoError(t, err)
				return r
			}
			original := "original"
			if path == "empty-input" || path == "empty-output" {
				original = ""
			}
			input := makeLease("holder", "B", original)
			var exposed map[string]scope.Value
			var terminal, setPath bool
			switch path {
			case "set-input", "set-acquire", "set-replay", "set-renew", "set-release", "set-release-replay", "set-query":
				setPath = true
				r := acquireSet(input, "set-holder", false)
				require.False(t, r.CapacityExceeded)
				require.Len(t, r.Set.Members, 1)
				switch path {
				case "set-input":
					exposed = input.Dimensions.PolicyLabels
				case "set-acquire":
					exposed = r.Set.Members[0].Dimensions.PolicyLabels
				case "set-replay":
					r = acquireSet(makeLease("holder", "B", original), "set-holder", false)
					require.True(t, r.Replayed)
					exposed = r.Set.Members[0].Dimensions.PolicyLabels
				case "set-renew":
					r, err := s.RenewSet(ctx, app.RenewSetCommand{SetID: "set-holder", ExpectedGeneration: 1, Now: now, TTL: ttl, RenewBefore: 15 * time.Second})
					require.NoError(t, err)
					exposed = r.Set.Members[0].Dimensions.PolicyLabels
				case "set-release", "set-release-replay":
					r, err := s.ReleaseSet(ctx, app.ReleaseSetCommand{SetID: "set-holder", Now: now})
					require.NoError(t, err)
					require.True(t, r.Applied)
					if path == "set-release-replay" {
						r, err = s.ReleaseSet(ctx, app.ReleaseSetCommand{SetID: "set-holder", Now: now})
						require.NoError(t, err)
						require.False(t, r.Applied)
					}
					exposed, terminal = r.Set.Members[0].Dimensions.PolicyLabels, true
				case "set-query":
					r, err := observer.QuerySets(ctx, app.QuerySetsCommand{SetID: "set-holder", Now: now})
					require.NoError(t, err)
					require.Len(t, r.Sets, 1)
					require.Len(t, r.Sets[0].Members, 1)
					exposed = r.Sets[0].Members[0].Dimensions.PolicyLabels
				}
			default:
				r := acquire(s, input)
				require.Equal(t, "holder", r.Lease.LeaseID)
				switch path {
				case "single-input", "empty-input":
					exposed = input.Dimensions.PolicyLabels
				case "single-acquire", "empty-output":
					exposed = r.Lease.Dimensions.PolicyLabels
				case "single-replay":
					r = acquire(s, makeLease("holder", "B", original))
					require.True(t, r.Replayed)
					exposed = r.Lease.Dimensions.PolicyLabels
				case "single-renew":
					r, err := s.Renew(ctx, app.RenewCommand{LeaseID: "holder", ExpectedGeneration: 1, TTL: ttl, Now: now})
					require.NoError(t, err)
					exposed = r.Lease.Dimensions.PolicyLabels
				case "single-release", "single-release-replay":
					r, err := s.Release(ctx, app.ReleaseCommand{LeaseID: "holder", Now: now})
					require.NoError(t, err)
					if path == "single-release-replay" {
						r, err = s.Release(ctx, app.ReleaseCommand{LeaseID: "holder", Now: now})
						require.NoError(t, err)
					}
					exposed, terminal = r.Lease.Dimensions.PolicyLabels, true
				case "single-query":
					exposed = query().Dimensions.PolicyLabels
				}
			}
			require.NotNil(t, exposed, "a nonnil empty input must remain nonnil and writable")
			exposed[label] = scope.Known("moved")
			stored := query()
			if stored.Dimensions.Key() != dims(original).Key() {
				t.Errorf("label alias changed authoritative row after %s", path)
			}
			if terminal {
				require.Equal(t, domain.LeaseStateReleased, stored.State)
				return // terminal ownership check, not an occupancy claim
			}
			if setPath {
				denied := acquireSet(makeLease("probe-original-b", "B", original), "probe-original-set", true)
				if !denied.CapacityExceeded || denied.DenyingRuleID != "B" || denied.RemainingSlots != 0 {
					t.Errorf("original occupied B bucket allowed a strict set grant: denied=%t rule=%q slots=%d", denied.CapacityExceeded, denied.DenyingRuleID, denied.RemainingSlots)
				} else {
					q, err := observer.QuerySets(ctx, app.QuerySetsCommand{SetID: "probe-original-set", Now: now})
					require.NoError(t, err)
					require.Empty(t, q.Sets)
					for _, id := range []string{"probe-original-b", "probe-original-set-a"} {
						q, err := observer.Query(ctx, app.QueryCommand{LeaseID: id, Now: now})
						require.NoError(t, err)
						require.Empty(t, q.Leases)
					}
				}
			} else if r := acquire(observer, makeLease("probe-original", "B", original)); !r.CapacityExceeded {
				t.Error("original occupied bucket allowed a single grant")
			}
			moved := acquire(observer, makeLease("probe-moved", "B", "moved"))
			if stored.Dimensions.Key() == dims("moved").Key() && !moved.CapacityExceeded {
				t.Error("stale membership false grant: primary row was observed in moved bucket, but admission missed it")
			}
			if moved.CapacityExceeded {
				t.Error("isolated mutation should leave the moved bucket free")
			}
		})
	}
}
