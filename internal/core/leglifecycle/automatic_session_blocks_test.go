package leglifecycle

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

func prepareSessionBlocks(t *testing.T, rules ...AutomaticSessionBlock) PreparedSessionBlocks {
	t.Helper()
	prepared, err := PrepareAutomaticSessionBlocks(rules)
	if err != nil {
		t.Fatal(err)
	}
	return prepared
}

func TestSessionBlock_AutomaticAdmissionOnly(t *testing.T) {
	now := time.Unix(100, 0)
	q := scope.Qualifier{Tenant: scope.Known("tenant"), Department: scope.Known("dept")}
	facts := LiveFacts{Tenant: "tenant", TenantKnown: true, Department: "dept", DepartmentKnown: true}
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
	idle := c.StartObservedALeg("idle", false, facts)
	idle.End()
	live := c.StartObservedALeg("live", true, facts)
	defer live.End()
	ctx, permit, err := live.BeginBLegLaunch(t.Context(), "running")
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Abort()
	backend := &recordingBLeg{}
	if _, err := permit.Commit(backend); err != nil {
		t.Fatal(err)
	}
	var rules []AutomaticSessionBlock
	for _, id := range []string{"absent", "idle", "live"} {
		rules = append(rules, AutomaticSessionBlock{SessionBlockKey: SessionBlockKey{ALegID: id, Qualifier: q}, ExpiresAt: now.Add(time.Minute)})
	}
	c.InstallAutomaticSessionBlocks(prepareSessionBlocks(t, rules...))
	if live.Err() != nil || ctx.Err() != nil || len(backend.calls()) != 0 || len(c.Snapshot()) != 1 {
		t.Fatal("automatic admission policy withdrew running work or fabricated live observations")
	}
	for _, id := range []string{"absent", "idle", "live"} {
		if c.SessionBlocked(id) {
			t.Fatal("qualified preblock became global")
		}
		if next := c.StartObservedALeg(id, true, facts); next != nil {
			next.End()
			t.Fatal("automatic preblock admitted later work", id)
		}
		if local := c.ObserveLocalCall(id, facts); local != nil {
			local.End()
			t.Fatal("automatic preblock admitted local work", id)
		}
		for _, other := range []LiveFacts{
			{Tenant: "foreign", TenantKnown: true, Department: "dept", DepartmentKnown: true},
			{Tenant: "tenant", TenantKnown: true, Department: "sibling", DepartmentKnown: true},
			{Tenant: "tenant", Department: "dept"},
			{Tenant: "tenant", TenantKnown: true, Department: "dept"},
			{TenantKnown: true, DepartmentKnown: true},
		} {
			next := c.StartObservedALeg(id, true, other)
			if next == nil {
				t.Fatal("automatic preblock widened genuine scope", id, other)
			}
			next.End()
		}
	}
	c.InstallAutomaticSessionBlocks(PreparedSessionBlocks{})
	if live.Err() != nil || ctx.Err() != nil || len(backend.calls()) != 0 {
		t.Fatal("automatic removal canceled running work")
	}
}

func TestSessionBlock_AutomaticManualIndependence(t *testing.T) {
	now := time.Unix(200, 0)
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
	key := SessionBlockKey{ALegID: "shared", Qualifier: scope.Qualifier{Tenant: scope.Known("tenant")}}
	view := scope.PrincipalScopeView{TenantID: key.Qualifier.Tenant}
	manualExpiry := now.Add(time.Minute)
	manual := []SessionBlock{{ALegID: key.ALegID, Qualifier: key.Qualifier, ExpiresAt: &manualExpiry, Reason: "provided"}}
	if err := c.ApplySessionSnapshot(1, manual); err != nil {
		t.Fatal(err)
	}
	prepared := prepareSessionBlocks(t, AutomaticSessionBlock{SessionBlockKey: key, ExpiresAt: now.Add(2 * time.Minute)})
	c.InstallAutomaticSessionBlocks(prepared)
	now = manualExpiry
	if len(c.SessionBlocks()) != 0 || c.RemoveSessionBlockQualified(key) || !c.SessionBlockedFor(key.ALegID, view) {
		t.Fatal("expired same-key manual entry listed/deleted automatic ownership")
	}
	if err := c.ApplySessionSnapshot(2, []SessionBlock{{ALegID: key.ALegID, Qualifier: key.Qualifier}}); err != nil {
		t.Fatal(err)
	}
	c.InstallAutomaticSessionBlocks(PreparedSessionBlocks{})
	if !c.SessionBlockedFor(key.ALegID, view) || c.sessionRevision != 2 || len(c.SessionBlocks()) != 1 {
		t.Fatal("automatic clear erased current indefinite manual state/revision")
	}
	c.InstallAutomaticSessionBlocks(prepared)
	if !c.RemoveSessionBlockQualified(key) || c.RemoveSessionBlockQualified(key) || !c.SessionBlockedFor(key.ALegID, view) {
		t.Fatal("manual delete erased automatic or claimed automatic-only deletion")
	}
	if err := c.ApplySessionSnapshot(3, nil); err != nil || !c.SessionBlockedFor(key.ALegID, view) {
		t.Fatal("newer manual snapshot erased automatic", err)
	}
	if err := c.ApplySessionSnapshot(2, manual); err != nil || len(c.SessionBlocks()) != 0 {
		t.Fatal("automatic install changed newer-only manual snapshot semantics", err)
	}
	c.mu.Lock()
	err := c.putQualifiedSessionBlockLocked(key, "provided", 3*time.Minute)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	c.InstallAutomaticSessionBlocks(prepared)
	if !c.SessionBlockedFor(key.ALegID, view) {
		t.Fatal("expired automatic reinstall erased longer manual put")
	}
	listed := c.SessionBlocks()
	if len(listed) != 1 || listed[0].Reason != "provided" || listed[0].ExpiresAt == nil {
		t.Fatal("automatic lane changed manual listing", listed)
	}
	*listed[0].ExpiresAt = now
	c.InstallAutomaticSessionBlocks(prepareSessionBlocks(t, AutomaticSessionBlock{SessionBlockKey: SessionBlockKey{ALegID: "replacement"}, ExpiresAt: now.Add(time.Minute)}))
	if !c.SessionBlocked("replacement") || !c.SessionBlockedFor(key.ALegID, view) || !c.RemoveSessionBlockQualified(key) || c.SessionBlockedFor(key.ALegID, view) || c.sessionRevision != 3 {
		t.Fatal("manual mutation did not recompose effective state or list aliased expiry")
	}
}

