package auth

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func prepareIdentityBlocks(t *testing.T, rules ...AutomaticBlock) PreparedBlocks {
	t.Helper()
	prepared, err := PrepareAutomaticBlocks(rules)
	if err != nil {
		t.Fatal(err)
	}
	return prepared
}

func TestBlockSet_AutomaticManualAndSnapshotIndependence(t *testing.T) {
	for _, manualFirst := range []bool{true, false} {
		t.Run(fmt.Sprint("manual-first=", manualFirst), func(t *testing.T) {
			now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			set := NewBlockSet(func() time.Time { return now }, nil)
			key := BlockKey{Kind: CredentialBlock, ID: "key", Qualifier: scope.Qualifier{Tenant: scope.Known("tenant")}}
			view := scope.PrincipalScopeView{CredentialID: scope.Known("key"), TenantID: scope.Known("tenant")}
			ctx := WithBlockAdmission(context.Background(), set, view)
			prepared := prepareIdentityBlocks(t, AutomaticBlock{key, now.Add(2 * time.Minute)})
			put := func() {
				t.Helper()
				if _, err := set.Put(key, "manual", time.Minute); err != nil {
					t.Fatal(err)
				}
			}
			if manualFirst {
				put()
			}
			set.InstallAutomatic(prepared)
			if !manualFirst {
				put()
			}
			if !BlockedAdmission(ctx) || len(set.List()) != 1 || set.List()[0].Reason != "manual" {
				t.Fatal("combined admission or manual list changed")
			}
			if !set.Delete(key) || set.Delete(key) || len(set.List()) != 0 || !BlockedAdmission(ctx) {
				t.Fatal("manual deletion removed automatic contribution")
			}
			for _, revision := range []int64{2, 1, 2, 3} {
				if err := set.ApplySnapshot(revision, nil); err != nil {
					t.Fatal(err)
				}
				if !BlockedAdmission(ctx) {
					t.Fatal("manual snapshot erased automatic contribution")
				}
			}
			put()
			set.InstallAutomatic(PreparedBlocks{})
			if !BlockedAdmission(ctx) || len(set.List()) != 1 {
				t.Fatal("automatic removal erased manual contribution")
			}
			set.InstallAutomatic(prepared)
			now = now.Add(time.Minute)
			if len(set.List()) != 0 || !BlockedAdmission(ctx) {
				t.Fatal("manual expiry/pruning removed automatic contribution")
			}
			now = now.Add(time.Minute)
			if BlockedAdmission(ctx) {
				t.Fatal("automatic deadline was renewed")
			}
			set.InstallAutomatic(prepared)
			if BlockedAdmission(ctx) {
				t.Fatal("reinstall renewed an expired absolute deadline")
			}
		})
	}
}

func TestBlockSet_AutomaticLatestDeadlineAndCurrentManualState(t *testing.T) {
	for _, manualTTL := range []time.Duration{0, time.Minute, 3 * time.Minute} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprint(manualTTL, "/reverse=", reverse), func(t *testing.T) {
				now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
				start := now
				key := BlockKey{Kind: PrincipalBlock, ID: "alice"}
				view := scope.PrincipalScopeView{PrincipalID: scope.Known("alice")}
				rules := []AutomaticBlock{{key, now.Add(time.Minute)}, {key, now.Add(2 * time.Minute)}}
				if reverse {
					rules[0], rules[1] = rules[1], rules[0]
				}
				prepared := prepareIdentityBlocks(t, rules...)
				set := NewBlockSet(func() time.Time { return now }, nil)
				manual, err := NewBlockRule(key, "durable", manualTTL, now)
				if err != nil {
					t.Fatal(err)
				}
				if reverse {
					set.InstallAutomatic(prepared)
					if _, err := set.Put(key, "durable", manualTTL); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := set.ApplySnapshot(1, []BlockRule{manual}); err != nil {
						t.Fatal(err)
					}
					set.InstallAutomatic(prepared)
				}
				now = start.Add(time.Minute)
				if !set.Refused(view) {
					t.Fatal("shorter duplicate or manual deadline weakened automatic lane")
				}
				now = start.Add(2 * time.Minute)
				if got, want := set.Refused(view), manualTTL != time.Minute; got != want {
					t.Fatalf("automatic exact deadline: refused=%v want=%v", got, want)
				}
				set.InstallAutomatic(PreparedBlocks{})
				if got, want := set.Refused(view), manualTTL != time.Minute; got != want {
					t.Fatalf("clearing automatic changed surviving manual: %v", got)
				}
				now = start.Add(3 * time.Minute)
				if got, want := set.Refused(view), manualTTL == 0; got != want {
					t.Fatalf("manual exact deadline: refused=%v want=%v", got, want)
				}
			})
		}
	}
}

