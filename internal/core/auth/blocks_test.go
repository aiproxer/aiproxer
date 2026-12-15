package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func TestBlockKey_MatchesOnlyOwnDimension(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		key        BlockKey
		principal  string
		credential string
		tenant     string
		department string
		want       bool
	}{
		{name: "principal matches principal", key: BlockKey{Kind: PrincipalBlock, ID: "alice"}, principal: "alice", credential: "x", tenant: "x", department: "x", want: true},
		{name: "principal id in other dimensions does not match", key: BlockKey{Kind: PrincipalBlock, ID: "alice"}, principal: "bob", credential: "alice", tenant: "alice", department: "alice"},
		{name: "credential matches credential", key: BlockKey{Kind: CredentialBlock, ID: "cred-1"}, principal: "x", credential: "cred-1", tenant: "x", department: "x", want: true},
		{name: "credential id as principal does not match", key: BlockKey{Kind: CredentialBlock, ID: "cred-1"}, principal: "cred-1", credential: "bob", tenant: "cred-1", department: "cred-1"},
		{name: "tenant matches tenant", key: BlockKey{Kind: TenantBlock, ID: "t1"}, principal: "x", credential: "x", tenant: "t1", department: "x", want: true},
		{name: "tenant id as department does not match", key: BlockKey{Kind: TenantBlock, ID: "t1"}, principal: "t1", credential: "t1", tenant: "other", department: "t1"},
		{name: "department matches department", key: BlockKey{Kind: DepartmentBlock, ID: "d1"}, principal: "x", credential: "x", tenant: "x", department: "d1", want: true},
		{name: "department id as tenant does not match", key: BlockKey{Kind: DepartmentBlock, ID: "d1"}, principal: "d1", credential: "d1", tenant: "d1", department: "other"},
		{name: "qualified key never matches", key: BlockKey{Kind: TenantBlock, ID: "t1", Qualifier: scope.Qualifier{Tenant: scope.Known("t1")}}, principal: "x", credential: "x", tenant: "t1", department: "x"},
		{name: "empty id never matches", key: BlockKey{Kind: PrincipalBlock}, principal: "", credential: "", tenant: "", department: ""},
		{name: "unknown kind never matches", key: BlockKey{Kind: BlockKind("bogus"), ID: "alice"}, principal: "alice", credential: "alice", tenant: "alice", department: "alice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.key.Matches(tc.principal, tc.credential, tc.tenant, tc.department); got != tc.want {
				t.Fatalf("Matches(%q,%q,%q,%q)=%v want %v", tc.principal, tc.credential, tc.tenant, tc.department, got, tc.want)
			}
		})
	}
}

func TestBlockKey_ValidLengthBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		id   string
		want bool
	}{
		{name: "256 bytes valid", id: strings.Repeat("a", 256), want: true},
		{name: "257 bytes invalid", id: strings.Repeat("a", 257)},
		{name: "single char valid", id: "a", want: true},
		{name: "empty invalid", id: ""},
		{name: "slash invalid", id: "a/b"},
		{name: "backslash invalid", id: `a\b`},
		{name: "padded invalid", id: " alice "},
		{name: "control char invalid", id: "a\tb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key := BlockKey{Kind: PrincipalBlock, ID: tc.id}
			if got := key.Valid(); got != tc.want {
				t.Fatalf("Valid() for id len=%d =%v want %v", len(tc.id), got, tc.want)
			}
		})
	}
	if (BlockKey{Kind: BlockKind("bogus"), ID: "alice"}).Valid() {
		t.Fatal("unknown block kind must be invalid")
	}
}

