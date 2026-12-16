package featurehost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type maintenanceTransport func(*http.Request) (*http.Response, error)

func (f maintenanceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type maintenanceStream struct{ withdrawn atomic.Int32 }

func (*maintenanceStream) Recv(context.Context) (aipapi.Event, error) { return aipapi.Event{}, io.EOF }

func (s *maintenanceStream) Cancel(context.Context, leglifecycle.CancelCause) leglifecycle.CancelResult {
	s.withdrawn.Add(1)
	return leglifecycle.CancelResult{}
}
func (s *maintenanceStream) Close() error { s.withdrawn.Add(1); return nil }

type maintenanceFixture struct {
	r          *Runtime
	ip         *coregeoip.IPBlocks
	identities *coreauth.BlockSet
	sessions   *leglifecycle.Coordinator
	backend    routing.PreparedBackendExclusions
	installs   int
	refuse     bool
	logs       bytes.Buffer
}

func newMaintenance(t *testing.T, now func() time.Time, transport http.RoundTripper) *maintenanceFixture {
	t.Helper()
	f := &maintenanceFixture{ip: coregeoip.NewIPBlocks(now), identities: coreauth.NewBlockSet(now, nil), sessions: leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{Now: now})}
	if transport == nil {
		transport = maintenanceTransport(func(*http.Request) (*http.Response, error) { return nil, errors.New("offline fixture") })
	}
	var err error
	f.r, err = NewProcess(t.Context(), ProcessInput{
		Logger: slog.New(slog.NewTextHandler(&f.logs, nil)), Now: now, HTTPClient: &http.Client{Transport: transport},
		InstallAutomaticIPBlocks:   func(p coregeoip.PreparedIPBlocks) { f.installs++; f.ip.InstallAutomatic(p) },
		InstallAutomaticIdentities: f.identities.InstallAutomatic, InstallAutomaticSessions: f.sessions.InstallAutomaticSessionBlocks,
		PrepareAutomaticBackends: func(rules []routing.AutomaticBackendExclusion) (routing.PreparedBackendExclusions, error) {
			if f.refuse {
				return routing.PreparedBackendExclusions{}, errors.New("preparation refused")
			}
			return routing.PrepareAutomaticBackendExclusions(rules)
		},
		InstallAutomaticBackends: func(p routing.PreparedBackendExclusions) { f.backend = p },
		CriticalFailure:          func() { t.Error("unexpected critical failure") },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.r.Close(); err != nil {
			t.Error(err)
		}
	})
	return f
}

var (
	maintenanceActor     = management.Grant{Actor: "management-api"}
	maintenanceQualifier = scope.Qualifier{Tenant: scope.Known("tenant"), Department: scope.Known("dept")}
)

func (f *maintenanceFixture) put(t *testing.T, id string, in policyautomation.WindowDefinition) policyautomation.WindowState {
	t.Helper()
	out, err := f.r.policyAutomation.PutWindow(t.Context(), id, in, maintenanceActor)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *maintenanceFixture) remove(t *testing.T, id string) {
	t.Helper()
	ok, err := f.r.policyAutomation.DeleteWindow(t.Context(), id, maintenanceActor)
	if err != nil || !ok {
		t.Fatalf("delete %s: %v %v", id, ok, err)
	}
}

func (f *maintenanceFixture) blocked(view scope.PrincipalScopeView) bool {
	return coreauth.BlockedAdmission(coreauth.WithBlockAdmission(context.Background(), f.identities, view))
}

func credentialView() scope.PrincipalScopeView {
	return scope.PrincipalScopeView{PrincipalID: scope.Known("person"), CredentialID: scope.Known("key"), TenantID: maintenanceQualifier.Tenant, DepartmentID: maintenanceQualifier.Department}
}

func credentialWindow(start, end time.Time) policyautomation.WindowDefinition {
	return policyautomation.WindowDefinition{Start: start.UTC(), End: end.UTC(), Identities: []policyautomation.IdentityTarget{{Kind: "credential", ID: "key", Qualifier: maintenanceQualifier}}}
}