func TestBlockSet_AutomaticPreparationCapacityAndOwnership(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	deadline := now.Add(time.Minute)
	set := NewBlockSet(func() time.Time { return now }, nil)
	manual := make([]BlockRule, MaxBlockRules)
	for i := range manual {
		manual[i] = BlockRule{BlockKey: BlockKey{Kind: PrincipalBlock, ID: fmt.Sprint("manual-", i)}}
	}
	if err := set.ApplySnapshot(1, manual); err != nil {
		t.Fatal(err)
	}
	// Repeated IDs in different namespaces/qualifiers are distinct full keys.
	automatic := make([]AutomaticBlock, MaxAutomaticBlocks)
	for i := range automatic {
		automatic[i] = AutomaticBlock{BlockKey{Kind: []BlockKind{PrincipalBlock, CredentialBlock, TenantBlock, DepartmentBlock}[i%4], ID: "shared", Qualifier: scope.Qualifier{Tenant: scope.Known(fmt.Sprint("tenant-", i/4))}}, deadline}
	}
	prepared := prepareIdentityBlocks(t, automatic...)
	set.InstallAutomatic(prepared)
	view := scope.PrincipalScopeView{CredentialID: scope.Known("shared"), TenantID: scope.Known("tenant-0")}
	if !set.Refused(view) || len(set.List()) != MaxBlockRules {
		t.Fatal("automatic capacity consumed manual budget or did not install")
	}
	if _, err := set.Put(BlockKey{Kind: PrincipalBlock, ID: "extra"}, "", 0); !errors.Is(err, ErrBlockCapacity) {
		t.Fatalf("manual capacity changed: %v", err)
	}
	extra := AutomaticBlock{BlockKey{Kind: CredentialBlock, ID: "extra"}, deadline}
	for _, tc := range []struct {
		name string
		rule AutomaticBlock
		want error
	}{
		{"capacity", extra, ErrBlockCapacity},
		{"invalid-key", AutomaticBlock{BlockKey{Kind: "source", ID: "x"}, deadline}, ErrInvalidBlock},
		{"invalid-qualifier", AutomaticBlock{BlockKey{Kind: CredentialBlock, ID: "x", Qualifier: scope.Qualifier{Department: scope.Known("dept")}}, deadline}, ErrInvalidBlock},
		{"unknown-with-bytes", AutomaticBlock{BlockKey{Kind: CredentialBlock, ID: "x", Qualifier: scope.Qualifier{Tenant: scope.Value{Value: "tenant"}}}, deadline}, ErrInvalidBlock},
		{"indefinite", AutomaticBlock{BlockKey: extra.BlockKey}, ErrInvalidBlock},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := append(append([]AutomaticBlock(nil), automatic...), tc.rule)
			if _, err := PrepareAutomaticBlocks(candidate); !errors.Is(err, tc.want) {
				t.Fatalf("error=%v want=%v", err, tc.want)
			}
			if !set.Refused(view) || len(set.List()) != MaxBlockRules {
				t.Fatal("failed preparation partially changed owner")
			}
		})
	}
	// Input mutation, reuse after owner mutation, and installation into another owner
	// cannot change the prepared absolute deadlines or borrow a manual snapshot.
	automatic[1] = extra
	set.InstallAutomatic(PreparedBlocks{})
	if set.Refused(view) {
		t.Fatal("empty automatic failed to clear")
	}
	if !set.Delete(manual[0].BlockKey) {
		t.Fatal("manual delete failed")
	}
	set.InstallAutomatic(prepared)
	other := NewBlockSet(func() time.Time { return now }, nil)
	other.InstallAutomatic(prepared)
	if !set.Refused(view) || !other.Refused(view) || other.Refused(scope.PrincipalScopeView{PrincipalID: scope.Known("manual-1")}) || len(set.List()) != MaxBlockRules-1 || len(other.List()) != 0 {
		t.Fatal("prepared value aliased input or captured manual state")
	}
	duplicates := append(append([]AutomaticBlock(nil), automatic[:1]...), automatic[:1]...)
	for range MaxAutomaticBlocks {
		duplicates = append(duplicates, duplicates[0])
	}
	other.InstallAutomatic(prepareIdentityBlocks(t, duplicates...))
	now = deadline
	set.List()
	other.List()
	set.InstallAutomatic(prepared)
	other.InstallAutomatic(prepared)
	if set.Refused(view) || other.Refused(view) {
		t.Fatal("prepared reuse or pruning renewed an automatic deadline")
	}
	now = deadline.Add(-time.Second)
	set.InstallAutomatic(prepared)
	other.InstallAutomatic(prepared)
	if !set.Refused(view) || !other.Refused(view) {
		t.Fatal("expiry or replacement mutated the reusable prepared aggregate")
	}
}

