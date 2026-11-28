package observers

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/controlplane"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
)

type task3Sink struct {
	slog.Handler
	mu       sync.Mutex
	records  []slog.Record
	gate     <-chan struct{}
	warnings chan struct{}
}

func (*task3Sink) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn
}

func (s *task3Sink) Handle(_ context.Context, r slog.Record) error {
	s.mu.Lock()
	s.records = append(s.records, r.Clone())
	s.mu.Unlock()
	if r.Message == "optional_usage_unattempted_loss" {
		select {
		case s.warnings <- struct{}{}:
		default:
		}
	}
	if s.gate != nil {
		<-s.gate
	}
	return nil
}

func (s *task3Sink) snapshot() []slog.Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.records)
}

func task3Warning(t *testing.T, r slog.Record, want map[string]uint64) {
	t.Helper()
	if r.Level != slog.LevelWarn || r.Message != "optional_usage_unattempted_loss" {
		t.Error("loss notice is not the static safe warning")
	}
	got := map[string]uint64{}
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "closed", "queue_full", "event_too_large", "invalid_evidence", "drain_cutoff":
			if a.Value.Kind() != slog.KindUint64 {
				t.Error("loss warning contains a non-counter value")
				return true
			}
			if _, exists := got[a.Key]; exists {
				t.Error("loss warning duplicates a reason")
			}
			got[a.Key] = a.Value.Uint64()
		default:
			t.Error("loss warning contains an unexpected field")
		}
		return true
	})
	maps.DeleteFunc(got, func(_ string, n uint64) bool { return n == 0 })
	if !maps.Equal(got, want) {
		t.Errorf("warning reason totals: got %v want %v", got, want)
	}
}

func task3Invalid(t *testing.T, f *task2Fixture) {
	t.Helper()
	raw := task2Event(90)
	raw.TraceID = "bearer synthetic-task3-invalid"
	ev, err := f.normalizer.FromUsage(raw)
	if !errors.Is(err, controlplane.ErrUnsafeEvidence) {
		t.Fatal("fixture did not exercise stock normalization rejection")
	}
	task2Offer(t, f.q, ev, err, false)
}

func task3Offer(t *testing.T, f *task2Fixture, id int, want bool) {
	t.Helper()
	task2Offer(t, f.q, task2Normalize(t, f.normalizer, task2Event(id)), nil, want)
}

func task3Finish(t *testing.T, f *task2Fixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := f.q.drain(ctx); err != nil {
		t.Errorf("quiesced append drain did not join: %v", err)
	}
	if err := f.q.finishOptionalUsageDrain(ctx, false); err != nil {
		t.Errorf("quiesced reporter drain did not join: %v", err)
	}
}