func TestBlockSet_VersionedReplacementKeepsAbsoluteExpiryAndIsolation(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	set := NewBlockSet(func() time.Time { return now }, nil)
	key := BlockKey{Kind: CredentialBlock, ID: "alice", Qualifier: scope.Qualifier{Tenant: scope.Known("tenant-a"), Department: scope.Known("shared")}}
	rule, err := NewBlockRule(key, "provided", time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	if rule.ExpiresAt == nil || !rule.ExpiresAt.Equal(time.Date(2026, 12, 3, 10, 1, 0, 0, time.UTC)) || len(set.List()) != 0 {
		t.Fatalf("builder mutated owner or wrong deadline: %+v", rule)
	}
	if err := set.ApplySnapshot(2, []BlockRule{rule}); err != nil {
		t.Fatal(err)
	}
	*rule.ExpiresAt = now
	view := scope.PrincipalScopeView{PrincipalID: scope.Known("bob"), CredentialID: scope.Known("alice"), TenantID: key.Qualifier.Tenant, DepartmentID: key.Qualifier.Department}
	ctx := WithBlockAdmission(context.Background(), set, view)
	if !BlockedAdmission(ctx) || set.Refused(scope.PrincipalScopeView{PrincipalID: scope.Known("alice"), CredentialID: scope.Known("sibling")}) {
		t.Fatal("snapshot aliased deadline or crossed key namespaces")
	}
	for _, revision := range []int64{1, 2} {
		if err := set.ApplySnapshot(revision, nil); err != nil {
			t.Fatal(err)
		}
		if !BlockedAdmission(ctx) {
			t.Fatalf("stale %d erased newer block", revision)
		}
	}
	now = now.Add(time.Minute)
	if BlockedAdmission(ctx) || len(set.List()) != 0 {
		t.Fatal("absolute expiry was extended")
	}
	expired := now.Add(-time.Second)
	if err := set.ApplySnapshot(3, []BlockRule{{BlockKey: key, ExpiresAt: &expired}}); err != nil {
		t.Fatal(err)
	}
	if len(set.List()) != 0 {
		t.Fatal("expired observation resurrected rule")
	}
	if err := set.ApplySnapshot(4, []BlockRule{{BlockKey: BlockKey{Kind: PrincipalBlock, ID: "alice"}}}); err != nil {
		t.Fatal(err)
	}
	if !set.Refused(scope.PrincipalScopeView{PrincipalID: scope.Known("alice")}) || BlockedAdmission(ctx) {
		t.Fatal("replacement merged old credential namespace")
	}
	if err := set.ApplySnapshot(5, nil); err != nil {
		t.Fatal(err)
	}
	if len(set.List()) != 0 {
		t.Fatal("empty snapshot did not replace whole set")
	}
}

func TestBlockSet_SnapshotCombinedBoundAndValidationAreAtomic(t *testing.T) {
	set := NewBlockSet(nil, nil)
	rules := make([]BlockRule, MaxBlockRules)
	for i := range rules {
		kind := []BlockKind{PrincipalBlock, CredentialBlock, "tenant", "department"}[i%4]
		rules[i] = BlockRule{BlockKey: BlockKey{Kind: kind, ID: fmt.Sprint(i)}}
	}
	if err := set.ApplySnapshot(1, rules); err != nil {
		t.Fatal(err)
	}
	rules = append(rules, BlockRule{BlockKey: BlockKey{Kind: CredentialBlock, ID: "extra"}})
	if err := set.ApplySnapshot(2, rules); !errors.Is(err, ErrBlockCapacity) || len(set.List()) != MaxBlockRules {
		t.Fatalf("capacity/atomicity: %v", err)
	}
	if err := set.ApplySnapshot(2, []BlockRule{{BlockKey: BlockKey{Kind: PrincipalBlock, ID: "bad/key"}}}); !errors.Is(err, ErrInvalidBlock) || len(set.List()) != MaxBlockRules {
		t.Fatalf("invalid/atomicity: %v", err)
	}
	if err := set.ApplySnapshot(2, nil); err != nil || len(set.List()) != 0 {
		t.Fatalf("failed apply consumed revision: %v", err)
	}
	for _, tc := range []struct {
		key    BlockKey
		reason string
		ttl    time.Duration
	}{
		{BlockKey{Kind: PrincipalBlock, ID: "bad/key"}, "", 0},
		{BlockKey{Kind: CredentialBlock, ID: "good"}, "bad\nreason", 0},
		{BlockKey{Kind: PrincipalBlock, ID: "good"}, "", -time.Second},
		{BlockKey{Kind: PrincipalBlock, ID: "good"}, "", MaxBlockTTL + time.Second},
	} {
		if _, err := NewBlockRule(tc.key, tc.reason, tc.ttl, time.Now()); !errors.Is(err, ErrInvalidBlock) {
			t.Fatalf("invalid rule accepted: %v", err)
		}
	}
}

func TestBlockSet_OrganizationalNamespacesAndAbsoluteSnapshotExpiry(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	set := NewBlockSet(func() time.Time { return now }, nil)
	views := []scope.PrincipalScopeView{
		{PrincipalID: scope.Known("shared")},
		{CredentialID: scope.Known("shared")},
		{TenantID: scope.Known("shared")},
		{DepartmentID: scope.Known("shared"), TenantID: scope.Known("other-tenant")},
	}
	kinds := []BlockKind{PrincipalBlock, CredentialBlock, "tenant", "department"}
	for i, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			key := BlockKey{Kind: kind, ID: "shared"}
			rule, err := set.Put(key, "provided", time.Minute)
			if err != nil {
				t.Fatalf("install %s: %v", kind, err)
			}
			for j, view := range views {
				if set.Refused(view) != (i == j) {
					t.Fatalf("%s crossed dimension %d", kind, j)
				}
			}
			if set.Refused(scope.PrincipalScopeView{SafeClaims: map[string]string{"tenant": "shared", "department": "shared"}}) {
				t.Fatal("unknown dimensions inferred from unmapped claims")
			}
			if !set.Delete(key) || len(set.List()) != 0 {
				t.Fatal("kind-qualified delete failed")
			}
			if err := set.ApplySnapshot(int64(i*2+1), []BlockRule{rule}); err != nil {
				t.Fatal(err)
			}
			if err := set.ApplySnapshot(int64(i*2+1), nil); err != nil || !set.Refused(views[i]) {
				t.Fatal("stale snapshot erased block")
			}
			now = now.Add(time.Minute)
			if set.Refused(views[i]) || len(set.List()) != 0 {
				t.Fatal("snapshot extended absolute expiry")
			}
		})
	}
	for _, kind := range kinds {
		if _, err := set.Put(BlockKey{Kind: kind, ID: "shared"}, "", 0); err != nil {
			t.Fatal(err)
		}
	}
	if !set.Delete(BlockKey{Kind: "tenant", ID: "shared"}) || len(set.List()) != 3 || set.Refused(views[2]) || !set.Refused(views[0]) || !set.Refused(views[1]) || !set.Refused(views[3]) {
		t.Fatal("deleting tenant affected another same-ID namespace")
	}
}