func TestMaintenance_CurrentCredentialAndSiblingAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newMaintenance(t, time.Now, nil)
		f.put(t, "combined", credentialWindow(time.Now(), time.Now().Add(time.Minute)))
		view := credentialView()
		if !f.blocked(view) {
			t.Fatal("current window did not restrict actual credential owner")
		}
		view.CredentialID = scope.Known("sibling")
		if f.blocked(view) {
			t.Fatal("credential-only window restricted sibling")
		}
		for _, other := range []scope.PrincipalScopeView{
			{CredentialID: scope.Known("key"), TenantID: scope.Known("foreign"), DepartmentID: maintenanceQualifier.Department},
			{CredentialID: scope.Known("key"), TenantID: maintenanceQualifier.Tenant, DepartmentID: scope.Known("sibling")},
			{CredentialID: scope.Known("key"), TenantID: scope.Unknown(), DepartmentID: maintenanceQualifier.Department},
			{CredentialID: scope.Known("key"), TenantID: scope.Known(""), DepartmentID: maintenanceQualifier.Department},
		} {
			if f.blocked(other) {
				t.Fatal("full-key knownness/qualification widened", other)
			}
		}
	})
}

func TestMaintenance_CombinedSourcesManualSnapshotsAndDrainingSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newMaintenance(t, time.Now, maintenanceTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("198.51.100.1\n"))}, nil
		}))
		ctx := t.Context()
		facts := leglifecycle.LiveFacts{Tenant: "tenant", TenantKnown: true, Department: "dept", DepartmentKnown: true}
		idle := f.sessions.StartObservedALeg("idle", false, facts)
		idle.End()
		live := f.sessions.StartObservedALeg("live", true, facts)
		defer live.End()
		accepted, permit, err := live.BeginBLegLaunch(ctx, "accepted")
		if err != nil {
			t.Fatal(err)
		}
		defer permit.Abort()
		stream := &maintenanceStream{}
		if _, err := permit.Commit(stream); err != nil {
			t.Fatal(err)
		}
		manualIP := netip.MustParsePrefix("192.0.2.0/24")
		if _, err := f.ip.Put(manualIP, 0, ""); err != nil {
			t.Fatal(err)
		}
		manualKey := coreauth.BlockKey{Kind: coreauth.CredentialBlock, ID: "key", Qualifier: maintenanceQualifier}
		if _, err := f.identities.Put(manualKey, "manual", 0); err != nil {
			t.Fatal(err)
		}
		def := credentialWindow(time.Now(), time.Now().Add(time.Minute))
		for _, id := range []string{"idle", "absent", "live"} {
			def.Sessions = append(def.Sessions, policyautomation.SessionTarget{ID: id, Qualifier: maintenanceQualifier})
		}
		def.Backends = []string{"present", "missing"}
		state := f.put(t, "combined", def)
		if state.Status != "active" || !state.Applied || len(f.backend.Deadlines()) != 2 {
			t.Fatal("combined neutral backend intent not installed", state, f.backend.Deadlines())
		}
		for _, id := range []string{"idle", "absent", "live"} {
			if got := f.sessions.StartObservedALeg(id, true, facts); got != nil {
				got.End()
				t.Fatal("qualified idle/absent/live admission allowed", id)
			}
			if got := f.sessions.ObserveLocalCall(id, facts); got != nil {
				got.End()
				t.Fatal("local session admission allowed", id)
			}
			for _, other := range []leglifecycle.LiveFacts{{Tenant: "foreign", TenantKnown: true, Department: "dept", DepartmentKnown: true}, {Tenant: "tenant", TenantKnown: true, Department: "sibling", DepartmentKnown: true}, {Tenant: "tenant", Department: "dept"}} {
				got := f.sessions.StartObservedALeg(id, true, other)
				if got == nil {
					t.Fatal("session qualification widened", id, other)
				}
				got.End()
			}
		}
		if live.Err() != nil || accepted.Err() != nil || stream.withdrawn.Load() != 0 {
			t.Fatal("maintenance canceled accepted work")
		}
		source := policyautomation.SourceDefinition{URL: "https://feed.invalid/list", Mode: "reputation", RefreshInterval: time.Minute, MaxStale: time.Minute}
		for _, id := range []string{"one", "two"} {
			if _, err := f.r.policyAutomation.PutSource(ctx, id, source, maintenanceActor); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		if !f.ip.Denied(netip.MustParseAddr("198.51.100.1")) || !f.blocked(credentialView()) || len(f.backend.Deadlines()) != 2 {
			t.Fatal("source publication erased maintenance or source")
		}
		if !f.identities.Delete(manualKey) || !f.blocked(credentialView()) {
			t.Fatal("manual deletion erased window")
		}
		if err := f.identities.ApplySnapshot(10, nil); err != nil {
			t.Fatal(err)
		}
		if err := f.sessions.ApplySessionSnapshot(10, nil); err != nil {
			t.Fatal(err)
		}
		if !f.blocked(credentialView()) || !f.sessions.SessionBlockedFor("idle", credentialView()) {
			t.Fatal("newer manual snapshot erased automation")
		}
		if _, err := f.identities.Put(manualKey, "new manual", 0); err != nil {
			t.Fatal(err)
		}
		if err := f.sessions.ApplySessionSnapshot(11, []leglifecycle.SessionBlock{{ALegID: "idle", Qualifier: maintenanceQualifier}}); err != nil {
			t.Fatal(err)
		}
		longer := credentialWindow(time.Now(), time.Now().Add(2*time.Minute))
		f.put(t, "overlap", longer)
		f.remove(t, "combined")
		if len(f.backend.Deadlines()) != 0 || !f.blocked(credentialView()) || !f.sessions.SessionBlockedFor("idle", credentialView()) {
			t.Fatal("removal erased independent manual/overlapping window")
		}
		if ok, err := f.r.policyAutomation.DeleteSource(ctx, "one", maintenanceActor); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if !f.ip.Denied(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("one source removal erased sibling")
		}
		if ok, err := f.r.policyAutomation.DeleteSource(ctx, "two", maintenanceActor); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if f.ip.Denied(netip.MustParseAddr("198.51.100.1")) || !f.ip.Denied(netip.MustParseAddr("192.0.2.1")) {
			t.Fatal("source removal changed manual IP ownership")
		}
		f.remove(t, "overlap")
		if !f.blocked(credentialView()) || len(f.identities.List()) != 1 || !f.sessions.SessionBlockedFor("idle", credentialView()) || len(f.sessions.SessionBlocks()) != 1 {
			t.Fatal("empty automatic snapshot erased newer manual state")
		}
		if live.Err() != nil || accepted.Err() != nil || stream.withdrawn.Load() != 0 {
			t.Fatal("automatic removal canceled accepted work")
		}
	})
}