func TestOptionalUsageLoss_MetricsOffReportsWhileAppendBlocked(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := task2Setup(t, false)
		sink := &task3Sink{Handler: slog.DiscardHandler, warnings: make(chan struct{}, 1)}
		f.q.enableOptionalUsageLossReporting(f.status, slog.New(sink), nil)
		defer func() {
			f.release()
			task3Finish(t, f)
		}()

		task3Offer(t, f, 0, true)
		if len(f.calls) != 1 {
			t.Fatal("fixture did not start the blocked append")
		}
		task3Invalid(t, f)
		select {
		case <-sink.warnings:
		default:
			t.Fatal("first metrics-off warning did not arrive while the append was blocked")
		}
		got := sink.snapshot()
		if len(got) != 1 {
			t.Fatalf("first metrics-off warning while append blocked: got %d, want 1", len(got))
		}
		task3Warning(t, got[0], map[string]uint64{"invalid_evidence": 1})
		if s := f.status.Snapshot(); s.State != cp.CapabilityDegraded || s.Reason == cp.ReasonNone {
			t.Error("loss did not degrade the existing capability status")
		}

		raw := task2Event(91)
		raw.FrontendID = strings.Repeat("x", task2EventCap+1)
		task2Offer(t, f.q, task2Normalize(t, f.normalizer, raw), nil, false)
		for id := 1; id < 16; id++ {
			task3Offer(t, f, id, true)
		}
		task3Offer(t, f, 92, false)
		task3Offer(t, f, 93, false)
		select {
		case <-sink.warnings:
			t.Fatal("burst bypassed one-second warning coalescing")
		case <-time.After(time.Second - time.Nanosecond):
		}
		select {
		case <-sink.warnings:
		case <-time.After(time.Second):
			t.Fatal("coalesced warning did not arrive while the append was blocked")
		}
		got = sink.snapshot()
		if len(got) != 2 {
			t.Errorf("coalesced cumulative warning while append blocked: got %d total warnings, want 2", len(got))
		} else {
			if got[1].Time.Sub(got[0].Time) < time.Second {
				t.Error("successive normal warnings were less than a second apart")
			}
			task3Warning(t, got[1], map[string]uint64{"invalid_evidence": 1, "event_too_large": 1, "queue_full": 2})
		}
		if len(f.calls) != 1 || f.calls[0].ctx.Err() != nil {
			t.Error("warning witness did not hold the independent append open")
		}
		s := f.q.stats()
		if s.retainedEvents != 16 || s.invalid != 1 || s.oversize != 1 || s.full != 2 || s.closed != 0 || s.abandoned != 0 {
			t.Errorf("stock queue loss partition changed: %+v", s)
		}
	})
}

func TestOptionalUsageLoss_BlockedWarningFencesJoinAndFlushesOnRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		warningGate, appendGate := make(chan struct{}), make(chan struct{})
		unblockWarning := sync.OnceFunc(func() { close(warningGate) })
		unblockAppend := sync.OnceFunc(func() { close(appendGate) })
		f := &task2Fixture{
			status:     controlplane.NewStatus(cp.CapabilityStatus{State: cp.CapabilityReady, RecordingPolicy: cp.RecordingBestEffort}),
			normalizer: task2Normalizer(),
		}
		store := task2Appender(func(ctx context.Context, ev cp.Event) (cp.RecordResult, error) {
			f.calls = append(f.calls, task2Append{ctx: ctx, ev: ev})
			if len(f.calls) == 2 {
				<-appendGate
				return cp.RecordResult{}, errors.New("synthetic-task3-ambiguous-append")
			}
			return cp.RecordResult{}, nil
		})
		f.q = newOptionalUsageQueue(controlplane.NewRecorderService(store, f.status, controlplane.RecorderConfig{Policy: cp.RecordingBestEffort}), f.status)
		sink := &task3Sink{Handler: slog.DiscardHandler, gate: warningGate}
		f.q.enableOptionalUsageLossReporting(f.status, slog.New(sink), nil)
		defer func() {
			unblockWarning()
			unblockAppend()
			task3Finish(t, f)
		}()

		task3Invalid(t, f)
		if got := sink.snapshot(); len(got) != 1 {
			t.Errorf("warning sink never entered before worker-progress check: got %d warnings, want 1", len(got))
		} else {
			task3Warning(t, got[0], map[string]uint64{"invalid_evidence": 1})
		}
		if f.status.Snapshot().State != cp.CapabilityDegraded {
			t.Error("blocked logger prevented status degradation")
		}
		task3Offer(t, f, 0, true)
		task3Offer(t, f, 1, true)
		task3Offer(t, f, 2, true)
		task3Offer(t, f, 3, true)
		if len(f.calls) != 2 {
			t.Fatalf("blocked warning stalled or widened append work: got %d attempts, want 2", len(f.calls))
		}

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		cutoff := make(chan error, 1)
		go func() { cutoff <- f.q.drain(ctx) }()
		synctest.Wait()
		task3Offer(t, f, 4, false)
		<-ctx.Done()
		synctest.Wait()
		select {
		case err := <-cutoff:
			if err == nil {
				t.Error("append cutoff succeeded while an append was still latched")
			}
		default:
			t.Fatal("append cutoff waited for blocked warning or append")
		}
		if f.calls[1].ctx.Err() == nil || f.q.stats().abandoned != 2 {
			t.Error("cutoff did not cancel the attempted append and count only its two pending siblings")
		}
		unblockAppend()
		synctest.Wait()
		select {
		case <-f.q.done:
		default:
			t.Fatal("append worker did not join independently of the blocked warning")
		}
		// Simulate one borrowed producer arriving after worker exit but before the final fence.
		task3Offer(t, f, 5, false)
		firstJoin := make(chan error, 1)
		go func() { firstJoin <- f.q.finishOptionalUsageDrain(ctx, false) }()
		synctest.Wait()
		select {
		case err := <-firstJoin:
			if err == nil {
				t.Error("joined close succeeded with warning sink still blocked")
			}
		default:
			t.Error("joined close did not return at the expired deadline")
		}

		retryCtx, retryCancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer retryCancel()
		retry := make(chan error, 1)
		go func() { retry <- f.q.finishOptionalUsageDrain(retryCtx, true) }()
		synctest.Wait()
		returnedEarly := false
		select {
		case <-retry:
			t.Error("retry returned before the original warning sink was released")
			returnedEarly = true
		default:
		}
		if len(sink.snapshot()) > 1 {
			t.Error("shutdown or retry invoked a second warning before the original returned")
		}
		unblockWarning()
		if !returnedEarly {
			if err := <-retry; err != nil {
				t.Errorf("retry did not join released reporter: %v", err)
			}
		}
		got := sink.snapshot()
		if len(got) != 2 {
			t.Errorf("retry did not flush final cumulative warning exactly once: got %d warnings, want 2", len(got))
		} else {
			task3Warning(t, got[1], map[string]uint64{"invalid_evidence": 1, "closed": 2, "drain_cutoff": 2})
		}
		task3Finish(t, f)
		if len(sink.snapshot()) != len(got) || len(f.calls) != 2 {
			t.Error("idempotent close retried a report or append")
		}
		task2WantStats(t, f.q, optionalUsageQueueStats{invalid: 1, closed: 2, abandoned: 2})
	})
}