func TestSessionBlock_AutomaticAbsoluteExpiryAndReuse(t *testing.T) {
	now := time.Unix(300, 0)
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
	key := SessionBlockKey{ALegID: "opaque/original\\id"}
	deadline := now.Add(2 * time.Minute)
	for _, reverse := range []bool{false, true} {
		rules := []AutomaticSessionBlock{{SessionBlockKey: key, ExpiresAt: now.Add(time.Minute)}, {SessionBlockKey: key, ExpiresAt: deadline}}
		if reverse {
			rules[0], rules[1] = rules[1], rules[0]
		}
		prepared := prepareSessionBlocks(t, rules...)
		rules[0].ALegID, rules[1].ExpiresAt = "changed", time.Time{}
		c.InstallAutomaticSessionBlocks(prepared)
		now = deadline.Add(-time.Nanosecond)
		if !c.SessionBlocked(key.ALegID) {
			t.Fatal("duplicate max deadline or input isolation lost")
		}
		now = deadline
		if c.SessionBlocked(key.ALegID) || len(c.SessionBlocks()) != 0 || c.RemoveSessionBlock(key.ALegID) {
			t.Fatal("automatic absolute expiry/manual ownership lost")
		}
		other := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return deadline.Add(-time.Second) }})
		other.InstallAutomaticSessionBlocks(prepared)
		if !other.SessionBlocked(key.ALegID) {
			t.Fatal("admission pruning mutated reusable prepared data")
		}
		c.InstallAutomaticSessionBlocks(prepared)
		if c.SessionBlocked(key.ALegID) {
			t.Fatal("reinstall renewed an absolute deadline")
		}
		now = time.Unix(300, 0)
	}
	c.InstallAutomaticSessionBlocks(PreparedSessionBlocks{})
	if c.SessionBlocked(key.ALegID) {
		t.Fatal("clear retained automatic authority")
	}
	c.mu.Lock()
	err := c.putSessionBlockLocked(key.ALegID, "", 0)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	c.InstallAutomaticSessionBlocks(prepareSessionBlocks(t, AutomaticSessionBlock{SessionBlockKey: key, ExpiresAt: deadline}))
	now = deadline
	if !c.SessionBlocked(key.ALegID) {
		t.Fatal("automatic expiry erased indefinite manual restriction")
	}
}

func TestSessionBlock_AutomaticPreservesObservedManualExpiry(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		ttl          time.Duration
	}{
		{"manual-only", "", 0},
		{"unrelated", "unrelated", time.Hour},
		{"same-key-shorter", "manual", 30 * time.Second},
		{"same-key-dominating", "manual", time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(100, 0)
			c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
			expiry := now.Add(time.Minute)
			if err := c.ApplySessionSnapshot(1, []SessionBlock{{ALegID: "manual", ExpiresAt: &expiry}}); err != nil {
				t.Fatal(err)
			}
			if tc.target != "" {
				c.InstallAutomaticSessionBlocks(prepareSessionBlocks(t, AutomaticSessionBlock{SessionBlockKey: SessionBlockKey{ALegID: tc.target}, ExpiresAt: now.Add(tc.ttl)}))
			}
			if !c.SessionBlocked("manual") {
				t.Fatal("manual restriction missing before expiry")
			}
			now = expiry
			dominating := tc.target == "manual" && tc.ttl > time.Minute
			if c.SessionBlocked("manual") != dominating {
				t.Fatal("manual expiry changed independent automatic applicability")
			}
			now = expiry.Add(-time.Second)
			if dominating {
				c.InstallAutomaticSessionBlocks(PreparedSessionBlocks{})
			}
			next := c.StartObservedALeg("manual", true, LiveFacts{})
			if next == nil {
				t.Fatal("observed-expired manual restriction resurrected after clock rollback")
			}
			next.End()
		})
	}
}