func TestMaintenance_OverlappingWindowsKeepLatestAbsoluteDeadline(t *testing.T) {
	testkit.SkipIfRace(t)
	synctest.Test(t, func(t *testing.T) {
		base := time.Now().UTC()
		now := base
		f := newMaintenance(t, func() time.Time { return now }, nil)
		short := credentialWindow(base, base.Add(10*time.Second))
		short.Sessions = []policyautomation.SessionTarget{{ID: "absent", Qualifier: maintenanceQualifier}}
		short.Backends = []string{"present"}
		long := short
		long.End = base.Add(20 * time.Second)
		f.put(t, "long", long)
		f.put(t, "short", short)
		now = short.End
		if !f.blocked(credentialView()) || !f.sessions.SessionBlockedFor("absent", credentialView()) || !f.backend.Deadlines()["present"].Equal(long.End) {
			t.Fatal("overlap shortened the latest end")
		}
		<-time.NewTimer(time.Second).C
		synctest.Wait()
		f.remove(t, "short")
		if !f.blocked(credentialView()) || !f.sessions.SessionBlockedFor("absent", credentialView()) || !f.backend.Deadlines()["present"].Equal(long.End) {
			t.Fatal("short window expiry/removal erased independent longer window")
		}
		now = long.End
		if f.blocked(credentialView()) || f.sessions.SessionBlockedFor("absent", credentialView()) {
			t.Fatal("overlap renewed absolute end or waited for tick")
		}
	})
}