func TestBlockSet_IdentityExpiryAndNamespace(t *testing.T) {
	now := time.Now()
	s := NewBlockSet(func() time.Time { return now }, nil)
	cred := BlockKey{Kind: CredentialBlock, ID: "alice"}
	principal := BlockKey{Kind: PrincipalBlock, ID: "alice"}
	alice := scope.PrincipalScopeView{PrincipalID: scope.Known("alice"), CredentialID: scope.Known("alice")}
	sibling := scope.PrincipalScopeView{PrincipalID: scope.Known("alice"), CredentialID: scope.Known("second")}
	other := scope.PrincipalScopeView{PrincipalID: scope.Known("bob"), CredentialID: scope.Known("third")}
	if _, err := s.Put(cred, "", time.Minute); err != nil {
		t.Fatal(err)
	}
	if !s.Refused(alice) || s.Refused(sibling) || s.Refused(other) {
		t.Fatal("credential isolation failed")
	}
	if _, err := s.Put(principal, "", 0); err != nil {
		t.Fatal(err)
	}
	if !s.Refused(sibling) || s.Refused(other) || len(s.List()) != 2 {
		t.Fatal("principal scope or namespace wrong")
	}
	if !s.Delete(principal) || s.Refused(sibling) || !s.Refused(alice) {
		t.Fatal("delete removed wrong namespace")
	}
	now = now.Add(time.Minute)
	if s.Refused(alice) || len(s.List()) != 0 {
		t.Fatal("expired rule remained active")
	}
}

func TestBlockSet_CapacityPrunesOnlyExpired(t *testing.T) {
	now := time.Now()
	s := NewBlockSet(func() time.Time { return now }, nil)
	for i := range MaxBlockRules {
		ttl := time.Duration(0)
		if i == 0 {
			ttl = time.Second
		}
		if _, err := s.Put(BlockKey{Kind: []BlockKind{PrincipalBlock, CredentialBlock, "tenant", "department"}[i%4], ID: fmt.Sprint(i)}, "", ttl); err != nil {
			t.Fatal(err)
		}
	}
	qualified := BlockKey{Kind: CredentialBlock, ID: "1", Qualifier: scope.Qualifier{Tenant: scope.Known("tenant-a")}}
	if _, err := s.Put(qualified, "", 0); !errors.Is(err, ErrBlockCapacity) {
		t.Fatalf("same target under a new owner bypassed full capacity: %v", err)
	}
	if _, err := s.Put(BlockKey{Kind: CredentialBlock, ID: "1"}, "replacement", 0); err != nil {
		t.Fatal(err)
	}
	key := BlockKey{Kind: PrincipalBlock, ID: "extra"}
	if _, err := s.Put(key, "", 0); !errors.Is(err, ErrBlockCapacity) {
		t.Fatalf("capacity: %v", err)
	}
	now = now.Add(time.Second)
	if _, err := s.Put(key, "", 0); err != nil {
		t.Fatal(err)
	}
	if len(s.List()) != MaxBlockRules {
		t.Fatal("unexpected eviction")
	}
}

