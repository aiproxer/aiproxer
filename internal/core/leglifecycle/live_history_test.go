package leglifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestVisibility_EndRetainsReleasedCandidateExactlyOnce(t *testing.T) {
	now := time.Unix(1000, 0).UTC()
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
	a := c.StartObservedALeg("shared", false, LiveFacts{StartedAt: now, Principal: "alice", Credential: "key", Frontend: "http", Agent: "pi"})
	sibling := c.StartObservedALeg("shared", false, LiveFacts{Principal: "bob"})
	defer sibling.End()
	_, p, err := a.BeginBLegLaunch(t.Context(), "b", LiveCandidate{Backend: "upstream", Model: "model"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Commit(new(recordingBLeg)); err != nil {
		t.Fatal(err)
	}
	a.MarkBridged("b")
	p.Release()
	if len(c.Snapshot()[0].BLegs) != 0 {
		t.Fatal("released B-leg remained a control target")
	}
	view, err := c.Visibility(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, v := range view.Sources[0].Observations {
		if v.Call.Principal == "alice" {
			found = len(v.Call.BLegs) == 1 && v.Call.BLegs[0].Backend == "upstream" && v.Call.BLegs[0].Model == "model"
		}
	}
	if !found {
		t.Error("released candidate metadata disappeared before End")
	}
	a.End()
	now = now.Add(time.Minute)
	a.End()
	view, err = c.Visibility(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var ended []ObservationValue
	for _, v := range view.Sources[0].Observations {
		if !v.EndedAt.IsZero() {
			ended = append(ended, v)
		}
	}
	if len(ended) != 1 {
		t.Fatalf("End deleted metadata or repeated End appended: ended=%+v", ended)
	}
	if ended[0].EndedAt != time.Unix(1000, 0).UTC() || ended[0].ExpiresAt != time.Unix(1600, 0).UTC() {
		t.Fatalf("repeat End extended retention: %+v", ended)
	}
	ended[0].Call.BLegs[0].Backend = "mutated"
	next, _ := c.Visibility(t.Context())
	for _, v := range next.Sources[0].Observations {
		if !v.EndedAt.IsZero() && v.Call.BLegs[0].Backend != "upstream" {
			t.Fatal("returned candidate aliases history")
		}
	}
	if rows := c.Snapshot(); len(rows) != 1 || rows[0].Principal != "bob" {
		t.Fatalf("history entered control view: %+v", rows)
	}
	result, err := c.TerminateExecutions(t.Context(), func(v LiveCall) bool { return v.Principal == "alice" })
	if err != nil || result.Scopes != 0 {
		t.Fatalf("history became cancellation authority: %+v %v", result, err)
	}
	now = time.Unix(1600, 0).UTC()
	expired, _ := c.Visibility(t.Context())
	if len(expired.Sources[0].Observations) != 1 {
		t.Fatal("history visible at exact original deadline")
	}
	// Previously captured values keep the original deadline, not a query-relative TTL.
	if !view.Sources[0].Observations[len(view.Sources[0].Observations)-1].ExpiresAt.Equal(time.Unix(1600, 0).UTC()) {
		t.Fatal("captured deadline changed")
	}
}

func TestVisibility_EndRetainsCanceledAndLocalTurns(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	a := c.StartObservedALeg("turn", true, LiveFacts{Principal: "alice"})
	_, p, err := a.BeginBLegLaunch(t.Context(), "pending", LiveCandidate{Backend: "target", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Abort()
	if err := a.Cancel(t.Context(), CancelCause{Kind: CancelExplicit}); err != nil {
		t.Fatal(err)
	}
	a.End()
	local := c.ObserveLocalCall("local", LiveFacts{Agent: "pi"})
	local.End()
	v, err := c.Visibility(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Sources[0].Observations) != 2 {
		t.Fatalf("missing ended local/turn: %+v", v)
	}
	for _, o := range v.Sources[0].Observations {
		if o.Call.ALegID == "turn" && (len(o.Call.BLegs) != 1 || o.Call.BLegs[0].Backend != "target") {
			t.Fatal("cancel erased candidate facts")
		}
	}
}

func TestVisibility_OldestCapacityAndExactExpiry(t *testing.T) {
	now := time.Unix(1000, 0).UTC()
	c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
	for i := range 1025 {
		o := c.ObserveLocalCall(fmt.Sprintf("call-%04d", i), LiveFacts{})
		o.End()
	}
	v, err := c.Visibility(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rows := v.Sources[0].Observations
	if len(rows) != 1024 || rows[0].Call.ALegID != "call-1024" || rows[1023].Call.ALegID != "call-0001" {
		t.Fatalf("wrong oldest eviction/order: count=%d", len(rows))
	}
	now = now.Add(10*time.Minute - time.Nanosecond)
	v, _ = c.Visibility(t.Context())
	if len(v.Sources[0].Observations) != 1024 {
		t.Fatal("expired early")
	}
	now = now.Add(time.Nanosecond)
	v, _ = c.Visibility(t.Context())
	if len(v.Sources[0].Observations) != 0 {
		t.Fatal("expired history retained")
	}
}

func TestVisibility_BoundsNeverCapLiveControls(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	for i := range 1025 {
		c.ObserveLocalCall(fmt.Sprintf("active-%04d", i), LiveFacts{StartedAt: time.Unix(int64(i), 0)})
	}
	v, err := c.Visibility(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Sources[0].Observations) != 1024 || !v.Sources[0].Truncated || !v.Sources[0].ActivityUnknown || len(c.Snapshot()) != 1025 {
		t.Fatalf("bounded visibility affected live controls: count=%d truncated=%v unknown=%v live=%d", len(v.Sources[0].Observations), v.Sources[0].Truncated, v.Sources[0].ActivityUnknown, len(c.Snapshot()))
	}
	if v.Sources[0].Observations[0].Call.ALegID != "active-1024" {
		t.Fatal("active selection not deterministic/newest first")
	}
}

func TestVisibility_SafeValueAndCandidateBounds(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	a := c.StartObservedALeg("safe", false, LiveFacts{Principal: strings.Repeat("x", 513), Credential: "bad\ncredential", Agent: "raw-private-UA", Tenant: strings.Repeat("t", 512)})
	for i := range 17 {
		_, p, err := a.BeginBLegLaunch(t.Context(), fmt.Sprint(i), LiveCandidate{Backend: "backend", Model: strings.Repeat("m", 512)})
		if err != nil {
			t.Fatal(err)
		}
		p.Abort()
	}
	a.End()
	v, err := c.Visibility(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Sources[0].Observations) != 1 {
		t.Fatalf("missing ended safe value: %+v", v)
	}
	o := v.Sources[0].Observations[0]
	b, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 4096 || len(o.Call.BLegs) > 16 || !o.Truncated || !o.Redacted || o.Call.Principal != "" || o.Call.Credential != "" || o.Call.Agent != "unknown" {
		t.Fatalf("unsafe/unbounded retained value (%d bytes): %+v", len(b), o)
	}
	all, _ := json.Marshal(v.Sources[0])
	if len(all) > 1<<20 {
		t.Fatalf("unbounded source: %d", len(all))
	}
}

func TestVisibility_CandidateCapDoesNotInventActiveBridgeState(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	a := c.StartObservedALeg("active", false, LiveFacts{})
	defer a.End()
	for i := range 17 {
		_, p, err := a.BeginBLegLaunch(t.Context(), fmt.Sprint(i), LiveCandidate{Backend: "b", Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = p.Commit(new(recordingBLeg)); err != nil {
			t.Fatal(err)
		}
	}
	a.MarkBridged("16")
	v, err := c.Visibility(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	o := v.Sources[0].Observations[0]
	if len(o.Call.BLegs) != 16 || !o.Truncated || o.State != "bridged" {
		t.Fatalf("candidate truncation invented bridge state: %+v", o)
	}
	if len(c.Snapshot()[0].BLegs) != 17 {
		t.Fatal("rich candidate cap truncated controls")
	}
	a.ReleaseBLeg("16")
	v, _ = c.Visibility(t.Context())
	if v.Sources[0].Observations[0].State != "unbridged" {
		t.Fatal("released summary was asserted live")
	}
}

func TestVisibility_ByteBudgetAndCancellation(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	for i := range 1024 {
		c.ObserveLocalCall(fmt.Sprintf("call-%04d", i), LiveFacts{StartedAt: time.Unix(int64(i), 0), Principal: strings.Repeat("p", 512)})
	}
	v, err := c.Visibility(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s := v.Sources[0]
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 1<<20 || !s.Truncated || !s.ActivityUnknown || len(s.Observations) >= 1024 || len(s.Observations[0].Call.Principal) != 512 || s.Observations[0].Call.ALegID != "call-1023" || len(c.Snapshot()) != 1024 {
		t.Fatalf("byte budget lost truth: bytes=%d count=%d truncated=%v activity_unknown=%v", len(b), len(s.Observations), s.Truncated, s.ActivityUnknown)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Visibility(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled scan: %v", err)
	}
}

func TestVisibility_EndFreezesConcurrentBridgeAndDirectRegistration(t *testing.T) {
	c := NewCoordinator(CoordinatorConfig{})
	a := c.StartObservedALeg("turn", true, LiveFacts{})
	p, err := a.RegisterBLegWithPermit(t.Context(), BLegHandle{ID: "direct", Attempt: new(recordingBLeg)})
	if err != nil {
		t.Fatal(err)
	}
	start, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); <-start; p.TryMarkBridged() }()
	close(start)
	a.End()
	<-done
	v, err := c.Visibility(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Sources[0].Observations) != 1 {
		t.Fatalf("End did not retain exactly once: %+v", v)
	}
	o := v.Sources[0].Observations[0]
	if o.State != "ended" || len(o.Call.BLegs) != 1 || o.Call.BLegs[0].ID != "direct" {
		t.Fatalf("End lost direct registration: %+v", o)
	}
	p.Release()
	a.MarkBridged("direct")
	p.Abort()
	next, _ := c.Visibility(t.Context())
	if next.Sources[0].Observations[0].Call.BLegs[0] != o.Call.BLegs[0] {
		t.Fatal("late lifecycle update changed frozen history")
	}
}

func BenchmarkVisibility_BoundedCapture(b *testing.B) {
	for _, ended := range []bool{false, true} {
		b.Run(fmt.Sprintf("ended=%v", ended), func(b *testing.B) {
			now := time.Now().UTC()
			c := NewCoordinator(CoordinatorConfig{Now: func() time.Time { return now }})
			for i := range 1024 {
				o := c.ObserveLocalCall(fmt.Sprintf("call-%04d", i), LiveFacts{StartedAt: now, Principal: "alice", Credential: "key", Frontend: "http", Agent: "pi"})
				if ended {
					o.End()
				}
			}
			value, err := c.Visibility(b.Context())
			if err != nil {
				b.Fatal(err)
			}
			encoded, err := json.Marshal(value.Sources[0])
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				value, err := c.Visibility(b.Context())
				if err != nil || len(value.Sources[0].Observations) != 1024 {
					b.Fatalf("capture: rows=%d err=%v", len(value.Sources[0].Observations), err)
				}
			}
			b.ReportMetric(float64(len(encoded)), "source-wire-B")
		})
	}
}