func TestMaintenance_CurrentMembershipClockStepsAndAbsoluteEnds(t *testing.T) {
	testkit.SkipIfRace(t)
	synctest.Test(t, func(t *testing.T) {
		base := time.Now().UTC()
		now := base
		f := newMaintenance(t, func() time.Time { return now }, nil)
		def := credentialWindow(base.Add(10*time.Second), base.Add(20*time.Second))
		def.Sessions = []policyautomation.SessionTarget{{ID: "absent", Qualifier: maintenanceQualifier}}
		def.Backends = []string{"present"}
		state := f.put(t, "scheduled", def)
		if state.Status != "scheduled" || state.Applied || f.blocked(credentialView()) {
			t.Fatal("future definition applied", state)
		}
		step := func(delta time.Duration) {
			now = base.Add(delta)
			<-time.NewTimer(time.Second).C
			synctest.Wait()
		}
		step(30 * time.Second)
		if f.blocked(credentialView()) || f.r.policyAutomation.Snapshot().Windows[0].Status != "expired" {
			t.Fatal("forward jump replayed expired activation or hid expiry")
		}
		step(10 * time.Second)
		if !f.blocked(credentialView()) || !f.sessions.SessionBlockedFor("absent", credentialView()) || !f.backend.Deadlines()["present"].Equal(def.End) {
			t.Fatal("backward step did not reevaluate current start-inclusive membership")
		}
		now = base.Add(20 * time.Second)
		if f.blocked(credentialView()) || f.sessions.SessionBlockedFor("absent", credentialView()) {
			t.Fatal("owner end waited for maintenance tick")
		}
		before := f.installs
		duplicate := f.put(t, "scheduled", def)
		if f.installs != before || !duplicate.Definition.End.Equal(def.End) {
			t.Fatal("identical PUT renewed or republished absolute definition")
		}
		step(5 * time.Second)
		if f.blocked(credentialView()) || f.r.policyAutomation.Snapshot().Windows[0].Status != "scheduled" {
			t.Fatal("backward step before start retained old authority")
		}
		step(15 * time.Second)
		if !f.blocked(credentialView()) {
			t.Fatal("current restored interval did not apply")
		}
		f.remove(t, "scheduled")
		if f.blocked(credentialView()) {
			t.Fatal("window deletion retained effect")
		}
		f.put(t, "restored", def)
		if !f.blocked(credentialView()) {
			t.Fatal("restoring currently valid definition did not apply current state")
		}
		fresh := newMaintenance(t, func() time.Time { return now }, nil)
		if len(fresh.r.policyAutomation.Snapshot().Windows) != 0 || fresh.blocked(credentialView()) {
			t.Fatal("new process inherited window authority")
		}
		fresh.put(t, "restored", def)
		if !fresh.blocked(credentialView()) {
			t.Fatal("fresh process restoration did not apply current membership")
		}
		changed := credentialWindow(base, base.Add(time.Hour))
		changed.Identities[0].ID = "other"
		f.put(t, "restored", changed)
		if f.blocked(credentialView()) {
			t.Fatal("replacement retained old full key")
		}
		view := credentialView()
		view.CredentialID = scope.Known("other")
		if !f.blocked(view) {
			t.Fatal("replacement did not install new key")
		}
		f.remove(t, "restored")
		if f.blocked(view) || len(f.r.policyAutomation.Snapshot().Windows) != 0 {
			t.Fatal("empty automation retained target")
		}
	})
}