func TestOptionalUsageLoss_MetricWithoutWarningExcludesAttemptedFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := task2Setup(t, false)
		var mu sync.Mutex
		got := map[string]uint64{}
		f.q.enableOptionalUsageLossReporting(f.status, slog.New(slog.DiscardHandler), func(reason string, delta uint64) {
			mu.Lock()
			defer mu.Unlock()
			got[reason] += delta
		})
		defer func() {
			f.release()
			task3Finish(t, f)
		}()
		task3Offer(t, f, 0, true)
		task3Invalid(t, f)
		if f.status.Snapshot().State != cp.CapabilityDegraded {
			t.Error("loss did not degrade status with the warning sink disabled")
		}
		f.release()
		if err := f.q.drain(context.Background()); err != nil {
			t.Fatalf("stock append join failed: %v", err)
		}
		if s := f.status.Snapshot(); s.State != cp.CapabilityDegraded || s.Reason != cp.ReasonRecordingFailure {
			t.Error("ambiguous append no longer leaves stock recording-failure degradation")
		}
		task3Offer(t, f, 1, false)
		task3Finish(t, f)
		task3Finish(t, f)
		mu.Lock()
		counts := maps.Clone(got)
		mu.Unlock()
		if !maps.Equal(counts, map[string]uint64{"invalid_evidence": 1, "closed": 1}) {
			t.Errorf("metrics-only reason totals did not match two unattempted losses and exclude the append failure: invalid=%d closed=%d series=%d", counts["invalid_evidence"], counts["closed"], len(counts))
		}
		if len(f.calls) != 1 {
			t.Errorf("ambiguous append retried or closed event attempted: got %d calls, want 1", len(f.calls))
		}
		task2WantStats(t, f.q, optionalUsageQueueStats{invalid: 1, closed: 1})
	})
}

type optionalUsagePanicSink struct {
	*task3Sink
	panicOn string
}

