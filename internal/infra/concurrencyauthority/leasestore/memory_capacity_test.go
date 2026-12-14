package leasestore

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/app"
	"github.com/aiproxer/aiproxer/internal/core/concurrencyauthority/domain"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestMemoryCapacityMatchesRawRowsAcrossUpdates(t *testing.T) {
	t.Parallel()

	state := NewMemoryState()
	stores := []*MemoryStore{
		NewMemory(MemoryConfig{StoreID: "first", State: state}),
		NewMemory(MemoryConfig{StoreID: "second", State: state}),
	}
	base := time.Now()
	observers := []time.Time{base.Add(-time.Second), base, base.Round(0), base.Add(time.Second)}
	deadlines := []time.Time{{}, base, base.Round(0), base.Add(time.Second), base.Round(0).Add(time.Second)}
	states := []domain.LeaseState{"", "unrecognized", domain.LeaseStateActive, domain.LeaseStateExpiring, domain.LeaseStateReleased, domain.LeaseStateExpired}
	dimensions := []domain.Dimensions{{}, {Principal: scope.Known("principal")}}
	rules := []string{"rule", " padded rule "}
	ids := []string{"", " ", "lease", " lease ", "\tlease", "other"}
	exclusions := [][]string{nil, {""}, {"lease"}, {"lease", "other"}, {"lease", "lease", "other"}}
	rng := rand.New(rand.NewPCG(1, 19))

	state.mu.Lock()
	defer state.mu.Unlock()

	check := func(step int) {
		t.Helper()
		for _, s := range stores {
			prefix := s.cfg.StoreID + "\x00"
			for _, rule := range rules {
				for _, dimension := range dimensions {
					dimKey := string(dimension.Key())
					for _, now := range observers {
						for _, exclude := range exclusions {
							var want int
							for key, row := range state.leases {
								if !strings.HasPrefix(key, prefix) || row.RuleID != rule || string(row.Dimensions.Key()) != dimKey {
									continue
								}
								if !slices.Contains(exclude, strings.TrimSpace(row.LeaseID)) && row.IsLive(now) {
									want++
								}
							}
							require.Equal(t, want, countLiveExcludingLocked(s, rule, dimKey, now, exclude),
								"update=%d prefix=%q rule=%q dimension=%q now=%v exclude=%v", step, prefix, rule, dimKey, now, exclude)
						}
					}
				}
			}
		}
	}

	for step := range 160 {
		s := stores[rng.IntN(len(stores))]
		row := domain.Lease{
			LeaseID:    ids[rng.IntN(len(ids))],
			RuleID:     rules[rng.IntN(len(rules))],
			Dimensions: dimensions[rng.IntN(len(dimensions))],
			ExpiresAt:  deadlines[rng.IntN(len(deadlines))],
			State:      states[rng.IntN(len(states))],
		}
		if rng.IntN(4) == 0 {
			row.SetState = domain.LeaseSetStateUncertain
		}
		s.replaceLeaseLocked(s.key(fmt.Sprintf("stored-%d", rng.IntN(24))), row)
		check(step)
	}

	for key, row := range state.leases {
		row.State = domain.LeaseStateReleased
		stores[0].replaceLeaseLocked(key, row)
	}
	check(160)

	require.Empty(t, state.capacity)
	s := stores[0]
	s.replaceLeaseLocked(s.key("edge"), domain.Lease{LeaseID: "edge", RuleID: rules[0], State: domain.LeaseStateActive})
	s.replaceLeaseLocked(s.key("ambiguous\x00tail"), domain.Lease{LeaseID: "ambiguous", RuleID: rules[0], State: domain.LeaseStateActive})
	require.True(t, state.legacy)
	require.Nil(t, state.capacity)
	check(161)
}

func TestMemoryCapacitySetReplayObservesEarlierTime(t *testing.T) {
	t.Parallel()

	s := NewMemory(MemoryConfig{StoreID: "replay"})
	now := time.Now()
	const ruleID = "rule"
	cmd := app.AcquireSetCommand{
		SetID: "original-set", RequestID: "original-request", Now: now, TTL: time.Hour, RenewBefore: time.Minute,
		Members: []app.AcquireSetMember{{
			RuleID: ruleID, Limit: 2, Mode: domain.RuleModeStrict,
			Lease: domain.Lease{LeaseID: "member", RuleID: ruleID},
		}},
	}
	original, err := s.AcquireSet(t.Context(), cmd)
	require.NoError(t, err)
	require.False(t, original.CapacityExceeded)

	due := now.Add(time.Minute).Round(0)
	row := domain.Lease{LeaseID: "unrelated", RuleID: ruleID, State: domain.LeaseStateActive, ExpiresAt: due}
	s.state.mu.Lock()
	s.replaceLeaseLocked(s.key(row.LeaseID), row)
	s.state.mu.Unlock()

	checkReplay := func(at time.Time, remaining int) {
		t.Helper()
		cmd.Now = at
		replayed, err := s.AcquireSet(t.Context(), cmd)
		require.NoError(t, err)
		require.True(t, replayed.Replayed)
		require.Equal(t, remaining, replayed.RemainingSlots)
	}
	checkReplay(due, 1)
	checkReplay(due.Add(-time.Nanosecond), 0)

	s.state.mu.Lock()
	before := s.state.leases[s.key(row.LeaseID)].State
	s.state.mu.Unlock()
	require.Equal(t, domain.LeaseStateActive, before)

	denied, err := s.Acquire(t.Context(), app.AcquireCommand{
		RuleID: ruleID, Limit: 1, Now: due, Lease: domain.Lease{LeaseID: "fresh", RuleID: ruleID},
	})
	require.NoError(t, err)
	require.True(t, denied.CapacityExceeded)

	s.state.mu.Lock()
	after := s.state.leases[s.key(row.LeaseID)].State
	s.state.mu.Unlock()
	require.Equal(t, domain.LeaseStateExpired, after)
	checkReplay(due.Add(-time.Nanosecond), 1)
}