func TestMaintenance_LastFamilyRefusalHasNoPartialInstallAndRetriesHonestly(t *testing.T) {
	testkit.SkipIfRace(t)
	synctest.Test(t, func(t *testing.T) {
		base := time.Now().UTC()
		now := base
		f := newMaintenance(t, func() time.Time { return now }, maintenanceTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("198.51.100.1\n"))}, nil
		}))
		def := credentialWindow(base.Add(time.Second), base.Add(time.Hour))
		def.Sessions = []policyautomation.SessionTarget{{ID: "absent", Qualifier: maintenanceQualifier}}
		def.Backends = []string{"present"}
		f.put(t, "future", def)
		before := f.installs
		f.refuse = true
		now = base.Add(time.Second)
		<-time.NewTimer(time.Second).C
		synctest.Wait()
		state := f.r.policyAutomation.Snapshot().Windows[0]
		if f.installs != before || f.blocked(credentialView()) || f.sessions.SessionBlockedFor("absent", credentialView()) || len(f.backend.Deadlines()) != 0 || state.Status != "degraded" || state.Applied || state.Outcome != "preparation" {
			t.Fatal("preparation failure partially installed or falsely reported active", state)
		}
		candidate := credentialWindow(base, base.Add(time.Hour))
		candidate.Identities[0].ID = "new"
		if _, err := f.r.policyAutomation.PutWindow(t.Context(), "new", candidate, maintenanceActor); !errors.Is(err, policyautomation.ErrPublish) {
			t.Fatal("refused prepare accepted", err)
		}
		if len(f.r.policyAutomation.Snapshot().Windows) != 1 || f.installs != before {
			t.Fatal("refused desired definition accepted")
		}
		f.refuse = false
		<-time.NewTimer(time.Second).C
		synctest.Wait()
		state = f.r.policyAutomation.Snapshot().Windows[0]
		if !f.blocked(credentialView()) || !f.sessions.SessionBlockedFor("absent", credentialView()) || len(f.backend.Deadlines()) != 1 || state.Status != "active" || !state.Applied || state.Outcome != "" {
			t.Fatal("retry did not publish actual applied state", state)
		}
		source := policyautomation.SourceDefinition{URL: "https://feed.invalid/list", Mode: "reputation", RefreshInterval: time.Minute, MaxStale: time.Minute}
		if _, err := f.r.policyAutomation.PutSource(t.Context(), "retained", source, maintenanceActor); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !f.ip.Denied(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("source fixture not installed")
		}
		before = f.installs
		f.refuse = true
		if _, err := f.r.policyAutomation.DeleteSource(t.Context(), "retained", maintenanceActor); !errors.Is(err, policyautomation.ErrPublish) {
			t.Fatal("last-family refusal accepted source removal", err)
		}
		if f.installs != before || !f.ip.Denied(netip.MustParseAddr("198.51.100.1")) || !f.blocked(credentialView()) || !f.sessions.SessionBlockedFor("absent", credentialView()) || len(f.backend.Deadlines()) != 1 {
			t.Fatal("last-family refusal changed an earlier real owner")
		}
		if _, err := f.r.policyAutomation.DeleteWindow(t.Context(), "future", maintenanceActor); !errors.Is(err, policyautomation.ErrPublish) {
			t.Fatal("refused deletion accepted", err)
		}
		if !f.r.policyAutomation.Snapshot().Windows[0].Applied || f.installs != before {
			t.Fatal("refused deletion changed accepted applied definition")
		}
	})
}

