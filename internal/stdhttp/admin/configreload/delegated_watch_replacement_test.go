package configreload

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

// delegatedFuncReader serves one fixed view; the grant passed to
// fetchWatchFrame decides what the digest covers.
type delegatedFuncReader struct {
	view leglifecycle.VisibilityView
}

func (f delegatedFuncReader) CallVisibility(ctx context.Context, cluster bool) (leglifecycle.VisibilityView, error) {
	return f.view, nil
}

func replacementFacts(start time.Time, tenant string, known bool) leglifecycle.LiveFacts {
	f := leglifecycle.LiveFacts{
		StartedAt: start, Frontend: "http", Agent: "pi",
		Principal: "alice", Credential: "key",
		Tenant: tenant, TenantKnown: known,
	}
	return f
}

func replacementView(now time.Time) leglifecycle.VisibilityView {
	active := leglifecycle.ObservationValue{ID: 1, Call: leglifecycle.LiveCall{ALegID: "mine", LiveFacts: replacementFacts(now.Add(-time.Minute), "t1", true)}, State: "unbridged"}
	foreign := leglifecycle.ObservationValue{ID: 2, Call: leglifecycle.LiveCall{ALegID: "theirs", LiveFacts: replacementFacts(now.Add(-time.Minute), "t2", true)}, State: "unbridged"}
	return leglifecycle.VisibilityView{
		Scope: "cluster", Coverage: "observed-instances", Status: "ok", AsOf: now,
		Sources: []leglifecycle.VisibilitySource{
			{ID: "a", Revision: 3, Status: "fresh", Observations: []leglifecycle.ObservationValue{active}},
			{ID: "b", Revision: 5, Status: "fresh", Observations: []leglifecycle.ObservationValue{foreign}},
		},
	}
}

func replacementSig(t *testing.T, view leglifecycle.VisibilityView, reset bool) [32]byte {
	t.Helper()
	_, sig, _, _, status, err := fetchWatchFrame(context.Background(), delegatedFuncReader{view: view}, tenantGrant("t1"), nil, 100, "recent", "cluster", view.AsOf, reset, 1)
	if err != nil {
		t.Fatal(err)
	}
	if status != "ok" && status != "partial" {
		t.Fatalf("qualified fetch status=%q", status)
	}
	return sig
}

func TestDelegatedWatch_ForeignOnlyChangeKeepsSignature(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	before := replacementSig(t, replacementView(now), true)
	// Repeat fetch is stable: reset framing never moves the digest.
	if again := replacementSig(t, replacementView(now), false); again != before {
		t.Fatal("identical qualified views must keep a stable digest")
	}
	// Foreign-only change on the dropped source: new revision, new foreign
	// row. The qualified projection is unchanged, so no replacement frame.
	changed := replacementView(now)
	changed.Sources[1].Revision = 6
	changed.Sources[1].Observations = append(changed.Sources[1].Observations, leglifecycle.ObservationValue{
		ID: 3, Call: leglifecycle.LiveCall{ALegID: "theirs-2", LiveFacts: replacementFacts(now, "t2", true)}, State: "unbridged",
	})
	if got := replacementSig(t, changed, false); got != before {
		t.Fatal("foreign-only data change must not move the delegated digest")
	}
}

func TestDelegatedWatch_AuthorizedAndHealthChangesMoveSignature(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	before := replacementSig(t, replacementView(now), true)
	// Authorized change: one more own observation on the visible source.
	authorized := replacementView(now)
	authorized.Sources[0].Revision = 4
	authorized.Sources[0].Observations = append(authorized.Sources[0].Observations, leglifecycle.ObservationValue{
		ID: 4, Call: leglifecycle.LiveCall{ALegID: "mine-2", LiveFacts: replacementFacts(now, "t1", true)}, State: "unbridged",
	})
	if got := replacementSig(t, authorized, false); got == before {
		t.Fatal("authorized change must move the delegated digest")
	}
	// Shared health change with identical authorized rows: the visible
	// source goes stale. Coarse health is visible to delegates, so this
	// moves the digest even though no row changed.
	stale := replacementView(now)
	stale.Sources[0].Status = "stale"
	if got := replacementSig(t, stale, false); got == before {
		t.Fatal("shared health change must move the delegated digest")
	}
}

