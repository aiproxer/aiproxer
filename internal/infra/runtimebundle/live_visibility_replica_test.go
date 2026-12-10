package runtimebundle

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/infra/liveinventory"
)

const visibilityTestOwner = "0123456789abcdef0123456789abcdef"

type visibilityTestRepository struct {
	mu         sync.Mutex
	snapshot   liveinventory.Snapshot
	fail       bool
	publishes  int
	expires    int
	publishing chan struct{}
	canceled   chan struct{}
	release    chan struct{}
}

func (s *visibilityTestRepository) Publish(ctx context.Context, scope, owner string, revision int64, payload []byte) (liveinventory.Publication, error) {
	s.mu.Lock()
	s.publishes++
	block := s.publishing != nil
	s.mu.Unlock()
	if block {
		close(s.publishing)
		<-ctx.Done()
		close(s.canceled)
		<-s.release
		return liveinventory.Publication{}, ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return liveinventory.Publication{}, liveinventory.ErrUnavailable
	}
	s.snapshot = liveinventory.Snapshot{Sources: []liveinventory.Source{{Slot: 1, Incarnation: owner, Revision: revision, FormatVersion: 1, Status: "fresh", Remaining: 15 * time.Second, Payload: append([]byte(nil), payload...)}}}
	return liveinventory.Publication{Slot: 1, Incarnation: owner, Revision: revision}, nil
}

func (s *visibilityTestRepository) Snapshot(ctx context.Context, _ string) (liveinventory.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return liveinventory.Snapshot{}, ctx.Err()
	}
	if s.fail {
		return liveinventory.Snapshot{}, liveinventory.ErrUnavailable
	}
	return s.snapshot, nil
}

func (s *visibilityTestRepository) Expire(context.Context, string, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expires++
	return nil
}

func visibilityTestReplica(s liveinventory.Repository) *visibilityReplica {
	return &visibilityReplica{store: s, coordinator: leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{}), owner: visibilityTestOwner, scope: "test", log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestVisibilityReplica_PublicationAndReadShareOneTwoSecondBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repo := &visibilityLoadFixture{delayPublish: true}
		r := visibilityTestReplica(repo)
		start := time.Now()
		r.refresh(t.Context())
		if time.Since(start) != 2*time.Second || !repo.readExpired || r.cache.Load() != nil {
			t.Fatal("read received a second work budget after publication timeout")
		}
	})
}

func TestVisibilityReplica_UnknownAcknowledgmentReadsCommittedRemoteOnly(t *testing.T) {
	now := time.Now()
	remote := leglifecycle.VisibilitySource{CapturedAt: now, Observations: []leglifecycle.ObservationValue{{ID: 1, State: "unbridged", Call: leglifecycle.LiveCall{ALegID: "committed-remote", LiveFacts: leglifecycle.LiveFacts{StartedAt: now, Agent: "pi"}}}}}
	payload, err := encodeVisibility(t.Context(), remote, visibilityTestOwner, now)
	if err != nil {
		t.Fatal(err)
	}
	repo := &visibilityLoadFixture{publishErr: liveinventory.ErrUnavailable, snapshot: liveinventory.Snapshot{Sources: []liveinventory.Source{{Slot: 1, Incarnation: visibilityTestOwner, Revision: 4, FormatVersion: 1, Status: "fresh", Remaining: 15 * time.Second, Payload: payload}}}}
	r := visibilityTestReplica(repo)
	o := r.coordinator.ObserveLocalCall("must-not-fallback", leglifecycle.LiveFacts{StartedAt: now, Agent: "pi"})
	defer o.End()
	r.refresh(t.Context())
	view, err := (&Host{process: &ProcessServices{visibility: r}}).CallVisibility(t.Context(), true)
	if err != nil || view.Status != "partial" || len(view.Sources) != 1 || len(view.Sources[0].Observations) != 1 || view.Sources[0].Observations[0].Call.ALegID != "committed-remote" || view.Sources[0].Revision != 4 {
		t.Fatalf("unknown ack acknowledged local/uncommitted projection: %+v %v", view, err)
	}
	repo.snapshot.Sources[0].FormatVersion = 2
	r.refresh(t.Context())
	view, _ = r.view(t.Context())
	if view.Status != "unavailable" || view.Sources[0].Status != "invalid" || len(view.Sources[0].Observations) != 0 {
		t.Fatalf("unknown source format fabricated empty healthy source: %+v", view)
	}
}