func TestBlockSet_AutomaticReplacementKeepsNewerManualSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	start := now
	set := NewBlockSet(func() time.Time { return now }, nil)
	key := BlockKey{Kind: PrincipalBlock, ID: "alice"}
	view := scope.PrincipalScopeView{PrincipalID: scope.Known("alice")}
	old := prepareIdentityBlocks(t, AutomaticBlock{key, now.Add(3 * time.Minute)})
	short := prepareIdentityBlocks(t, AutomaticBlock{key, now.Add(time.Minute)})
	set.InstallAutomatic(old)
	deadline := now.Add(2 * time.Minute)
	if err := set.ApplySnapshot(2, []BlockRule{{BlockKey: key, Reason: "durable", ExpiresAt: &deadline}}); err != nil {
		t.Fatal(err)
	}
	deadline = now // Snapshot must own its deadline independently of caller data.
	set.InstallAutomatic(short)
	if err := set.ApplySnapshot(1, nil); err != nil {
		t.Fatal(err)
	}
	now = start.Add(time.Minute)
	if !set.Refused(view) || len(set.List()) != 1 || set.List()[0].Reason != "durable" {
		t.Fatal("automatic replacement or stale snapshot erased newer manual state")
	}
	now = start.Add(2 * time.Minute)
	if set.Refused(view) || len(set.List()) != 0 {
		t.Fatal("replaced automatic deadline lingered beyond surviving manual expiry")
	}
	if err := set.ApplySnapshot(3, nil); err != nil {
		t.Fatal(err)
	}
	set.InstallAutomatic(old)
	if !set.Refused(view) || set.Delete(key) || len(set.List()) != 0 {
		t.Fatal("manual refresh/delete consumed automatic state or install changed revision")
	}
}

func TestBlockSet_AutomaticManualMutationsImmediatelyRecompose(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	set := NewBlockSet(func() time.Time { return now }, nil)
	key := BlockKey{Kind: PrincipalBlock, ID: "alice"}
	view := scope.PrincipalScopeView{PrincipalID: scope.Known("alice")}
	set.InstallAutomatic(prepareIdentityBlocks(t, AutomaticBlock{key, now.Add(time.Minute)}))
	if _, err := set.Put(key, "manual", 0); err != nil {
		t.Fatal(err)
	}
	if !set.Delete(key) {
		t.Fatal("manual delete failed")
	}
	now = now.Add(time.Minute)
	if set.Refused(view) {
		t.Fatal("deleting indefinite manual left it in the effective projection")
	}
	if err := set.ApplySnapshot(1, []BlockRule{{BlockKey: key}}); err != nil {
		t.Fatal(err)
	}
	if !set.Refused(view) {
		t.Fatal("newer manual snapshot was not immediately effective")
	}
	if err := set.ApplySnapshot(2, nil); err != nil {
		t.Fatal(err)
	}
	if set.Refused(view) {
		t.Fatal("manual snapshot deletion left a stale effective projection")
	}
}