func TestMaintenance_InvalidAndBoundedDefinitionsAreAtomic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := time.Now().UTC()
		f := newMaintenance(t, time.Now, nil)
		def := credentialWindow(base, base.Add(time.Hour))
		f.put(t, "accepted", def)
		before := f.installs
		invalid := []policyautomation.WindowDefinition{
			{Start: base, End: base.Add(time.Hour)},
			credentialWindow(base, base),
			credentialWindow(base, base.Add(720*time.Hour+time.Second)),
		}
		bad := credentialWindow(base, base.Add(time.Hour))
		bad.Start = base.In(time.FixedZone("not UTC", 3600))
		invalid = append(invalid, bad)
		bad = credentialWindow(base, base.Add(time.Hour))
		bad.Identities[0].Qualifier = scope.Qualifier{Tenant: scope.Known("")}
		invalid = append(invalid, bad)
		bad = credentialWindow(base, base.Add(time.Hour))
		bad.Identities[0].Kind = "source"
		invalid = append(invalid, bad)
		for _, candidate := range invalid {
			if _, err := f.r.policyAutomation.PutWindow(t.Context(), "bad", candidate, maintenanceActor); !errors.Is(err, policyautomation.ErrInvalidWindow) {
				t.Fatal("invalid definition accepted", err)
			}
		}
		future := credentialWindow(base.Add(time.Hour), base.Add(2*time.Hour))
		future.Identities[0].ID = "Bearer token"
		if _, err := f.r.policyAutomation.PutWindow(t.Context(), "future-secret", future, maintenanceActor); !errors.Is(err, policyautomation.ErrPublish) {
			t.Fatal("future credential-shaped identity bypassed owner validation", err)
		}
		future = credentialWindow(base.Add(time.Hour), base.Add(2*time.Hour))
		future.Identities[0].Qualifier.Tenant = scope.Known("Bearer qualifier")
		if _, err := f.r.policyAutomation.PutWindow(t.Context(), "qualifier-secret", future, maintenanceActor); !errors.Is(err, policyautomation.ErrPublish) {
			t.Fatal("credential-shaped qualifier bypassed owner validation", err)
		}
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := f.r.policyAutomation.PutWindow(cancelled, "cancelled", def, maintenanceActor); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if _, err := f.r.policyAutomation.PutWindow(t.Context(), "delegate", def, management.Grant{Actor: "delegate", Scope: maintenanceQualifier}); !errors.Is(err, management.ErrForbidden) {
			t.Fatal(err)
		}
		if f.installs != before || len(f.r.policyAutomation.Snapshot().Windows) != 1 || !f.blocked(credentialView()) {
			t.Fatal("invalid candidate had partial effects")
		}
		f.remove(t, "accepted")
		// 256 distinct full keys, not 256 textual IDs. All definitions are expired.
		for i := 0; i < 4; i++ {
			candidate := policyautomation.WindowDefinition{Start: base.Add(-2 * time.Hour), End: base.Add(-time.Hour)}
			for j := 0; j < 64; j++ {
				candidate.Identities = append(candidate.Identities, policyautomation.IdentityTarget{Kind: "credential", ID: "same", Qualifier: scope.Qualifier{Tenant: scope.Known(fmt.Sprintf("tenant-%d", i*64+j))}})
			}
			f.put(t, fmt.Sprintf("keys-%d", i), candidate)
		}
		before = f.installs
		if _, err := f.r.policyAutomation.PutWindow(t.Context(), "overflow", def, maintenanceActor); !errors.Is(err, policyautomation.ErrWindowCapacity) {
			t.Fatal("expired full-key capacity not enforced", err)
		}
		tooMany := credentialWindow(base, base.Add(time.Hour))
		tooMany.Backends = make([]string, 64)
		for i := range tooMany.Backends {
			tooMany.Backends[i] = "same"
		}
		if _, err := f.r.policyAutomation.PutWindow(t.Context(), "too-many", tooMany, maintenanceActor); !errors.Is(err, policyautomation.ErrInvalidWindow) {
			t.Fatal("64 total target bound not enforced", err)
		}
		if f.installs != before || len(f.r.policyAutomation.Snapshot().Windows) != 4 {
			t.Fatal("capacity refusal changed installed/desired state")
		}
		f.remove(t, "keys-0")
		f.put(t, "slot-reused", def)
		for len(f.r.policyAutomation.Snapshot().Windows) < 32 {
			f.put(t, fmt.Sprintf("window-%d", len(f.r.policyAutomation.Snapshot().Windows)), def)
		}
		before = f.installs
		if _, err := f.r.policyAutomation.PutWindow(t.Context(), "window-33", def, maintenanceActor); !errors.Is(err, policyautomation.ErrWindowCapacity) {
			t.Fatal("32 definition bound not enforced", err)
		}
		if f.installs != before {
			t.Fatal("definition capacity refusal installed")
		}
		copy := f.r.policyAutomation.Snapshot()
		copy.Windows[0].Definition.Identities[0].ID = "mutated"
		if reflect.DeepEqual(copy, f.r.policyAutomation.Snapshot()) {
			t.Fatal("snapshot owns live definition slices")
		}
		if strings.Contains(f.logs.String(), "Bearer ") || strings.Contains(f.logs.String(), "https:") {
			t.Fatal("target secrets entered categorical audit")
		}
	})
}