func (s *optionalUsagePanicSink) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == s.panicOn {
		s.panicOn = ""
		panic("synthetic optional usage log panic")
	}
	return s.task3Sink.Handle(ctx, record)
}

func TestOptionalUsageLoss_CallbackPanicsDoNotStopReporting(t *testing.T) {
	for _, callback := range []string{"warning", "metric"} {
		t.Run(callback, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := task2Setup(t, false)
				sink := &optionalUsagePanicSink{
					task3Sink: &task3Sink{Handler: slog.DiscardHandler, warnings: make(chan struct{}, 1)},
				}
				if callback == "warning" {
					sink.panicOn = "optional_usage_unattempted_loss"
				}
				totals := map[string]uint64{}
				f.q.enableOptionalUsageLossReporting(f.status, slog.New(sink), func(reason string, count uint64) {
					totals[reason] += count
					if callback == "metric" && totals[reason] == 1 {
						panic("synthetic optional usage metric panic after delivery")
					}
				})
				task3Invalid(t, f)
				select {
				case <-sink.warnings:
				default:
				}
				task3Invalid(t, f)
				select {
				case <-sink.warnings:
				case <-time.After(2 * time.Second):
					t.Error("reporter did not deliver a warning after a callback panic")
				}
				task3Offer(t, f, 1, true)
				f.release()
				task3Finish(t, f)

				if !maps.Equal(totals, map[string]uint64{"invalid_evidence": 2}) {
					t.Errorf("metric total after recovered callback: %v", totals)
				}
				records := sink.snapshot()
				if len(records) == 0 {
					t.Fatal("reporter did not reach the healthy warning")
				}
				task3Warning(t, records[len(records)-1], map[string]uint64{"invalid_evidence": 2})
				if len(f.calls) != 1 {
					t.Errorf("append attempts after reporter panic: %d", len(f.calls))
				}
				task2WantStats(t, f.q, optionalUsageQueueStats{invalid: 2})
			})
		})
	}
}

func (*optionalUsagePanicSink) Enabled(context.Context, slog.Level) bool { return true }

func TestOptionalUsageService_StartupNoticePanicKeepsOwnedService(t *testing.T) {
	status := controlplane.NewStatus(cp.CapabilityStatus{State: cp.CapabilityReady, RecordingPolicy: cp.RecordingBestEffort})
	appended := make(chan string, 1)
	store := task2Appender(func(_ context.Context, event cp.Event) (cp.RecordResult, error) {
		appended <- event.SourceEventKey
		return cp.RecordResult{}, nil
	})
	recorder := controlplane.NewRecorderService(store, status, controlplane.RecorderConfig{Policy: cp.RecordingBestEffort})
	sink := &optionalUsagePanicSink{
		task3Sink: &task3Sink{Handler: slog.DiscardHandler},
		panicOn:   "optional_usage_async_active",
	}
	var service *OptionalUsageService
	if err := safety.Call(safety.BoundaryWorker, "test_optional_usage_startup", func() error {
		service = StartOptionalUsageService(t.Context(), recorder, status, slog.New(sink), nil)
		return nil
	}); err != nil {
		t.Fatalf("optional startup should return an owned service despite the notice panic: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	defer func() {
		if err := service.Drain(ctx); err != nil {
			t.Errorf("drain service after startup notice panic: %v", err)
		}
	}()
	event := task2Normalize(t, task2Normalizer(), task2Event(1))
	if !service.Offer(event, nil) {
		t.Fatal("service refused optional work after startup notice panic")
	}
	select {
	case key := <-appended:
		if key != event.SourceEventKey {
			t.Fatalf("appended key: %q", key)
		}
	case <-ctx.Done():
		t.Fatal("optional worker did not deliver admitted event")
	}
	if got := status.Snapshot(); got.State != cp.CapabilityDegraded || got.Reason != cp.ReasonRecordingFailure {
		t.Fatalf("startup notice panic status: %+v", got)
	}
}