func TestBlockSet_SnapshotsDoNotAliasStoreAndNilSetIsOpen(t *testing.T) {
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	s := NewBlockSet(func() time.Time { return now }, nil)
	view := scope.PrincipalScopeView{PrincipalID: scope.Known("alice")}
	rule, err := s.Put(BlockKey{Kind: PrincipalBlock, ID: "alice"}, "provided", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rule.ExpiresAt == nil {
		t.Fatal("missing expiry on install result")
	}
	*rule.ExpiresAt = now
	if !s.Refused(view) {
		t.Fatal("install result aliases stored expiry")
	}
	rules := s.List()
	if len(rules) != 1 || rules[0].ExpiresAt == nil || rules[0].Reason != "provided" {
		t.Fatalf("list: %+v", rules)
	}
	*rules[0].ExpiresAt = now
	if !s.Refused(view) {
		t.Fatal("list snapshot aliases stored expiry")
	}
	var absent *BlockSet
	if absent.Refused(view) {
		t.Fatal("nil set refused")
	}
	if s.Refused(scope.PrincipalScopeView{PrincipalID: scope.Known("")}) {
		t.Fatal("known-empty identity matched a rule")
	}
}

func TestBlockSet_QualifiedAdmissionPreservesOwnersAndNamespaces(t *testing.T) {
	a := scope.Qualifier{Tenant: scope.Known("tenant-a")}
	b := scope.Qualifier{Tenant: scope.Known("tenant-b")}
	ad := scope.Qualifier{Tenant: a.Tenant, Department: scope.Known("shared")}
	for _, kind := range []BlockKind{PrincipalBlock, CredentialBlock, TenantBlock, DepartmentBlock} {
		t.Run(string(kind), func(t *testing.T) {
			set := NewBlockSet(nil, nil)
			key := BlockKey{Kind: kind, ID: "shared", Qualifier: ad}
			if _, err := set.Put(key, "", 0); err != nil {
				t.Fatal(err)
			}
			view := scope.PrincipalScopeView{TenantID: a.Tenant, DepartmentID: ad.Department}
			switch kind {
			case PrincipalBlock:
				view.PrincipalID = scope.Known("shared")
			case CredentialBlock:
				view.CredentialID = scope.Known("shared")
			case TenantBlock:
				key.ID = "tenant-a"
				set.Delete(BlockKey{Kind: kind, ID: "shared", Qualifier: ad})
				if _, err := set.Put(key, "", 0); err != nil {
					t.Fatal(err)
				}
			}
			ctx := WithBlockAdmission(t.Context(), set, view)
			if !BlockedAdmission(ctx) {
				t.Fatal("qualified own admission was not refused")
			}
			for _, tenant := range []scope.Value{b.Tenant, scope.Unknown(), scope.Known(""), {Value: "tenant-a"}} {
				foreign := view
				foreign.TenantID = tenant
				if set.Refused(foreign) {
					t.Fatalf("qualified rule crossed tenant knownness: %+v", tenant)
				}
			}
			for _, dept := range []scope.Value{scope.Known("other"), scope.Unknown(), scope.Known("")} {
				foreign := view
				foreign.DepartmentID = dept
				if set.Refused(foreign) {
					t.Fatalf("qualified rule crossed department: %+v", dept)
				}
			}
			if key.Matches(view.PrincipalID.Value, view.CredentialID.Value, view.TenantID.Value, view.DepartmentID.Value) {
				t.Fatal("legacy string matcher accepted qualification without trusted presence")
			}
			for _, q := range []scope.Qualifier{{}, a, b} {
				other := key
				other.Qualifier = q
				if _, err := set.Put(other, "", 0); err != nil {
					t.Fatal(err)
				}
			}
			if len(set.List()) != 4 || !set.Delete(key) || len(set.List()) != 3 || set.Delete(key) {
				t.Fatal("overlapping owner keys were overwritten or deleted together")
			}
			global := key
			global.Qualifier = scope.Qualifier{}
			set.Delete(global)
			if !BlockedAdmission(ctx) {
				t.Fatal("deleting department/global rules removed the tenant-wide rule")
			}
			own := key
			own.Qualifier = a
			set.Delete(own)
			if BlockedAdmission(ctx) {
				t.Fatal("foreign tenant rule refused own admission")
			}
		})
	}
}

func TestBlockSet_QualificationNeverInfersOwnershipFromTargetNamespace(t *testing.T) {
	q := scope.Qualifier{Tenant: scope.Known("tenant-a")}
	for _, tc := range []struct {
		kind BlockKind
		view scope.PrincipalScopeView
		want bool
	}{
		{PrincipalBlock, scope.PrincipalScopeView{PrincipalID: scope.Known("tenant-b"), TenantID: q.Tenant}, true},
		{CredentialBlock, scope.PrincipalScopeView{PrincipalID: scope.Known("tenant-b"), TenantID: q.Tenant}, false},
		{TenantBlock, scope.PrincipalScopeView{PrincipalID: scope.Known("tenant-b"), TenantID: q.Tenant}, false},
		{DepartmentBlock, scope.PrincipalScopeView{TenantID: q.Tenant, DepartmentID: scope.Known("tenant-b")}, true},
	} {
		set := NewBlockSet(nil, nil)
		if _, err := set.Put(BlockKey{Kind: tc.kind, ID: "tenant-b", Qualifier: q}, "", 0); err != nil {
			t.Fatal(err)
		}
		if got := set.Refused(tc.view); got != tc.want {
			t.Fatalf("kind=%s refused=%v want=%v", tc.kind, got, tc.want)
		}
	}
}

func TestBlockKey_InvalidQualificationNeverBecomesGlobalAndLegacyJSONStaysUnchanged(t *testing.T) {
	key := BlockKey{Kind: PrincipalBlock, ID: "shared"}
	encoded, err := json.Marshal(BlockRule{BlockKey: key})
	if err != nil || string(encoded) != `{"kind":"principal","id":"shared"}` {
		t.Fatalf("legacy JSON changed: %s %v", encoded, err)
	}
	for _, q := range []scope.Qualifier{
		{Tenant: scope.Known("")},
		{Department: scope.Known("d")},
		{Tenant: scope.Value{Value: "tenant-a"}},
		{Tenant: scope.Known("tenant-a"), Department: scope.Known("")},
	} {
		key.Qualifier = q
		set := NewBlockSet(nil, nil)
		if _, err := set.Put(key, "", 0); !errors.Is(err, ErrInvalidBlock) {
			t.Fatalf("invalid qualification accepted: %+v %v", q, err)
		}
		if err := set.ApplySnapshot(1, []BlockRule{{BlockKey: key}}); !errors.Is(err, ErrInvalidBlock) {
			t.Fatalf("invalid snapshot qualification accepted: %+v %v", q, err)
		}
	}
}

func TestBlockSet_RefusalSamplerEmitsAtMostOncePerSecond(t *testing.T) {
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	emitted := 0
	s := NewBlockSet(func() time.Time { return now }, func() { emitted++ })
	if _, err := s.Put(BlockKey{Kind: PrincipalBlock, ID: "alice"}, "", 0); err != nil {
		t.Fatal(err)
	}
	blocked := scope.PrincipalScopeView{PrincipalID: scope.Known("alice")}
	if !s.Refused(blocked) || emitted != 1 {
		t.Fatalf("first refusal emitted=%d", emitted)
	}
	if !s.Refused(blocked) || emitted != 1 {
		t.Fatalf("refusal inside the window emitted=%d", emitted)
	}
	now = now.Add(time.Second)
	if !s.Refused(blocked) || emitted != 2 {
		t.Fatalf("refusal after the window emitted=%d", emitted)
	}
	if s.Refused(scope.PrincipalScopeView{PrincipalID: scope.Known("bob")}) || emitted != 2 {
		t.Fatalf("unblocked admission emitted=%d", emitted)
	}
}
