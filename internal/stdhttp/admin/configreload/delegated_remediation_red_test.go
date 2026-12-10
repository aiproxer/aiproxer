package configreload

import (
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
)

// F1 RED: mixed retained source carries own + foreign observations. A
// foreign-only update bumps the shared source Revision. The delegated digest
// must stay stable and scoped metadata must not leak the foreign Revision.
func mixedSourceView(now time.Time) leglifecycle.VisibilityView {
	own := leglifecycle.ObservationValue{ID: 11, Call: leglifecycle.LiveCall{ALegID: "mine", LiveFacts: replacementFacts(now.Add(-time.Minute), "t1", true)}, State: "unbridged"}
	foreignOnMixed := leglifecycle.ObservationValue{ID: 12, Call: leglifecycle.LiveCall{ALegID: "theirs-on-mixed", LiveFacts: replacementFacts(now.Add(-time.Minute), "t2", true)}, State: "unbridged"}
	foreignOnly := leglifecycle.ObservationValue{ID: 21, Call: leglifecycle.LiveCall{ALegID: "theirs", LiveFacts: replacementFacts(now.Add(-time.Minute), "t2", true)}, State: "unbridged"}
	return leglifecycle.VisibilityView{
		Scope: "cluster", Coverage: "observed-instances", Status: "ok", AsOf: now,
		Sources: []leglifecycle.VisibilitySource{
			{ID: "mixed", Revision: 7, Status: "fresh", Observations: []leglifecycle.ObservationValue{own, foreignOnMixed}},
			{ID: "foreign-only", Revision: 9, Status: "fresh", Observations: []leglifecycle.ObservationValue{foreignOnly}},
		},
	}
}

func TestRemediationF1_MixedSourceForeignOnlyKeepsSignature(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	before := replacementSig(t, mixedSourceView(now), true)
	changed := mixedSourceView(now)
	changed.Sources[0].Revision = 8
	changed.Sources[0].Observations = append(changed.Sources[0].Observations, leglifecycle.ObservationValue{
		ID: 13, Call: leglifecycle.LiveCall{ALegID: "theirs-on-mixed-2", LiveFacts: replacementFacts(now, "t2", true)}, State: "unbridged",
	})
	if got := replacementSig(t, changed, false); got != before {
		t.Fatal("F1: foreign-only change on mixed retained source must not move the delegated digest")
	}
}

func TestRemediationF1_ScopedRevisionRedactedGlobalPreserved(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	view := mixedSourceView(now)
	qualified := qualifyVisibilityView(view, tenantGrant("t1"))
	if len(qualified.Sources) != 1 || qualified.Sources[0].ID != "mixed" {
		t.Fatalf("F1: mixed view must keep exactly the authorized source: %+v", qualified.Sources)
	}
	if qualified.Sources[0].Revision != 0 {
		t.Fatalf("F1: scoped retained-source Revision must be redacted to hide foreign bumps, got %d", qualified.Sources[0].Revision)
	}
	if got := qualifyVisibilityView(view, globalVisibilityGrant); len(got.Sources) != 2 || got.Sources[0].Revision != 7 {
		t.Fatalf("F1: global path must preserve raw revisions: %+v", got.Sources)
	}
	if len(view.Sources[0].Observations) != 2 || view.Sources[0].Revision != 7 {
		t.Fatal("F1: qualification must not mutate the shared input view")
	}
}

// F2 RED: empty unhealthy source must propagate coarse uncertainty before
// ownership pruning, without leaking its identity.
func emptyUnhealthyView(now time.Time, mutate func(*leglifecycle.VisibilitySource)) leglifecycle.VisibilityView {
	endedOwn := leglifecycle.ObservationValue{ID: 12, Call: leglifecycle.LiveCall{ALegID: "a-gone", LiveFacts: replacementFacts(now.Add(-time.Hour), "t1", true)}, State: "ended", EndedAt: now.Add(-time.Minute), ExpiresAt: now.Add(9 * time.Minute)}
	empty := leglifecycle.VisibilitySource{ID: "empty-foreign", Revision: 2, Status: "fresh", Observations: nil}
	mutate(&empty)
	return leglifecycle.VisibilityView{
		Scope: "cluster", Coverage: "observed-instances", Status: "ok", AsOf: now,
		Sources: []leglifecycle.VisibilitySource{
			{ID: "own", Revision: 3, Status: "fresh", Observations: []leglifecycle.ObservationValue{endedOwn}},
			empty,
		},
	}
}

func TestRemediationF2_EmptyActivityUnknownForcesPartialNotIdle(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	view := emptyUnhealthyView(now, func(s *leglifecycle.VisibilitySource) { s.ActivityUnknown = true })
	qualified := qualifyVisibilityView(view, tenantGrant("t1"))
	if len(qualified.Sources) != 1 {
		t.Fatalf("F2: empty foreign source must drop, got %+v", qualified.Sources)
	}
	if qualified.Status != "partial" {
		t.Fatalf("F2: empty ActivityUnknown source must force partial, got %q", qualified.Status)
	}
	page := listCallSessions(qualified, nil, 100, "idle", now)
	if len(page.Sessions) != 0 {
		t.Fatalf("F2: hidden empty ActivityUnknown must not report false idle, got %d sessions", len(page.Sessions))
	}
	if !page.ActivityUnknown {
		t.Fatal("F2: page must stay activity-unknown while hidden uncertainty exists")
	}
}

func TestRemediationF2_EmptyTruncatedForcesPartialNotIdle(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	view := emptyUnhealthyView(now, func(s *leglifecycle.VisibilitySource) { s.Truncated = true })
	qualified := qualifyVisibilityView(view, tenantGrant("t1"))
	if qualified.Status != "partial" {
		t.Fatalf("F2: empty Truncated source must force partial, got %q", qualified.Status)
	}
	if page := listCallSessions(qualified, nil, 100, "idle", now); len(page.Sessions) != 0 {
		t.Fatalf("F2: hidden empty Truncated must not report false idle, got %d sessions", len(page.Sessions))
	}
}

func TestRemediationF2_EmptyStaleForcesPartialNotIdle(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	view := emptyUnhealthyView(now, func(s *leglifecycle.VisibilitySource) { s.Status = "stale" })
	qualified := qualifyVisibilityView(view, tenantGrant("t1"))
	if qualified.Status != "partial" {
		t.Fatalf("F2: empty stale source must force partial, got %q", qualified.Status)
	}
	if page := listCallSessions(qualified, nil, 100, "idle", now); len(page.Sessions) != 0 {
		t.Fatalf("F2: hidden empty stale must not report false idle, got %d sessions", len(page.Sessions))
	}
}

func TestRemediationF2_HealthyEmptyKeepsIdle(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
	view := emptyUnhealthyView(now, func(s *leglifecycle.VisibilitySource) {})
	qualified := qualifyVisibilityView(view, tenantGrant("t1"))
	if qualified.Status != "ok" {
		t.Fatalf("F2: healthy empty source must not force partial, got %q", qualified.Status)
	}
	page := listCallSessions(qualified, nil, 100, "idle", now)
	if len(page.Sessions) != 1 {
		t.Fatalf("F2: healthy empty source must preserve true idle, got %d sessions", len(page.Sessions))
	}
	if global := listCallSessions(view, nil, 100, "idle", now); len(global.Sessions) != 1 {
		t.Fatalf("F2: global healthy-empty idle must stay identical, got %d", len(global.Sessions))
	}
}
