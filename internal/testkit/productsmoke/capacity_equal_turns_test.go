//go:build productsmoke

package productsmoke

import (
	"crypto/sha256"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
)

type capacityTestTransport func(*http.Request) (*http.Response, error)

func (f capacityTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCapacityEqualTurnsReplayAcrossPhasesAndFailure(t *testing.T) {
	for _, workload := range []string{capacity.CapacityWorkloadCold, capacity.CapacityWorkloadSession} {
		t.Run(workload, func(t *testing.T) {
			plan := sessionTestPlan("openai-legacy")
			if workload == capacity.CapacityWorkloadCold {
				plan.Workload, plan.Session = workload, nil
				other := plan.Shapes[0]
				other.Name, other.BodyBytes = "large", 8192
				plan.Shapes = append(plan.Shapes, other)
				plan.Mix = append(plan.Mix, capacity.CapacityMix{Shape: other.Name, Weight: 1})
			}
			plan.Load.TurnsPerWorker = 12
			plan.Load.WarmupSeconds = 0
			const concurrency = 3
			var reference map[[32]byte]int
			var referenceSamples map[capacitySampleKey]capacityControlSample
			for _, phase := range []struct{ direct, fail bool }{{}, {direct: true}, {fail: true}} {
				client := newCapacityClient(t, plan, "http://capacity.invalid", concurrency, phase.direct, 1)
				var mu sync.Mutex
				bodies := map[[32]byte]int{}
				calls := 0
				client.http = &http.Client{Transport: capacityTestTransport(func(r *http.Request) (*http.Response, error) {
					raw, err := io.ReadAll(r.Body)
					_ = r.Body.Close()
					if err != nil {
						return nil, err
					}
					mu.Lock()
					bodies[sha256.Sum256(raw)]++
					calls++
					fail := phase.fail && calls == 1
					mu.Unlock()
					if fail {
						return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("failed"))}, nil
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))}, nil
				})}
				start := time.Now()
				agg := newCapacityAggregator(concurrency, client.phase, start, plan, nil)
				upstream := &capacityUpstream{}
				runCapacityPhase(t, nil, client, upstream, plan, concurrency, 5, true, false, agg)
				elapsed := time.Since(start)
				result := agg.finish(elapsed, upstream.Snapshot(), nil, nil)
				wantCompleted := 36
				if phase.fail {
					wantCompleted--
				}
				if calls != 36 || result.Requests != 36 || result.Completed != wantCompleted || result.Errors != 36-wantCompleted {
					t.Fatalf("phase %+v: calls=%d requests=%d completed=%d errors=%d", phase, calls, result.Requests, result.Completed, result.Errors)
				}
				if elapsed >= 5*time.Second {
					t.Fatal("fixed work waited for issuance deadline")
				}
				if reference == nil {
					reference = bodies
					referenceSamples = agg.ttftByKey
				} else {
					if !reflect.DeepEqual(bodies, reference) {
						t.Fatal("request bodies changed across phases/failure")
					}
					pairs, mismatches, _ := capacityPairedTTFT(referenceSamples, agg.ttftByKey)
					if len(pairs) != wantCompleted || mismatches != 0 {
						t.Fatalf("phase %+v pairs=%d mismatches=%d", phase, len(pairs), mismatches)
					}
				}
				for worker := range concurrency {
					for seq := range 12 {
						if _, ok := agg.ttftByKey[capacitySampleKey{Worker: worker, Seq: seq}]; !ok && !phase.fail {
							t.Fatalf("missing worker=%d seq=%d", worker, seq)
						}
					}
				}
				if workload == capacity.CapacityWorkloadSession && (result.Session == nil || result.Session.Starts <= concurrency || result.Session.Resets == 0 || result.Session.Turns != 36) {
					t.Fatalf("missing session starts/resets: %+v", result.Session)
				}
			}
		})
	}
}

func TestCapacityEqualTurnsWaitsForUpstreamDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := capacity.MinimalCapacityPlan()
		plan.Load.TurnsPerWorker = 1
		upstream := &capacityUpstream{}
		client := newCapacityClient(t, &plan, "http://capacity.invalid", 1, false, 1)
		client.http = &http.Client{Transport: capacityTestTransport(func(r *http.Request) (*http.Response, error) {
			_ = r.Body.Close()
			upstream.active.Add(1)
			go func() {
				<-time.After(100 * time.Millisecond)
				upstream.active.Add(-1)
			}()
			<-time.After(time.Millisecond)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))}, nil
		})}
		start := time.Now()
		agg := newCapacityAggregator(1, client.phase, start, &plan, nil)
		runCapacityPhase(t, nil, client, upstream, &plan, 1, 5, true, false, agg)
		if elapsed := time.Since(start); elapsed < 100*time.Millisecond || elapsed >= time.Second || upstream.active.Load() != 0 || agg.completed != 1 {
			t.Fatalf("phase omitted drain or waited for full deadline: elapsed=%v active=%d completed=%d", elapsed, upstream.active.Load(), agg.completed)
		}
	})
}

func TestCapacityEqualTurnsDeadlineDoesNotClaimPartialWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := capacity.MinimalCapacityPlan()
		plan.Load.TurnsPerWorker = 3
		plan.Load.DurationSeconds = 1
		plan.Load.DrainSeconds = 1
		client := newCapacityClient(t, &plan, "http://capacity.invalid", 1, false, 1)
		client.http = &http.Client{Transport: capacityTestTransport(func(r *http.Request) (*http.Response, error) {
			defer func() {
				if err := r.Body.Close(); err != nil {
					t.Errorf("close timed-out request body: %v", err)
				}
			}()
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		start := time.Now()
		agg := newCapacityAggregator(1, client.phase, start, &plan, nil)
		upstream := &capacityUpstream{}
		runCapacityPhase(t, nil, client, upstream, &plan, 1, plan.Load.DurationSeconds, true, false, agg)
		result := agg.finish(time.Since(start), upstream.Snapshot(), nil, nil)
		if result.Requests != 1 || result.Completed != 0 || result.Errors != 1 || result.ErrorClasses["timeout"] != 1 {
			t.Fatalf("timed-out turn was not accounted for: %+v", result)
		}
		if elapsed := time.Since(start); elapsed != 2*time.Second {
			t.Fatalf("deadline and drain elapsed %v, want 2s", elapsed)
		}
	})
}