func TestVisibilityReplica_OutageAgesPayloadAndMetadataWithoutSQL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := new(visibilityTestRepository)
		r := visibilityTestReplica(store)
		o := r.coordinator.ObserveLocalCall("active", leglifecycle.LiveFacts{StartedAt: time.Now(), Agent: "pi", Frontend: "openai", Principal: "alice", Credential: "key"})
		defer o.End()
		r.refresh(t.Context())
		v, err := r.view(t.Context())
		if err != nil || v.Status != "ok" || len(v.Sources) != 1 || len(v.Sources[0].Observations) != 1 {
			t.Fatalf("initial: %+v %v", v, err)
		}
		store.fail = true
		r.refresh(t.Context())
		// Keep now fixed; vary only elapsed cache age through the loaded timestamp.
		ageCache := func(d time.Duration) {
			cached := r.cache.Load()
			r.cache.Store(&visibilityCache{loaded: cached.loaded.Add(-d), sources: cached.sources, remaining: cached.remaining})
		}
		ageCache(6*time.Second + time.Millisecond)
		v, err = r.view(t.Context())
		if err != nil || v.Status != "partial" || v.Sources[0].Status != "stale" || !v.Sources[0].ActivityUnknown {
			t.Fatalf("stale outage: %+v %v", v, err)
		}
		ageCache(9 * time.Second)
		v, _ = r.view(t.Context())
		if v.Status != "unavailable" || v.Sources[0].Status != "expired" || len(v.Sources[0].Observations) != 0 {
			t.Fatalf("expired payload: %+v", v)
		}
		ageCache(45 * time.Second)
		v, _ = r.view(t.Context())
		if v.Status != "unavailable" || len(v.Sources) != 0 {
			t.Fatalf("expired metadata: %+v", v)
		}
		if store.publishes != 2 {
			t.Fatalf("reads triggered publication: %d", store.publishes)
		}
		store.fail = false
		r.refresh(t.Context())
		v, _ = r.view(t.Context())
		if v.Status != "ok" || len(v.Sources[0].Observations) != 1 {
			t.Fatalf("recovery: %+v", v)
		}
	})
}

func TestVisibilityReplica_CloseJoinsWorkerAndPreventsLateActivation(t *testing.T) {
	store := &visibilityTestRepository{publishing: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{})}
	r := visibilityTestReplica(store)
	r.start()
	r.start()
	select {
	case <-store.publishing:
	case <-time.After(5 * time.Second):
		t.Fatal("publisher did not enter")
	}
	storageClosed := make(chan struct{})
	ps := &ProcessServices{visibility: r, closers: []func() error{func() error {
		if store.expires != 1 {
			return errors.New("storage closed before replica expiry/join")
		}
		close(storageClosed)
		return nil
	}, r.Close}}
	done := make(chan struct{})
	go func() { _ = ps.Close(); close(done) }()
	select {
	case <-store.canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("close did not cancel")
	}
	select {
	case <-done:
		t.Fatal("close returned before publisher joined")
	default:
	}
	second := make(chan struct{})
	go func() { _ = ps.Close(); close(second) }()
	close(store.release)
	for _, d := range []chan struct{}{done, second} {
		select {
		case <-d:
		case <-time.After(5 * time.Second):
			t.Fatal("close did not join")
		}
	}
	select {
	case <-storageClosed:
	default:
		t.Fatal("process did not close borrowed storage after join")
	}
	r.start()
	if store.publishes != 1 || store.expires != 1 {
		t.Fatalf("start/close repeated work: %d/%d", store.publishes, store.expires)
	}
	other := visibilityTestReplica(new(visibilityTestRepository))
	_ = other.Close()
	other.start()
	if other.cancel != nil {
		t.Fatal("closed replica launched late")
	}
}

