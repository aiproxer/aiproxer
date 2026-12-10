package b2bua

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routeoverride"
)

func routePeekSnapshot(s *MemoryStore) any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	state := struct {
		Clock    activityClock
		Legs     map[string]legState
		Activity []string
		Keys     map[string]string
	}{Clock: s.activityClock, Legs: make(map[string]legState), Keys: maps.Clone(s.byKey)}
	for id, st := range s.legs {
		state.Legs[id] = *st
	}
	for _, st := range s.activity {
		state.Activity = append(state.Activity, st.record.ALegID)
	}
	return state
}

func TestMemoryStore_PeekALegRoute_NoTouchRouteTransitions(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	s, err := NewMemoryStore(MemoryStoreOptions{TTL: time.Minute, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	leg, err := s.CreateALeg(ctx, "continuity")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetWeightedFirstConsumed(ctx, leg.ALegID, true); err != nil {
		t.Fatal(err)
	}
	leg.WeightedFirstConsumed = true
	wantOverride := routeoverride.Inactive(leg.ALegID)
	for _, phase := range []string{"initial", "active", "cleared"} {
		switch phase {
		case "active":
			wantOverride, err = s.Replace(ctx, leg.ALegID, "model-a", now)
		case "cleared":
			wantOverride, err = s.Clear(ctx, leg.ALegID, now)
		}
		if err != nil {
			t.Fatal(err)
		}
		leg.LastSeenAt = now
		before := routePeekSnapshot(s)
		now = now.Add(time.Second)
		for range 3 {
			got, override, err := s.PeekALegRoute(ctx, leg.ALegID)
			if err != nil || got != leg || override != wantOverride {
				t.Errorf("%s snapshot = %+v, %+v, %v; want %+v, %+v", phase, got, override, err, leg, wantOverride)
			}
			got.ContinuityKey = "caller-change"
			override.Selector = "caller-change"
		}
		if !reflect.DeepEqual(before, routePeekSnapshot(s)) {
			t.Fatalf("%s probes changed continuity/activity/override state", phase)
		}
	}
}

func TestMemoryStore_PeekALegRoute_ExpiryAndMissesDoNotMutate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ttl  time.Duration
		age  time.Duration
		live bool
	}{
		{"before-boundary", time.Minute, time.Minute - time.Nanosecond, true},
		{"at-boundary", time.Minute, time.Minute, false},
		{"after-boundary", time.Minute, time.Minute + time.Nanosecond, false},
		{"disabled", 0, time.Hour, true},
		{"negative-disabled", -time.Second, time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Unix(2000, 0)
			now := start
			s, err := NewMemoryStore(MemoryStoreOptions{TTL: tc.ttl, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			leg, err := s.CreateALeg(t.Context(), "key")
			if err != nil {
				t.Fatal(err)
			}
			retired := 0
			s.SetALegRetirementObserver(func(string) { retired++ })
			before := routePeekSnapshot(s)
			now = start.Add(tc.age)
			for range 3 {
				got, override, err := s.PeekALegRoute(t.Context(), leg.ALegID)
				if tc.live {
					if err != nil || got != leg || override != routeoverride.Inactive(leg.ALegID) {
						t.Errorf("live snapshot: %+v %+v %v", got, override, err)
					}
				} else if !errors.Is(err, ErrALegNotFound) || got != (ALegRecord{}) || override != (routeoverride.State{}) {
					t.Errorf("expired snapshot exposed data: %+v %+v %v", got, override, err)
				}
			}
			if retired != 0 || !reflect.DeepEqual(before, routePeekSnapshot(s)) {
				t.Fatalf("probes changed state or retired rows: callbacks=%d", retired)
			}
			if !tc.live {
				if _, err := s.FetchALeg(t.Context(), leg.ALegID); !errors.Is(err, ErrALegNotFound) || retired != 1 {
					t.Fatalf("ordinary FetchALeg lost expiry/retirement: %v, callbacks=%d", err, retired)
				}
			}
		})
	}
}

func TestMemoryStore_PeekALegRoute_RejectsInvalidInputs(t *testing.T) {
	t.Parallel()
	now := time.Unix(3000, 0)
	s, err := NewMemoryStore(MemoryStoreOptions{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	leg, err := s.CreateALeg(t.Context(), "key")
	if err != nil {
		t.Fatal(err)
	}
	s.legs[leg.ALegID].override = routeoverride.State{Active: true}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	before := routePeekSnapshot(s)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		id   string
		want error
	}{
		{"empty", t.Context(), "", ErrALegNotFound},
		{"missing", t.Context(), "absent", ErrALegNotFound},
		{"canceled", canceled, leg.ALegID, context.Canceled},
		{"invalid-override", t.Context(), leg.ALegID, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, override, err := s.PeekALegRoute(tc.ctx, tc.id)
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) || got != (ALegRecord{}) || override != (routeoverride.State{}) {
				t.Fatalf("invalid input exposed snapshot: %+v %+v %v", got, override, err)
			}
		})
	}
	if !reflect.DeepEqual(before, routePeekSnapshot(s)) {
		t.Fatal("invalid probes mutated the store")
	}
}

