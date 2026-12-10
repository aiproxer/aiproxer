package leglifecycle

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestQualifiedSessionKeys_ExactRemovalExpiryAndSharedCapacity(t *testing.T) {
	now := time.Unix(500, 0)
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
	owners := []scope.Qualifier{{}, {Tenant: scope.Known("a")}, {Tenant: scope.Known("b")}, {Tenant: scope.Known("a"), Department: scope.Known("dept")}}
	var blocks []SessionBlock
	for _, q := range owners {
		expiry := now.Add(time.Minute)
		blocks = append(blocks, SessionBlock{ALegID: "shared", Qualifier: q, ExpiresAt: &expiry})
	}
	if err := c.ApplySessionSnapshot(1, blocks); err != nil {
		t.Fatal(err)
	}
	if len(c.SessionBlocks()) != 4 || !c.SessionBlocked("shared") || !c.RemoveSessionBlock("shared") || c.SessionBlocked("shared") {
		t.Fatal("global key not distinct")
	}
	if !c.RemoveSessionBlockQualified(SessionBlockKey{ALegID: "shared", Qualifier: owners[1]}) || c.RemoveSessionBlockQualified(SessionBlockKey{ALegID: "shared", Qualifier: owners[1]}) || len(c.SessionBlocks()) != 2 {
		t.Fatal("remove touched overlapping owners")
	}
	if c.SessionBlockedFor("shared", scope.PrincipalScopeView{TenantID: scope.Known("a"), DepartmentID: scope.Known("other")}) || !c.SessionBlockedFor("shared", scope.PrincipalScopeView{TenantID: scope.Known("a"), DepartmentID: scope.Known("dept")}) {
		t.Fatal("department effect broadened or lost")
	}
	for _, q := range []scope.Qualifier{{Tenant: scope.Known("")}, {Tenant: scope.Value{Value: "hidden"}}, {Department: scope.Known("dept")}} {
		if err := c.ApplySessionSnapshot(2, []SessionBlock{{ALegID: "shared", Qualifier: q}}); !errors.Is(err, ErrSessionBlockUnavailable) || len(c.SessionBlocks()) != 2 {
			t.Fatal("invalid snapshot changed authority", err)
		}
	}
	if err := c.ApplySessionSnapshot(1, nil); err != nil || len(c.SessionBlocks()) != 2 {
		t.Fatal("stale snapshot erased owners")
	}
	now = now.Add(time.Minute)
	if len(c.SessionBlocks()) != 0 {
		t.Fatal("absolute deadline renewed")
	}
	for i := range maxSessionBlocks {
		key := SessionBlockKey{ALegID: "shared", Qualifier: scope.Qualifier{Tenant: scope.Known(fmt.Sprintf("tenant-%d", i))}}
		c.mu.Lock()
		err := c.putQualifiedSessionBlockLocked(key, "", 0)
		c.mu.Unlock()
		if err != nil {
			t.Fatal(i, err)
		}
	}
	c.mu.Lock()
	err := c.putSessionBlockLocked("shared", "", 0)
	c.mu.Unlock()
	if !errors.Is(err, ErrSessionBlockCapacity) {
		t.Fatal("capacity reset by owner", err)
	}
	if !c.RemoveSessionBlockQualified(SessionBlockKey{ALegID: "shared", Qualifier: scope.Qualifier{Tenant: scope.Known("tenant-0")}}) {
		t.Fatal("full-key remove missing")
	}
	c.mu.Lock()
	err = c.putSessionBlockLocked("shared", "", 0)
	c.mu.Unlock()
	if err != nil || len(c.SessionBlocks()) != maxSessionBlocks {
		t.Fatal("capacity not freed", err)
	}
}

func TestQualifiedSessionWithdrawal_LocalKeepsForeignSharedLifecycle(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	q := scope.Qualifier{Tenant: scope.Known("a"), Department: scope.Known("dept")}
	first := c.StartObservedALeg("shared", false, LiveFacts{Tenant: "a", TenantKnown: true, Department: "dept", DepartmentKnown: true, Credential: "one"})
	foreign := c.StartObservedALeg("shared", false, LiveFacts{Tenant: "b", TenantKnown: true, Department: "dept", DepartmentKnown: true, Credential: "two"})
	defer first.End()
	defer foreign.End()
	foreignCtx, permit, err := foreign.BeginBLegLaunch(t.Context(), "foreign")
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Abort()
	result, err := c.TerminateSessionQualified(t.Context(), SessionBlockKey{ALegID: "shared", Qualifier: q}, "secret", time.Minute)
	if err != nil || result.Scopes != 1 || !errors.Is(first.Err(), ErrOperatorTerminated) || foreign.Err() != nil || foreignCtx.Err() != nil {
		t.Fatalf("qualified withdrawal escaped execution: %+v %v", result, err)
	}
	if c.SessionBlocked("shared") || len(c.SessionBlocks()) != 1 || c.SessionBlocks()[0].Qualifier != q || c.SessionBlocks()[0].Reason != "provided" {
		t.Fatal("retention lost ownership")
	}
	_, err = c.TerminateSessionQualified(t.Context(), SessionBlockKey{ALegID: "shared", Qualifier: scope.Qualifier{Tenant: scope.Known("")}}, "", 0)
	if err == nil || foreign.Err() != nil {
		t.Fatal("invalid qualifier widened authority")
	}
}

func TestQualifiedSessionSnapshot_RegistrationUsesOriginalKnownFacts(t *testing.T) {
	now := time.Unix(500, 0)
	q := scope.Qualifier{Tenant: scope.Known("tenant-a"), Department: scope.Known("dept")}
	for _, local := range []bool{false, true} {
		c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
		if err := c.ApplySessionSnapshot(1, []SessionBlock{{ALegID: "shared", Qualifier: q}}); err != nil {
			t.Fatal(err)
		}
		if c.SessionBlocked("shared") {
			t.Fatal("qualified snapshot became global bare-ID restriction")
		}
		for _, tc := range []struct {
			facts  LiveFacts
			denied bool
		}{
			{LiveFacts{Tenant: "tenant-a", TenantKnown: true, Department: "dept", DepartmentKnown: true}, true},
			{LiveFacts{Tenant: "tenant-b", TenantKnown: true, Department: "dept", DepartmentKnown: true}, false},
			{LiveFacts{Tenant: "tenant-a", TenantKnown: true, Department: "sibling", DepartmentKnown: true}, false},
			{LiveFacts{Tenant: "tenant-a", Department: "dept"}, false},
			{LiveFacts{Tenant: "tenant-a", TenantKnown: true, Department: "dept"}, false},
			{LiveFacts{TenantKnown: true, DepartmentKnown: true}, false},
		} {
			if local {
				o := c.ObserveLocalCall("shared", tc.facts)
				if (o == nil) != tc.denied {
					t.Fatalf("local facts %+v: denied=%v", tc.facts, o == nil)
				}
				if o != nil {
					o.End()
				}
			} else {
				a := c.StartObservedALeg("shared", true, tc.facts)
				if (a == nil) != tc.denied {
					t.Fatalf("scoped facts %+v: denied=%v", tc.facts, a == nil)
				}
				if a != nil {
					a.End()
				}
			}
		}
	}
}