func TestSessionBlock_AutomaticEmptyPreservesManualPath(t *testing.T) {
	clocks := 0
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time {
		clocks++
		return time.Unix(100, 0)
	}})
	c.InstallAutomaticSessionBlocks(prepareSessionBlocks(t))
	if clocks != 0 || c.sessionBlocks != nil || c.sessionRevision != 0 {
		t.Fatal("empty preparation/install changed constructor/manual-only behavior")
	}
	if c.SessionBlocked("absent") || clocks != 1 {
		t.Fatal("empty admission added clock work")
	}
	if err := c.ApplySessionSnapshot(1, []SessionBlock{{ALegID: "manual"}}); err != nil {
		t.Fatal(err)
	}
	c.InstallAutomaticSessionBlocks(PreparedSessionBlocks{})
	if clocks != 1 || !c.SessionBlocked("manual") || clocks != 2 {
		t.Fatal("empty install changed manual-only admission/clock behavior")
	}
}

func TestSessionBlock_AutomaticPreparationAndCapacity(t *testing.T) {
	now := time.Unix(400, 0)
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
	var rules []AutomaticSessionBlock
	for i := range MaxAutomaticSessionBlocks {
		rules = append(rules, AutomaticSessionBlock{SessionBlockKey: SessionBlockKey{ALegID: "same-id", Qualifier: scope.Qualifier{Tenant: scope.Known(fmt.Sprintf("t-%d", i))}}, ExpiresAt: now.Add(time.Hour)})
	}
	c.InstallAutomaticSessionBlocks(prepareSessionBlocks(t, append(rules, rules[0])...))
	for _, tc := range []struct {
		rule AutomaticSessionBlock
		want error
	}{
		{AutomaticSessionBlock{SessionBlockKey: SessionBlockKey{ALegID: "overflow"}, ExpiresAt: now.Add(time.Hour)}, ErrSessionBlockCapacity},
		{AutomaticSessionBlock{ExpiresAt: now}, ErrSessionBlockUnavailable},
		{AutomaticSessionBlock{SessionBlockKey: SessionBlockKey{ALegID: " spaced "}, ExpiresAt: now}, ErrSessionBlockUnavailable},
		{AutomaticSessionBlock{SessionBlockKey: SessionBlockKey{ALegID: "bad\n"}, ExpiresAt: now}, ErrSessionBlockUnavailable},
		{AutomaticSessionBlock{SessionBlockKey: SessionBlockKey{ALegID: "bad", Qualifier: scope.Qualifier{Department: scope.Known("dept")}}, ExpiresAt: now}, ErrSessionBlockUnavailable},
		{AutomaticSessionBlock{SessionBlockKey: SessionBlockKey{ALegID: "bad", Qualifier: scope.Qualifier{Tenant: scope.Value{Value: "hidden"}}}, ExpiresAt: now}, ErrSessionBlockUnavailable},
		{AutomaticSessionBlock{SessionBlockKey: SessionBlockKey{ALegID: "bad", Qualifier: scope.Qualifier{Tenant: scope.Known("")}}, ExpiresAt: now}, ErrSessionBlockUnavailable},
		{AutomaticSessionBlock{SessionBlockKey: SessionBlockKey{ALegID: "no-deadline"}}, ErrSessionBlockUnavailable},
	} {
		if _, err := PrepareAutomaticSessionBlocks(append(append([]AutomaticSessionBlock(nil), rules...), tc.rule)); !errors.Is(err, tc.want) {
			t.Fatal("invalid aggregate accepted", tc.rule, err)
		}
		if !c.SessionBlockedFor("same-id", scope.PrincipalScopeView{TenantID: scope.Known("t-0")}) || c.SessionBlocked("overflow") {
			t.Fatal("rejected preparation changed installed authority")
		}
	}
	manual := make([]SessionBlock, maxSessionBlocks)
	for i := range manual {
		manual[i].ALegID = fmt.Sprintf("manual-%d", i)
	}
	if err := c.ApplySessionSnapshot(1, manual); err != nil || len(c.SessionBlocks()) != maxSessionBlocks {
		t.Fatal("automatic spent manual capacity", err)
	}
	c.mu.Lock()
	err := c.putSessionBlockLocked("overflow", "", 0)
	c.mu.Unlock()
	if !errors.Is(err, ErrSessionBlockCapacity) || !c.RemoveSessionBlock("manual-0") {
		t.Fatal("manual capacity changed", err)
	}
	c.InstallAutomaticSessionBlocks(PreparedSessionBlocks{})
	if c.SessionBlockedFor("same-id", scope.PrincipalScopeView{TenantID: scope.Known("t-0")}) || !c.SessionBlocked("manual-1") {
		t.Fatal("clear removed manual or retained automatic")
	}
}
