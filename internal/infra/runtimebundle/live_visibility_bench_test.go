package runtimebundle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/infra/liveinventory"
)

type visibilityLoadFixture struct {
	snapshot     liveinventory.Snapshot
	publishErr   error
	delayPublish bool
	readExpired  bool
}

func (s *visibilityLoadFixture) Publish(ctx context.Context, _ string, _ string, _ int64, _ []byte) (liveinventory.Publication, error) {
	if s.delayPublish {
		<-ctx.Done()
		return liveinventory.Publication{}, ctx.Err()
	}
	return liveinventory.Publication{}, s.publishErr
}

func (s *visibilityLoadFixture) Snapshot(ctx context.Context, _ string) (liveinventory.Snapshot, error) {
	if ctx.Err() != nil {
		s.readExpired = true
		return liveinventory.Snapshot{}, ctx.Err()
	}
	return s.snapshot, nil
}
func (s *visibilityLoadFixture) Expire(context.Context, string, string) error { return nil }

// Diagnostic only: a full 64 MiB input, not a latency or heap SLO gate. Whitespace
// fills unused wire capacity; decoded values have actual escaping-heavy safe facts.
func BenchmarkVisibility64MiBDecodeAndTick(b *testing.B) {
	now := time.Now()
	fixture := new(visibilityLoadFixture)
	rawBytes := 0
	for slot := 1; slot <= 64; slot++ {
		owner := fmt.Sprintf("%032x", slot)
		w := visibilityWire{Version: 1, Source: owner, Values: make([]visibilityWireValue, 260)}
		for i := range w.Values {
			w.Values[i] = visibilityWireValue{Value: leglifecycle.ObservationValue{ID: uint64(i + 1), State: "unbridged", Call: leglifecycle.LiveCall{ALegID: fmt.Sprint(i), LiveFacts: leglifecycle.LiveFacts{StartedAt: now, Frontend: "openai", Agent: "pi", Principal: strings.Repeat("<", 512), Credential: "stable-id"}}}}
		}
		payload, err := json.Marshal(w)
		if err != nil || len(payload) > liveinventory.MaxPayload {
			b.Fatal("fixture exceeds source bound")
		}
		payload = append(bytes.Repeat([]byte(" "), liveinventory.MaxPayload-len(payload)), payload...)
		rawBytes += len(payload)
		fixture.snapshot.Sources = append(fixture.snapshot.Sources, liveinventory.Source{Slot: slot, Incarnation: owner, Revision: 1, FormatVersion: 1, Status: "fresh", Remaining: 15 * time.Second, Payload: payload})
	}
	b.ReportAllocs()
	for b.Loop() {
		stop, joined := make(chan struct{}), make(chan struct{})
		var peak uint64
		go func() {
			defer close(joined)
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for {
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				peak = max(peak, m.HeapAlloc)
				select {
				case <-stop:
					return
				case <-ticker.C:
				}
			}
		}()
		start := time.Now()
		next := &visibilityCache{loaded: start}
		for _, row := range fixture.snapshot.Sources {
			decoded, err := decodeVisibility(b.Context(), row, start)
			if err != nil {
				b.Fatal(err)
			}
			next.sources = append(next.sources, decoded)
			next.remaining = append(next.remaining, row.Remaining)
		}
		decodeTime := time.Since(start)
		r := visibilityTestReplica(fixture)
		r.cache.Store(next)
		// Representative same-generation admitted readers, NOT 32 distinct pinned generations.
		var readers sync.WaitGroup
		readers.Add(32)
		failures := make(chan error, 32)
		for range 32 {
			go func() {
				defer readers.Done()
				view, err := r.view(b.Context())
				if err != nil || len(view.Sources) != 64 {
					failures <- fmt.Errorf("bounded reader failed")
				}
			}()
		}
		readers.Wait()
		close(failures)
		for err := range failures {
			b.Fatal(err)
		}
		r.cache.Store(nil)
		tickStart := time.Now()
		r.refresh(b.Context())
		tickTime := time.Since(tickStart)
		completed := 0
		if cache := r.cache.Load(); cache != nil {
			completed = len(cache.sources)
		}
		close(stop)
		<-joined
		b.ReportMetric(float64(rawBytes), "raw-B")
		b.ReportMetric(float64(peak), "sampled-peak-heap-B")
		b.ReportMetric(float64(decodeTime.Microseconds()), "full-decode-us")
		b.ReportMetric(float64(tickTime.Microseconds()), "tick-us")
		b.ReportMetric(float64(completed), "tick-sources")
		runtime.KeepAlive(next)
		runtime.KeepAlive(fixture)
	}
}

func BenchmarkVisibilityCapture1024(b *testing.B) {
	c := leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{})
	for i := range 1024 {
		c.ObserveLocalCall(fmt.Sprint(i), leglifecycle.LiveFacts{StartedAt: time.Now(), Frontend: "openai", Principal: "alice", Credential: "key", Agent: "pi"})
	}
	probe, waited, joined := make(chan struct{}), make(chan time.Duration), make(chan struct{})
	go func() {
		defer close(joined)
		for range probe {
			start := time.Now()
			_ = c.Snapshot()
			wait := time.Since(start)
			waited <- wait
		}
	}()
	b.ReportAllocs()
	var captureTime, maxWait time.Duration
	for b.Loop() {
		probe <- struct{}{}
		start := time.Now()
		v, err := c.Visibility(b.Context())
		captureTime = time.Since(start)
		maxWait = max(maxWait, <-waited)
		if err != nil || len(v.Sources[0].Observations) != 1024 {
			b.Fatal("capture lost bounded active inventory")
		}
	}
	close(probe)
	<-joined
	b.ReportMetric(float64(captureTime.Microseconds()), "capture-us")
	b.ReportMetric(float64(maxWait.Microseconds()), "sampled-control-snapshot-latency-us")
}