func TestMemoryStore_PeekALegRoute_ClockClassificationDoesNotChange(t *testing.T) {
	t.Parallel()
	start := time.Now()
	if !hasMonotonicReading(start) {
		t.Skip("time.Now has no monotonic reading on this host")
	}
	for _, tc := range []struct {
		name   string
		create time.Time
		read   time.Time
		mode   activityClock
		live   bool
	}{
		{"monotonic", start, start.Add(time.Second), activityClockMonotonic, true},
		{"monotonic-to-wall", start, start.Add(time.Second).Round(0), activityClockMonotonic, false},
		{"wall-to-monotonic", start.Round(0), start.Add(time.Second), activityClockWall, false},
		{"mixed", start, start.Add(time.Second).Round(0), activityClockMixed, false},
		{"unset", start.Round(0), start.Add(time.Second).Round(0), activityClockUnset, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := tc.create
			s, err := NewMemoryStore(MemoryStoreOptions{TTL: time.Minute, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			leg, err := s.CreateALeg(t.Context(), "key")
			if err != nil {
				t.Fatal(err)
			}
			s.activityClock = tc.mode
			if tc.mode == activityClockMixed {
				s.activity = nil
			}
			before := routePeekSnapshot(s)
			now = tc.read
			for range 3 {
				got, override, err := s.PeekALegRoute(t.Context(), leg.ALegID)
				if tc.live {
					if err != nil || got != leg || override != routeoverride.Inactive(leg.ALegID) {
						t.Errorf("monotonic snapshot: %+v %+v %v", got, override, err)
					}
				} else if !errors.Is(err, ErrALegNotFound) || got != (ALegRecord{}) || override != (routeoverride.State{}) {
					t.Errorf("uncertain clock exposed snapshot: %+v %+v %v", got, override, err)
				}
			}
			if !reflect.DeepEqual(before, routePeekSnapshot(s)) {
				t.Fatal("probe changed clock classification or activity state")
			}
		})
	}
}

func TestMemoryStore_PeekALegRoute_PreservesEvictionAndCallbacks(t *testing.T) {
	t.Parallel()
	run := func(probe bool) []string {
		t.Helper()
		start := time.Unix(4000, 0)
		now := start
		s, err := NewMemoryStore(MemoryStoreOptions{TTL: time.Minute, MaxLegs: 2, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		names := make(map[string]string)
		var events []string
		s.SetALegRetirementObserver(func(id string) { events = append(events, "default:"+names[id]) })
		s.SetKeyedALegRetirementObserver(RetirementObserverGeneration, func(id string) {
			events = append(events, "keyed:"+names[id])
		})
		create := func(key string) string {
			t.Helper()
			leg, err := s.CreateALeg(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			names[leg.ALegID] = key
			return leg.ALegID
		}
		a := create("a")
		now = start.Add(time.Second)
		b := create("b")
		now = start.Add(2 * time.Second)
		if probe {
			for range 3 {
				if _, _, err := s.PeekALegRoute(t.Context(), a); err != nil {
					t.Fatal(err)
				}
			}
		}
		now = start.Add(3 * time.Second)
		create("c")
		if !slices.Equal(events, []string{"default:a", "keyed:a"}) {
			t.Fatalf("capacity victim changed: %v", events)
		}
		now = start.Add(time.Minute + time.Second)
		if probe {
			for range 3 {
				if _, _, err := s.PeekALegRoute(t.Context(), b); !errors.Is(err, ErrALegNotFound) {
					t.Fatal(err)
				}
			}
			if len(events) != 2 {
				t.Fatalf("probe fired expiry callbacks: %v", events)
			}
		}
		create("d")
		return events
	}
	want := []string{"default:a", "keyed:a", "default:b", "keyed:b"}
	if cold, probed := run(false), run(true); !slices.Equal(cold, want) || !slices.Equal(probed, cold) {
		t.Fatalf("ordinary=%v probed=%v want=%v", cold, probed, want)
	}
}