func TestQualifyVisibilityView_PreservesHonestCoarseHealth(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	grant := tenantGrant("t1")

	global := replacementView(now)
	if got := qualifyVisibilityView(global, globalVisibilityGrant); len(got.Sources) != 2 {
		t.Fatalf("global path must be identity, got %d sources", len(got.Sources))
	}

	qualified := qualifyVisibilityView(replacementView(now), grant)
	if len(qualified.Sources) != 1 || qualified.Sources[0].ID != "a" {
		t.Fatalf("mixed view must keep exactly the authorized source: %+v", qualified.Sources)
	}
	if qualified.Sources[0].Revision != 0 {
		t.Fatalf("scoped retained-source Revision must be redacted to hide foreign bumps, got %d", qualified.Sources[0].Revision)
	}
	if raw := qualifyVisibilityView(replacementView(now), globalVisibilityGrant); raw.Sources[0].Revision != 3 {
		t.Fatalf("global path must preserve raw revisions, got %d", raw.Sources[0].Revision)
	}
	if qualified.Scope != "cluster" || qualified.Coverage != "observed-instances" || qualified.Status != "ok" {
		t.Fatalf("coarse scope/coverage/status must survive: %+v", qualified)
	}

	// Dropped unhealthy foreign source forces partial without naming it.
	degraded := replacementView(now)
	degraded.Sources[1].Status = "stale"
	degraded.Sources[1].ActivityUnknown = true
	got := qualifyVisibilityView(degraded, grant)
	if len(got.Sources) != 1 {
		t.Fatalf("foreign-only source must drop: %+v", got.Sources)
	}
	if got.Status != "partial" {
		t.Fatalf("hidden foreign staleness must surface as partial, got %q", got.Status)
	}

	// Unavailable stays unavailable, never invented completeness.
	down := replacementView(now)
	down.Status = "unavailable"
	down.Sources = nil
	if got := qualifyVisibilityView(down, grant); got.Status != "unavailable" {
		t.Fatalf("unavailable coverage must stay unavailable, got %q", got.Status)
	}

	// The input view is never mutated: filtering allocates fresh slices.
	original := replacementView(now)
	before := len(original.Sources[1].Observations)
	_ = qualifyVisibilityView(original, grant)
	if len(original.Sources) != 2 || len(original.Sources[1].Observations) != before {
		t.Fatal("qualification must not mutate the shared view")
	}
}

func TestQualifyLiveCalls_TenantAndDepartmentSemantics(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	calls := []leglifecycle.LiveCall{
		{ALegID: "wide", LiveFacts: replacementFacts(now, "t1", true)},
		{ALegID: "other", LiveFacts: replacementFacts(now, "t2", true)},
		{ALegID: "unknown", LiveFacts: replacementFacts(now, "", false)},
		{ALegID: "empty", LiveFacts: replacementFacts(now, "", true)},
	}
	if got := qualifyLiveCalls(calls, globalVisibilityGrant); len(got) != 4 {
		t.Fatalf("global path must be identity, got %d", len(got))
	}
	tenant := qualifyLiveCalls(calls, tenantGrant("t1"))
	if len(tenant) != 1 || tenant[0].ALegID != "wide" {
		t.Fatalf("tenant grant must keep exactly its known-tenant rows: %+v", tenant)
	}
	deptFacts := replacementFacts(now, "t1", true)
	deptFacts.Department, deptFacts.DepartmentKnown = "d1", true
	deep := qualifyLiveCalls([]leglifecycle.LiveCall{{ALegID: "deep", LiveFacts: deptFacts}}, departmentGrant("t1", "d1"))
	if len(deep) != 1 {
		t.Fatalf("department grant must match its department: %+v", deep)
	}
	shallowFacts := replacementFacts(now, "t1", true)
	if got := qualifyLiveCalls([]leglifecycle.LiveCall{{ALegID: "shallow", LiveFacts: shallowFacts}}, departmentGrant("t1", "d1")); len(got) != 0 {
		t.Fatal("department grant must not match rows with unknown department")
	}
}
