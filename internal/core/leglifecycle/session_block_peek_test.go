package leglifecycle

import (
	"maps"
	"reflect"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestCoordinator_HasSessionBlockEntry_PreservesExpiredRowsWithoutClock(t *testing.T) {
	t.Parallel()
	now := time.Unix(100, 0)
	clockCalls := 0
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time {
		clockCalls++
		return now
	}})
	expires := now.Add(time.Minute)
	blocks := []SessionBlock{
		{ALegID: "expiring", ExpiresAt: &expires, Reason: "provided"},
		{ALegID: "permanent"},
	}
	if err := c.ApplySessionSnapshot(1, blocks); err != nil {
		t.Fatal(err)
	}
	beforeCalls := clockCalls
	for _, age := range []time.Duration{0, time.Minute, time.Minute + time.Second} {
		now = time.Unix(100, 0).Add(age)
		for range 3 {
			if !c.HasSessionBlockEntry("expiring") || !c.HasSessionBlockEntry("permanent") || c.HasSessionBlockEntry("absent") {
				t.Errorf("entry eligibility changed at age %v", age)
			}
		}
	}
	if clockCalls != beforeCalls {
		t.Errorf("entry check sampled the clock %d times", clockCalls-beforeCalls)
	}
	c.mu.Lock()
	unchanged := c.sessionRevision == 1 && len(c.sessionBlocks) == 2 &&
		reflect.DeepEqual(c.sessionBlocks[SessionBlockKey{ALegID: "expiring"}], blocks[0]) &&
		reflect.DeepEqual(c.sessionBlocks[SessionBlockKey{ALegID: "permanent"}], blocks[1])
	c.mu.Unlock()
	if !unchanged {
		t.Fatal("entry check mutated the block snapshot")
	}
	if c.SessionBlocked("expiring") || c.HasSessionBlockEntry("expiring") || !c.SessionBlocked("permanent") {
		t.Fatal("ordinary block expiry behavior changed")
	}
	var absent *Coordinator
	if absent.HasSessionBlockEntry("any") {
		t.Fatal("nil coordinator reported a block")
	}
}

func TestCoordinator_HasSessionBlockEntry_IncludesExpiredQualifiedRows(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		qualifier scope.Qualifier
		automatic bool
	}{
		{"manual-tenant", scope.Qualifier{Tenant: scope.Known("tenant")}, false},
		{"manual-department", scope.Qualifier{Tenant: scope.Known("tenant"), Department: scope.Known("department")}, false},
		{"automatic-global", scope.Qualifier{}, true},
		{"automatic-tenant", scope.Qualifier{Tenant: scope.Known("tenant")}, true},
		{"automatic-department", scope.Qualifier{Tenant: scope.Known("tenant"), Department: scope.Known("department")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			calls := 0
			c := NewCoordinator(CoordinatorConfig{Now: func() time.Time {
				calls++
				return now
			}})
			expires := now.Add(time.Second)
			block := SessionBlock{ALegID: "qualified", Qualifier: tc.qualifier, ExpiresAt: &expires}
			if tc.automatic {
				prepared, err := PrepareAutomaticSessionBlocks([]AutomaticSessionBlock{{SessionBlockKey: SessionBlockKey{ALegID: block.ALegID, Qualifier: tc.qualifier}, ExpiresAt: expires}})
				if err != nil {
					t.Fatal(err)
				}
				c.InstallAutomaticSessionBlocks(prepared)
			} else if err := c.ApplySessionSnapshot(1, []SessionBlock{block}); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			beforeRevision := c.sessionRevision
			beforeManual := maps.Clone(c.sessionBlocks)
			beforeAutomatic := maps.Clone(c.automaticSessionBlocks)
			beforeEffective := maps.Clone(c.effectiveSessionBlocks)
			c.mu.Unlock()
			beforeCalls := calls
			for _, age := range []time.Duration{0, time.Second, time.Second + time.Nanosecond} {
				now = time.Unix(100, 0).Add(age)
				for range 3 {
					if !c.HasSessionBlockEntry("qualified") || c.HasSessionBlockEntry("absent") {
						t.Fatalf("block presence was treated as cache eligibility at age %v", age)
					}
				}
			}
			if calls != beforeCalls {
				t.Fatal("qualified presence check sampled the clock")
			}
			c.mu.Lock()
			unchanged := c.sessionRevision == beforeRevision &&
				reflect.DeepEqual(c.sessionBlocks, beforeManual) &&
				reflect.DeepEqual(c.automaticSessionBlocks, beforeAutomatic) &&
				reflect.DeepEqual(c.effectiveSessionBlocks, beforeEffective)
			c.mu.Unlock()
			if !unchanged {
				t.Fatal("qualified presence check changed the snapshot")
			}
			if tc.automatic {
				c.InstallAutomaticSessionBlocks(PreparedSessionBlocks{})
				if c.HasSessionBlockEntry("qualified") {
					t.Fatal("withdrawn automatic block remained present")
				}
			}
		})
	}
}