func TestVisibilityWire_FencedIdentityAndStrictBounds(t *testing.T) {
	now := time.Now()
	original := leglifecycle.VisibilitySource{ID: "local-base32-is-not-store-owner", CapturedAt: now, Truncated: true, ActivityUnknown: true, Observations: []leglifecycle.ObservationValue{{ID: 7, State: "ended", EndedAt: now, ExpiresAt: now.Add(10 * time.Second), ScopeRedacted: true, Redacted: true, Call: leglifecycle.LiveCall{ALegID: "a", LiveFacts: leglifecycle.LiveFacts{StartedAt: now, Agent: "pi", TenantKnown: true, DepartmentKnown: false}, BLegs: []leglifecycle.LiveBLeg{{ID: "b", Backend: "upstream", Model: "safe", State: "opened"}}}}}}
	payload, err := encodeVisibility(t.Context(), original, visibilityTestOwner, now)
	if err != nil {
		t.Fatal(err)
	}
	row := liveinventory.Source{Slot: 1, Incarnation: visibilityTestOwner, Revision: 3, FormatVersion: 1, Status: "fresh", Remaining: 15 * time.Second, Age: time.Second, Payload: payload}
	decoded, err := decodeVisibility(t.Context(), row, now)
	if err != nil {
		t.Fatal(err)
	}
	v := decoded.Observations[0]
	if decoded.ID != visibilityTestOwner || decoded.Revision != 3 || !decoded.Truncated || !decoded.ActivityUnknown || !v.ScopeRedacted || !v.Call.TenantKnown || v.Call.DepartmentKnown || v.ExpiresAt.After(now.Add(7*time.Second)) {
		t.Fatalf("fence/knownness/TTL: %+v %+v", decoded, v)
	}
	original.Observations[0].Call.BLegs[0].Model = "mutated"
	if decoded.Observations[0].Call.BLegs[0].Model != "safe" {
		t.Fatal("codec aliases producer")
	}
	tests := map[string][]byte{
		"identity":         []byte(strings.Replace(string(payload), visibilityTestOwner, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 1)),
		"version":          []byte(strings.Replace(string(payload), "\"Version\":1", "\"Version\":2", 1)),
		"duplicate":        []byte(strings.Replace(string(payload), "\"Unknown\":true", "\"Unknown\":true,\"Unknown\":false", 1)),
		"candidate-shadow": []byte(strings.Replace(string(payload), `"BLegs":[`, `"BLegs":[`+strings.Repeat(`{},`, 16)+`{}],"BLegs":[`, 1)),
		"null-flag":        []byte(strings.Replace(string(payload), "\"Unknown\":true", "\"Unknown\":null", 1)),
		"unknown-field":    []byte(strings.Replace(string(payload), "\"Unknown\":true", "\"Unknown\":true,\"RawUserAgent\":\"secret\"", 1)),
		"oversize":         []byte(strings.Repeat(" ", liveinventory.MaxPayload+1)),
	}
	var w visibilityWire
	if err := json.Unmarshal(payload, &w); err != nil {
		t.Fatal(err)
	}
	one := w.Values[0]
	w.Values = make([]visibilityWireValue, 1025)
	for i := range w.Values {
		w.Values[i] = one
		w.Values[i].Value.ID = uint64(i + 1)
	}
	tests["count"], _ = json.Marshal(w)
	w.Values = []visibilityWireValue{one}
	w.Values[0].Value.Call.BLegs = make([]leglifecycle.LiveBLeg, 17)
	tests["candidates"], _ = json.Marshal(w)
	for name, b := range tests {
		t.Run(name, func(t *testing.T) {
			row.Payload = b
			if _, err := decodeVisibility(t.Context(), row, now); !errors.Is(err, errVisibilityWire) {
				t.Fatalf("corrupt wire accepted: %v", err)
			}
		})
	}
}

func TestVisibilityWire_ConservativeRemainingTTLWithClockSkewAndTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		capture := time.Now()
		producerWall := capture.Add(24 * time.Hour)
		source := leglifecycle.VisibilitySource{CapturedAt: producerWall, Observations: []leglifecycle.ObservationValue{{ID: 1, State: "ended", EndedAt: producerWall, ExpiresAt: producerWall.Add(10 * time.Second), Call: leglifecycle.LiveCall{LiveFacts: leglifecycle.LiveFacts{StartedAt: producerWall, Agent: "unknown"}}}}}
		// Backdate the capture start to charge one second of capture delay.
		payload, err := encodeVisibility(t.Context(), source, visibilityTestOwner, capture.Add(-time.Second))
		if err != nil {
			t.Fatal(err)
		}
		// Fixed now plus older read anchors exercises transfer and cached-history age.
		readNow := time.Now()
		row := liveinventory.Source{Incarnation: visibilityTestOwner, Revision: 1, FormatVersion: 1, Status: "fresh", Age: 3 * time.Second, Remaining: 12 * time.Second, Payload: payload}
		early, err := decodeVisibility(t.Context(), row, readNow.Add(-2*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		r := visibilityTestReplica(new(visibilityTestRepository))
		r.cache.Store(&visibilityCache{loaded: readNow.Add(-2 * time.Second), sources: []leglifecycle.VisibilitySource{early}, remaining: []time.Duration{12 * time.Second}})
		v, _ := r.view(t.Context())
		if len(v.Sources[0].Observations) != 1 {
			t.Fatal("history expired too soon")
		}
		late, err := decodeVisibility(t.Context(), row, readNow.Add(-5*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		r.cache.Store(&visibilityCache{loaded: readNow.Add(-5 * time.Second), sources: []leglifecycle.VisibilitySource{late}, remaining: []time.Duration{12 * time.Second}})
		v, _ = r.view(t.Context())
		if len(v.Sources[0].Observations) != 0 {
			t.Fatal("history retention extended by remote wall clock or cache")
		}
	})
}

func TestVisibilityReplica_ViewDetachesNestedLegs(t *testing.T) {
	r := visibilityTestReplica(new(visibilityTestRepository))
	r.cache.Store(&visibilityCache{loaded: time.Now(), remaining: []time.Duration{15 * time.Second}, sources: []leglifecycle.VisibilitySource{{ID: "source", Status: "fresh", Observations: []leglifecycle.ObservationValue{{ID: 1, Call: leglifecycle.LiveCall{ALegID: "a", BLegs: []leglifecycle.LiveBLeg{{ID: "b", Backend: "original"}}}}}}}})
	first, err := r.view(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	first.Sources[0].Observations[0].Call.BLegs[0].Backend = "mutated-returned-copy"
	second, err := r.view(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := second.Sources[0].Observations[0].Call.BLegs[0].Backend; got != "original" {
		t.Fatalf("returned view aliases immutable cache: %q", got)
	}
}
