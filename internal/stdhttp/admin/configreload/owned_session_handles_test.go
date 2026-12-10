package configreload

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestOwnedSessions_ContainedHandlesAndOverlappingSurvivors(t *testing.T) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	owners := []scope.Qualifier{{}, {Tenant: scope.Known("a")}, {Tenant: scope.Known("a"), Department: scope.Known("d")}, {Tenant: scope.Known("b"), Department: scope.Known("d")}}
	blocks := make([]leglifecycle.SessionBlock, 0, len(owners))
	for _, owner := range owners {
		blocks = append(blocks, leglifecycle.SessionBlock{ALegID: "shared", Qualifier: owner})
	}
	if err := c.ApplySessionSnapshot(1, blocks); err != nil {
		t.Fatal(err)
	}
	for i, count := range []int{4, 2, 1, 1} {
		h := ownedHandler(t, terminationTestCoordinator{Coordinator: c}, management.Grant{Actor: "ops", Scope: owners[i]})
		w := ownedRequest(h, "GET", SessionBlocksPath, "")
		var rows []sessionRuleResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != count {
			t.Fatal("session list containment", w.Code, w.Body)
		}
		w = ownedRequest(h, "GET", SessionBlocksPath+"/shared", "")
		var row sessionRuleResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &row) != nil || row.Qualifier != owners[i] {
			t.Fatal("session exact default", w.Code, w.Body)
		}
	}
	tenant := ownedHandler(t, terminationTestCoordinator{Coordinator: c}, management.Grant{Actor: "tenant-ops", Scope: owners[1]})
	dept := ownedHandler(t, terminationTestCoordinator{Coordinator: c}, management.Grant{Actor: "dept-ops", Scope: owners[2]})
	broader := SessionBlocksPath + "/shared?rule_handle=" + forgedRuleHandle("session", "shared", "a", "")
	if w := ownedRequest(dept, "DELETE", broader, ""); w.Code != 404 || len(c.SessionBlocks()) != 4 {
		t.Fatal(w.Code, w.Body)
	}
	path := SessionBlocksPath + "/shared?rule_handle=" + forgedRuleHandle("session", "shared", "a", "d")
	if w := ownedRequest(tenant, "GET", path, ""); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if w := ownedRequest(tenant, "DELETE", path, ""); w.Code != 204 || len(c.SessionBlocks()) != 3 {
		t.Fatal(w.Code, w.Body)
	}
	if w := ownedRequest(tenant, "DELETE", SessionBlocksPath+"/shared", ""); w.Code != 204 || len(c.SessionBlocks()) != 2 {
		t.Fatal(w.Code, w.Body)
	}
	remaining := c.SessionBlocks()
	if remaining[0].Qualifier != owners[0] || remaining[1].Qualifier != owners[3] {
		t.Fatal("exact deletion erased global/foreign rules", remaining)
	}
	for _, route := range []string{SessionBlocksPath + "?rule_handle=anything", SessionBlocksPath + "/other?rule_handle=" + forgedRuleHandle("session", "shared", "a", "d")} {
		if w := ownedRequest(tenant, "GET", route, ""); w.Code != 400 {
			t.Fatal(w.Code, w.Body)
		}
	}
	if w := ownedRequest(tenant, "PUT", path, `{}`); w.Code != 400 {
		t.Fatal("unsuitable selector operation", w.Code, w.Body)
	}
}

func TestOwnedSessions_ProcessLocalMissNeverInstallsRestriction(t *testing.T) {
	grant := management.Grant{Actor: "dept-ops", Scope: scope.Qualifier{Tenant: scope.Known("a"), Department: scope.Known("d")}}
	for _, tc := range []struct {
		name  string
		facts *leglifecycle.LiveFacts
	}{
		{"absent", nil},
		{"foreign", &leglifecycle.LiveFacts{Tenant: "b", TenantKnown: true, Department: "d", DepartmentKnown: true}},
		{"unknown", &leglifecycle.LiveFacts{Tenant: "a", Department: "d"}},
		{"sibling-department", &leglifecycle.LiveFacts{Tenant: "a", TenantKnown: true, Department: "other", DepartmentKnown: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
			var existing *leglifecycle.ALeg
			if tc.facts != nil {
				existing = c.StartObservedALeg("shared", false, *tc.facts)
				if existing == nil {
					t.Fatal("initial registration refused")
				}
				defer existing.End()
			}
			h := ownedHandler(t, terminationTestCoordinator{Coordinator: c}, grant)
			w := ownedRequest(h, "POST", "/calls/shared/terminate", `{"block_session":true,"ttl":"1h"}`)
			if w.Code != 404 {
				t.Fatalf("unowned target: %d %s", w.Code, w.Body)
			}
			var result leglifecycle.TerminationResult
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.Scopes != 0 || len(result.ALegIDs) != 0 || len(result.BLegIDs) != 0 || result.Partial {
				t.Fatalf("miss disclosed accepted work: %+v", result)
			}
			if len(c.SessionBlocks()) != 0 || (existing != nil && existing.Err() != nil) {
				t.Fatal("unowned target installed a restriction or canceled work")
			}
			own := c.StartObservedALeg("shared", false, leglifecycle.LiveFacts{Tenant: "a", TenantKnown: true, Department: "d", DepartmentKnown: true})
			if own == nil {
				t.Fatal("unowned target blocked future authorized registration")
			}
			defer own.End()
		})
	}
}

func FuzzRuleHandle_BoundedCanonicalFullKey(f *testing.F) {
	for _, seed := range []string{"!", "", forgedRuleHandle("principal", "alice", "a", "d"), forgedRuleHandle("session", "shared", "a", "")} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		selected, ok := decodeRuleHandle(raw)
		if ok && (len(raw) > maxRuleHandle || !selected.valid() || selected.encode() != raw) {
			t.Fatal("accepted noncanonical/incomplete handle")
		}
	})
}