func TestMaintenance_TickInstallPanicIsTerminalUncertainNotPreparationRefusal(t *testing.T) {
	testkit.SkipIfRace(t)
	synctest.Test(t, func(t *testing.T) {
		ip := coregeoip.NewIPBlocks(time.Now)
		identities := coreauth.NewBlockSet(time.Now, nil)
		sessions := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{Now: time.Now})
		fault := false
		failures := 0
		r, err := NewProcess(t.Context(), ProcessInput{
			Logger: slog.New(slog.DiscardHandler), Now: time.Now,
			InstallAutomaticIPBlocks: ip.InstallAutomatic,
			InstallAutomaticIdentities: func(p coreauth.PreparedBlocks) {
				identities.InstallAutomatic(p)
				if fault {
					panic("unknown after real identity install")
				}
			},
			InstallAutomaticSessions: sessions.InstallAutomaticSessionBlocks,
			PrepareAutomaticBackends: routing.PrepareAutomaticBackendExclusions,
			InstallAutomaticBackends: func(routing.PreparedBackendExclusions) {},
			CriticalFailure:          func() { failures++ },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := r.Close(); err != nil {
				t.Error(err)
			}
		})
		def := credentialWindow(time.Now().Add(time.Second), time.Now().Add(time.Hour))
		def.Sessions = []policyautomation.SessionTarget{{ID: "absent", Qualifier: maintenanceQualifier}}
		if _, err := r.policyAutomation.PutWindow(t.Context(), "future", def, maintenanceActor); err != nil {
			t.Fatal(err)
		}
		fault = true
		<-time.NewTimer(time.Second).C
		synctest.Wait()
		state := r.policyAutomation.Snapshot()
		if !state.Closed || state.Outcome != "publication_uncertain" || state.Windows[0].Outcome != "publication_uncertain" || state.Windows[0].Status != "degraded" || failures != 1 {
			t.Fatal("uncertain tick mislabeled no-install failure", state, failures)
		}
		if !identities.Refused(credentialView()) || sessions.SessionBlockedFor("absent", credentialView()) {
			t.Fatal("fixture did not demonstrate real partial publication")
		}
		if _, err := r.policyAutomation.DeleteWindow(t.Context(), "future", maintenanceActor); !errors.Is(err, policyautomation.ErrClosed) {
			t.Fatal("uncertain service accepted mutation", err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		if failures != 1 || !identities.Refused(credentialView()) {
			t.Fatal("join cleared installed drain restriction or repeated failure")
		}
	})
}

func TestMaintenance_SessionAndBackendDefinitionCapacityIncludesInactiveKeys(t *testing.T) {
	for _, family := range []string{"session", "backend"} {
		t.Run(family, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := time.Now().UTC()
				f := newMaintenance(t, time.Now, nil)
				add := func(d *policyautomation.WindowDefinition, id string) {
					if family == "session" {
						d.Sessions = append(d.Sessions, policyautomation.SessionTarget{ID: "same", Qualifier: scope.Qualifier{Tenant: scope.Known(id)}})
					} else {
						d.Backends = append(d.Backends, id)
					}
				}
				for i := 0; i < 4; i++ {
					d := policyautomation.WindowDefinition{Start: base.Add(time.Hour), End: base.Add(2 * time.Hour)}
					for j := 0; j < 64; j++ {
						add(&d, fmt.Sprintf("target-%d", i*64+j))
					}
					f.put(t, fmt.Sprintf("definition-%d", i), d)
				}
				before := f.installs
				d := policyautomation.WindowDefinition{Start: base, End: base.Add(time.Hour)}
				add(&d, "overflow")
				if _, err := f.r.policyAutomation.PutWindow(t.Context(), "overflow", d, maintenanceActor); !errors.Is(err, policyautomation.ErrWindowCapacity) {
					t.Fatal("257th inactive full key accepted", err)
				}
				if f.installs != before || len(f.r.policyAutomation.Snapshot().Windows) != 4 || len(f.backend.Deadlines()) != 0 {
					t.Fatal("capacity refusal changed active or desired policy")
				}
			})
		})
	}
}