func TestBlockSet_AutomaticOriginalNamespacesAndQualification(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	q := scope.Qualifier{Tenant: scope.Known("tenant-a"), Department: scope.Known("dept")}
	for _, kind := range []BlockKind{PrincipalBlock, CredentialBlock, TenantBlock, DepartmentBlock} {
		t.Run(string(kind), func(t *testing.T) {
			set := NewBlockSet(func() time.Time { return now }, nil)
			set.InstallAutomatic(prepareIdentityBlocks(t, AutomaticBlock{BlockKey{Kind: kind, ID: "target", Qualifier: q}, now.Add(time.Minute)}))
			for _, dimension := range []BlockKind{PrincipalBlock, CredentialBlock, TenantBlock, DepartmentBlock} {
				view := scope.PrincipalScopeView{TenantID: q.Tenant, DepartmentID: q.Department}
				key := BlockKey{Kind: dimension, ID: "target"}
				switch dimension {
				case PrincipalBlock:
					view.PrincipalID = scope.Known(key.ID)
				case CredentialBlock:
					view.CredentialID = scope.Known(key.ID)
				case TenantBlock:
					view.TenantID = scope.Known(key.ID)
				case DepartmentBlock:
					view.DepartmentID = scope.Known(key.ID)
				}
				want := kind == dimension && (kind == PrincipalBlock || kind == CredentialBlock)
				if BlockedAdmission(WithBlockAdmission(context.Background(), set, view)) != want {
					t.Fatalf("namespace or genuine qualifier crossed for %s", dimension)
				}
			}
			// Tenant/department targets must have qualifiers actually satisfied by
			// the trusted view, not inferred from the target ID.
			if kind == TenantBlock || kind == DepartmentBlock {
				id := "tenant-a"
				if kind == DepartmentBlock {
					id = "dept"
				}
				set.InstallAutomatic(prepareIdentityBlocks(t, AutomaticBlock{BlockKey{Kind: kind, ID: id, Qualifier: q}, now.Add(time.Minute)}))
			}
			own := scope.PrincipalScopeView{PrincipalID: scope.Known("target"), CredentialID: scope.Known("target"), TenantID: q.Tenant, DepartmentID: q.Department}
			if !set.Refused(own) {
				t.Fatal("qualified original namespace not blocked")
			}
			for _, value := range []scope.Value{scope.Unknown(), scope.Known(""), scope.Known("foreign"), {Value: "tenant-a"}} {
				foreign := own
				foreign.TenantID = value
				if set.Refused(foreign) {
					t.Fatalf("untrusted/foreign qualifier widened: %#v", value)
				}
			}
			own.DepartmentID = scope.Unknown()
			if set.Refused(own) {
				t.Fatal("unknown department satisfied qualified restriction")
			}
		})
	}
}

func TestBlockSet_AutomaticEmptyAndRefusalCallback(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	clocks, refusals := 0, 0
	var set *BlockSet
	set = NewBlockSet(func() time.Time { clocks++; return now }, func() {
		refusals++
		set.List() // Callback must be able to acquire the owner lock.
	})
	view := scope.PrincipalScopeView{PrincipalID: scope.Known("alice")}
	set.InstallAutomatic(prepareIdentityBlocks(t))
	if clocks != 0 || set.Refused(view) || clocks != 1 {
		t.Fatal("empty automatic added a clock or changed empty admission")
	}
	set.InstallAutomatic(prepareIdentityBlocks(t, AutomaticBlock{BlockKey{Kind: PrincipalBlock, ID: "alice"}, now.Add(time.Minute)}))
	first, repeated := set.Refused(view), set.Refused(view)
	if !first || !repeated || refusals != 1 {
		t.Fatal("automatic refusal did not retain existing sampler")
	}
	now = now.Add(time.Second)
	if !set.Refused(view) || refusals != 2 {
		t.Fatal("refusal sampler did not advance")
	}
}