func TestMaintenance_AllIdentityNamespacesRemainOriginal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newMaintenance(t, time.Now, nil)
		for _, kind := range []string{"principal", "credential", "tenant", "department"} {
			d := credentialWindow(time.Now(), time.Now().Add(time.Hour))
			d.Identities = []policyautomation.IdentityTarget{{Kind: kind, ID: "target"}}
			f.put(t, "namespace", d)
			views := []scope.PrincipalScopeView{{PrincipalID: scope.Known("target")}, {CredentialID: scope.Known("target")}, {TenantID: scope.Known("target")}, {DepartmentID: scope.Known("target")}}
			for i, namespace := range []string{"principal", "credential", "tenant", "department"} {
				if got := f.blocked(views[i]); got != (kind == namespace) {
					t.Fatal("feature conversion changed namespace", kind, namespace, got)
				}
			}
			f.remove(t, "namespace")
		}
	})
}

func TestMaintenance_BlockedFeedCannotDelayTickOrTerminalClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := time.Now().UTC()
		entered := make(chan struct{})
		cancelled := make(chan struct{})
		release := make(chan struct{})
		f := newMaintenance(t, time.Now, maintenanceTransport(func(r *http.Request) (*http.Response, error) {
			close(entered)
			<-r.Context().Done()
			close(cancelled)
			<-release
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("198.51.100.9\n"))}, nil
		}))
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		def := credentialWindow(base.Add(time.Second), base.Add(time.Hour))
		f.put(t, "future", def)
		source := policyautomation.SourceDefinition{URL: "https://blocked.invalid/list", Mode: "reputation", RefreshInterval: time.Minute, MaxStale: time.Minute}
		if _, err := f.r.policyAutomation.PutSource(t.Context(), "blocked", source, maintenanceActor); err != nil {
			t.Fatal(err)
		}
		<-entered
		<-time.NewTimer(time.Second).C
		synctest.Wait()
		if !f.blocked(credentialView()) || f.r.policyAutomation.Snapshot().Windows[0].Status != "active" {
			t.Fatal("blocked feed delayed maintenance")
		}
		closed := make(chan error, 1)
		go func() { closed <- f.r.Close() }()
		<-cancelled
		synctest.Wait()
		before := f.installs
		select {
		case err := <-closed:
			t.Fatal("Close did not join blocked acquisition", err)
		default:
		}
		if _, err := f.r.policyAutomation.PutWindow(t.Context(), "late", def, maintenanceActor); !errors.Is(err, policyautomation.ErrClosed) {
			t.Fatal(err)
		}
		if _, err := f.r.policyAutomation.DeleteWindow(t.Context(), "future", maintenanceActor); !errors.Is(err, policyautomation.ErrClosed) {
			t.Fatal(err)
		}
		<-time.NewTimer(2 * time.Second).C
		synctest.Wait()
		if f.installs != before || !f.blocked(credentialView()) {
			t.Fatal("terminal tick published or Close cleared drain restriction")
		}
		close(release)
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
		if f.installs != before || f.ip.Denied(netip.MustParseAddr("198.51.100.9")) {
			t.Fatal("late fetch published past terminal fence")
		}
	})
}
