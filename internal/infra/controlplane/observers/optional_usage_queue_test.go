package observers

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/controlplane"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/usage"
)

const task2EventCap = 64 << 10

type task2Appender func(context.Context, cp.Event) (cp.RecordResult, error)

func (f task2Appender) Append(ctx context.Context, ev cp.Event) (cp.RecordResult, error) {
	return f(ctx, ev)
}

type task2Clock time.Time

func (c task2Clock) Now() time.Time { return time.Time(c) }

func task2Normalizer() *controlplane.Normalizer {
	return controlplane.NewNormalizer(task2Clock(time.Unix(800, 0).UTC()), cp.SourceRef{Name: strings.Clone("stock-observer"), Version: strings.Clone("v1")}, nil)
}

func task2Event(n int) usage.Event {
	return usage.Event{
		TraceID: fmt.Sprintf("trace-%02d", n), ALegID: strings.Clone("a-leg"), BLegID: strings.Clone("b-leg"),
		SessionID: strings.Clone("session"), FrontendID: strings.Clone("frontend"), BackendID: strings.Clone("backend"), Model: strings.Clone("model"),
		AttemptSeq: 1, RecordedAt: time.Unix(700, 0).UTC(), InputTokens: 17, OutputTokens: 3,
		Currency: strings.Clone("USD"), CostSource: strings.Clone("provider"), CostNanoUnits: 1300,
		RawUsageJSON: `{"ignored":"raw-only-sentinel"}`,
		Scope: scope.PrincipalScopeView{
			SubjectKind: scope.SubjectHuman, Origin: scope.OriginClient,
			PrincipalID: scope.Known(strings.Clone("principal")), CredentialID: scope.Known(""),
			TenantID: scope.Known(strings.Clone("tenant")), WorkspaceID: scope.Known(strings.Clone("workspace")),
			DisplayName: scope.Known(strings.Clone("display")), AuthMethod: scope.Known(strings.Clone("local")),
			Roles:        []string{strings.Clone("reader")},
			SafeClaims:   map[string]string{strings.Clone("claim-key"): strings.Clone("claim-value")},
			PolicyLabels: map[string]string{strings.Clone("label-key"): strings.Clone("label-value")},
		},
	}
}

func task2Normalize(t *testing.T, n *controlplane.Normalizer, ev usage.Event) cp.Event {
	t.Helper()
	v, err := n.FromUsage(ev)
	if err != nil {
		t.Fatalf("stock normalization failed: %v", err)
	}
	return v
}

type task2Append struct {
	ctx     context.Context
	ev      cp.Event
	started time.Time
}

// task2Fixture is shared between the test goroutine and the queue's append
// worker. calls is appended by the worker (and, in the loss tests, by an
// appender the test installs) while the test asserts on it, so every access
// goes through the accessors below instead of touching the slice directly.
type task2Fixture struct {
	q          *optionalUsageQueue
	status     *controlplane.Status
	normalizer *controlplane.Normalizer
	callsMu    sync.Mutex
	calls      []task2Append
	release    func()
}

// recordCall stores one observed append attempt.
func (f *task2Fixture) recordCall(ctx context.Context, ev cp.Event) {
	f.callsMu.Lock()
	defer f.callsMu.Unlock()
	f.calls = append(f.calls, task2Append{ctx: ctx, ev: ev, started: time.Now()})
}

// callCount reports how many append attempts have been observed.
func (f *task2Fixture) callCount() int {
	f.callsMu.Lock()
	defer f.callsMu.Unlock()
	return len(f.calls)
}

// callAt returns the append attempt at index i.
func (f *task2Fixture) callAt(t *testing.T, i int) task2Append {
	t.Helper()
	f.callsMu.Lock()
	defer f.callsMu.Unlock()
	if i < 0 || i >= len(f.calls) {
		t.Fatalf("append attempt index %d out of range: %d recorded", i, len(f.calls))
	}
	return f.calls[i]
}

// callsSnapshot copies the observed append attempts for range assertions.
func (f *task2Fixture) callsSnapshot() []task2Append {
	f.callsMu.Lock()
	defer f.callsMu.Unlock()
	return append([]task2Append(nil), f.calls...)
}

// Events and call metadata are sampled only after synctest.Wait or worker join.
// The first append may observe cancellation while retaining its latch, or return
// its ambiguous result as soon as the independent append deadline expires.
func task2Setup(t *testing.T, waitForDeadline bool) *task2Fixture {
	t.Helper()
	gate := make(chan struct{})
	f := &task2Fixture{normalizer: task2Normalizer(), release: sync.OnceFunc(func() { close(gate) })}
	store := task2Appender(func(ctx context.Context, ev cp.Event) (cp.RecordResult, error) {
		f.callsMu.Lock()
		first := len(f.calls) == 0
		f.calls = append(f.calls, task2Append{ctx: ctx, ev: ev, started: time.Now()})
		f.callsMu.Unlock()
		if first {
			if waitForDeadline {
				select {
				case <-ctx.Done():
				case <-gate:
				}
			} else {
				<-gate
			}
			return cp.RecordResult{}, errors.New("synthetic ambiguous append outcome")
		}
		return cp.RecordResult{}, nil
	})
	f.status = controlplane.NewStatus(cp.CapabilityStatus{State: cp.CapabilityReady, RecordingPolicy: cp.RecordingBestEffort})
	f.q = newOptionalUsageQueue(controlplane.NewRecorderService(store, f.status, controlplane.RecorderConfig{Policy: cp.RecordingBestEffort}), f.status)
	t.Cleanup(func() {
		f.release()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = f.q.drain(ctx)
	})
	return f
}

func task2Offer(t *testing.T, q *optionalUsageQueue, ev cp.Event, normalizeErr error, want bool) {
	t.Helper()
	result := make(chan bool, 1)
	go func() { result <- q.offer(ev, normalizeErr) }()
	synctest.Wait()
	select {
	case got := <-result:
		if got != want {
			t.Errorf("offer accepted=%t want=%t", got, want)
		}
	default:
		t.Fatal("offer did not return while the store was blocked")
	}
}

func task2WantStats(t *testing.T, q *optionalUsageQueue, want optionalUsageQueueStats) {
	t.Helper()
	if got := q.stats(); got != want {
		t.Errorf("queue accounting: got %+v want %+v", got, want)
	}
}

// task2Inspect is a test oracle over the normalized shape, not the queue's
// accounting code. It measures all logical string values, including map keys,
// and rejects reference kinds not understood by the fixture. The paired form
// also checks backing identities without mutating string memory.
func task2Inspect(t *testing.T, path string, src, owned reflect.Value) int {
	t.Helper()
	if src.Type() == reflect.TypeFor[time.Time]() {
		return 0
	}
	checkBacking := func() {
		if owned.IsValid() && src.Pointer() == owned.Pointer() {
			t.Errorf("%s still aliases source backing", path)
		}
	}
	inspect := func(name string, a reflect.Value, b func() reflect.Value) int {
		var dst reflect.Value
		if owned.IsValid() {
			dst = b()
		}
		return task2Inspect(t, path+"."+name, a, dst)
	}
	switch src.Kind() {
	case reflect.String:
		if src.Len() != 0 && src.Type() == reflect.TypeFor[string]() {
			checkBacking()
		}
		return src.Len()
	case reflect.Struct:
		n := 0
		for i := range src.NumField() {
			n += inspect(src.Type().Field(i).Name, src.Field(i), func() reflect.Value { return owned.Field(i) })
		}
		return n
	case reflect.Interface:
		if src.Type() != reflect.TypeFor[cp.EventDetail]() {
			t.Fatalf("%s: unexpected interface %s", path, src.Type())
		}
		if !src.IsNil() {
			return inspect("detail", src.Elem(), owned.Elem)
		}
	case reflect.Pointer:
		if src.Type() != reflect.TypeFor[*cp.UsageDetail]() {
			t.Fatalf("%s: unexpected pointer %s", path, src.Type())
		}
		if !src.IsNil() {
			checkBacking()
			return inspect("value", src.Elem(), owned.Elem)
		}
	case reflect.Slice:
		if src.Type() != reflect.TypeFor[[]string]() {
			t.Fatalf("%s: unexpected slice %s", path, src.Type())
		}
		n := 0
		if src.Len() != 0 {
			checkBacking()
		}
		for i := range src.Len() {
			n += inspect("entry", src.Index(i), func() reflect.Value { return owned.Index(i) })
		}
		return n
	case reflect.Map:
		if src.Type() != reflect.TypeFor[map[string]string]() {
			t.Fatalf("%s: unexpected map %s", path, src.Type())
		}
		n := 0
		if src.Len() != 0 {
			checkBacking()
		}
		for _, key := range src.MapKeys() {
			n += inspect("key", key, func() reflect.Value {
				for _, k := range owned.MapKeys() {
					if k.String() == key.String() {
						return k
					}
				}
				return reflect.Value{}
			})
			n += inspect("value", src.MapIndex(key), func() reflect.Value { return owned.MapIndex(key) })
		}
		return n
	case reflect.Bool, reflect.Int, reflect.Int64:
	default:
		t.Fatalf("%s: unaccounted normalized field type %s", path, src.Type())
	}
	return 0
}

func task2Bytes(t *testing.T, ev cp.Event) int {
	t.Helper()
	return task2Inspect(t, "event", reflect.ValueOf(ev), reflect.Value{})
}

func TestOptionalUsageQueue_OwnsNormalizedEvent(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := task2Setup(t, false)
		seed := task2Normalize(t, f.normalizer, task2Event(0))
		if !seed.Scope.CredentialID.IsKnownEmpty() || !seed.Scope.OrganizationID.IsUnknown() ||
			seed.SourceEventKey != "usage:trace-00:session:b-leg:1:provider" ||
			!seed.OccurredAt.Equal(time.Unix(700, 0)) || !seed.RecordedAt.Equal(time.Unix(800, 0)) {
			t.Fatal("stock normalization fixture lost its scope, identity or timestamp discriminator")
		}
		task2Offer(t, f.q, seed, nil, true)
		if f.callCount() != 1 {
			t.Fatalf("first accepted event append attempts=%d, want 1", f.callCount())
		}
		if got := f.callAt(t, 0).ev; !reflect.DeepEqual(got, seed) {
			t.Fatal("first append changed normalized evidence")
		} else {
			task2Inspect(t, "event", reflect.ValueOf(seed), reflect.ValueOf(got))
		}
		raw := task2Event(1)
		src := task2Normalize(t, f.normalizer, raw)
		want := task2Normalize(t, f.normalizer, task2Event(1))
		task2Offer(t, f.q, src, nil, true)
		task2WantStats(t, f.q, optionalUsageQueueStats{retainedEvents: 2, retainedBytes: task2Bytes(t, seed) + task2Bytes(t, src)})
		raw.Scope.Roles[0] = "changed-raw"
		raw.Scope.SafeClaims["claim-key"] = "changed-raw"
		src.Scope.Principal.Roles[0] = "changed-normalized"
		src.Scope.Principal.SafeClaims["claim-key"] = "changed-normalized"
		delete(src.Scope.Principal.PolicyLabels, "label-key")
		src.Usage().InputTokens++
		f.release()
		if err := f.q.drain(context.Background()); err != nil {
			t.Fatal(err)
		}
		if f.callCount() != 2 || !reflect.DeepEqual(f.callAt(t, 1).ev, want) {
			t.Fatalf("queued evidence changed after source mutation or did not append once; attempts=%d", f.callCount())
		}
		task2WantStats(t, f.q, optionalUsageQueueStats{})
	})
}

func TestOptionalUsageQueue_BoundsAndFIFO(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := task2Setup(t, false)
		large := func(i, size int) cp.Event {
			raw := task2Event(i)
			raw.FrontendID = ""
			minimal := task2Normalize(t, f.normalizer, raw)
			raw.FrontendID = strings.Repeat("x", size-task2Bytes(t, minimal))
			return task2Normalize(t, f.normalizer, raw)
		}
		invalid := task2Event(90)
		invalid.TraceID = "bearer synthetic-invalid"
		ev, err := f.normalizer.FromUsage(invalid)
		if !errors.Is(err, controlplane.ErrUnsafeEvidence) {
			t.Fatalf("normalization discriminator: %v", err)
		}
		task2Offer(t, f.q, ev, err, false)
		task2Offer(t, f.q, large(91, task2EventCap+1), nil, false)
		drops := optionalUsageQueueStats{invalid: 1, oversize: 1}
		task2WantStats(t, f.q, drops)
		if f.callCount() != 0 {
			t.Fatal("rejected event attempted append")
		}
		var want []string
		for i := range 16 {
			ev := large(i, task2EventCap)
			want = append(want, ev.SourceEventKey)
			task2Offer(t, f.q, ev, nil, true)
		}
		task2Offer(t, f.q, task2Normalize(t, f.normalizer, task2Event(92)), nil, false)
		if f.callCount() != 1 {
			t.Errorf("while store blocked, append attempts=%d want 1", f.callCount())
		}
		task2WantStats(t, f.q, optionalUsageQueueStats{retainedEvents: 16, retainedBytes: 1 << 20, invalid: 1, oversize: 1, full: 1})
		f.release()
		if err := f.q.drain(context.Background()); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, call := range f.callsSnapshot() {
			got = append(got, call.ev.SourceEventKey)
		}
		if !slices.Equal(got, want) {
			t.Errorf("append order/retry: got %v want %v", got, want)
		}
		task2WantStats(t, f.q, optionalUsageQueueStats{invalid: 1, oversize: 1, full: 1})
		if status := f.status.Snapshot(); status.State != cp.CapabilityDegraded || status.Reason != cp.ReasonRecordingFailure {
			t.Errorf("ambiguous append lost stock failure status: %+v", status)
		}
	})
}

func TestOptionalUsageQueue_AppendDeadlineDoesNotRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := task2Setup(t, true)
		a := task2Normalize(t, f.normalizer, task2Event(0))
		b := task2Normalize(t, f.normalizer, task2Event(1))
		task2Offer(t, f.q, a, nil, true)
		task2Offer(t, f.q, b, nil, true)
		if f.callCount() != 1 {
			t.Fatalf("before append deadline got %d attempts, want 1", f.callCount())
		}
		first := f.callAt(t, 0)
		if dl, ok := first.ctx.Deadline(); !ok || dl.Sub(first.started) != 5*time.Second {
			t.Fatalf("first append has wrong deadline: %v present=%t", dl, ok)
		}
		<-first.ctx.Done()
		synctest.Wait()
		if f.callCount() != 2 || f.callAt(t, 1).ev.SourceEventKey != b.SourceEventKey || !errors.Is(first.ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("timed out append retried, did not expire, or blocked next event; attempts=%d err=%v", f.callCount(), first.ctx.Err())
		}
		second := f.callAt(t, 1)
		if dl, ok := second.ctx.Deadline(); !ok || dl.Sub(second.started) != 5*time.Second {
			t.Errorf("next append did not get an independent deadline: %v present=%t", dl, ok)
		}
		if err := f.q.drain(context.Background()); err != nil {
			t.Fatal(err)
		}
		task2WantStats(t, f.q, optionalUsageQueueStats{})
	})
}

func TestOptionalUsageQueue_DrainCutoffAndRetry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		limit time.Duration
	}{
		{"host_deadline", 2 * time.Second},
		{"service_limit", 6 * time.Second},
		{"host_cancel", time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				f := task2Setup(t, false)
				first := task2Normalize(t, f.normalizer, task2Event(0))
				task2Offer(t, f.q, first, nil, true)
				for i := 1; i <= 2; i++ {
					task2Offer(t, f.q, task2Normalize(t, f.normalizer, task2Event(i)), nil, true)
				}
				ctx := context.Background()
				var cancel context.CancelFunc
				switch tc.name {
				case "host_deadline":
					ctx, cancel = context.WithTimeout(ctx, tc.limit)
					defer cancel()
				case "host_cancel":
					ctx, cancel = context.WithCancel(ctx)
					defer cancel()
					timer := time.AfterFunc(tc.limit, cancel)
					defer timer.Stop()
				}
				result := make(chan error, 1)
				started := time.Now()
				go func() { result <- f.q.drain(ctx) }()
				synctest.Wait()
				task2Offer(t, f.q, task2Normalize(t, f.normalizer, task2Event(3)), nil, false)
				select {
				case err := <-result:
					t.Fatalf("first drain ended before its fixed cutoff: %v", err)
				case <-time.After(tc.limit - time.Nanosecond):
				}
				if got := f.q.stats(); got.abandoned != 0 {
					t.Errorf("premature abandoned count: %+v", got)
				}
				select {
				case err := <-result:
					if !errors.Is(err, errOptionalUsageWorkerUnjoined) {
						t.Errorf("drain while append still owns the store: %v", err)
					}
					if elapsed := time.Since(started); elapsed != tc.limit {
						t.Errorf("drain returned after %s; want %s", elapsed, tc.limit)
					}
				case <-time.After(time.Second):
					t.Fatal("cutoff did not return while store remained latched")
				}
				synctest.Wait()
				if f.callCount() != 1 || f.callAt(t, 0).ctx.Err() == nil {
					t.Errorf("cutoff did not cancel exactly one attempted append: attempts=%d", f.callCount())
				}
				task2WantStats(t, f.q, optionalUsageQueueStats{retainedEvents: 1, retainedBytes: task2Bytes(t, first), closed: 1, abandoned: 2})
				f.release()
				if err := f.q.drain(context.Background()); err != nil {
					t.Fatalf("retry after worker release: %v", err)
				}
				task2Offer(t, f.q, task2Normalize(t, f.normalizer, task2Event(4)), nil, false)
				if f.callCount() != 1 {
					t.Errorf("retry claimed abandoned work or reattempted append: %d", f.callCount())
				}
				task2WantStats(t, f.q, optionalUsageQueueStats{closed: 2, abandoned: 2})
			})
		})
	}
}

func TestOptionalUsageQueue_AppendPanicDoesNotStopTheWorker(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		status := controlplane.NewStatus(cp.CapabilityStatus{State: cp.CapabilityReady, RecordingPolicy: cp.RecordingBestEffort})
		normalizer := task2Normalizer()
		var attempted []string
		var firstContext context.Context
		store := task2Appender(func(ctx context.Context, event cp.Event) (cp.RecordResult, error) {
			attempted = append(attempted, event.SourceEventKey)
			if len(attempted) == 1 {
				firstContext = ctx
				panic("synthetic optional append panic")
			}
			return cp.RecordResult{}, nil
		})
		recorder := controlplane.NewRecorderService(store, status, controlplane.RecorderConfig{Policy: cp.RecordingBestEffort})
		q := newOptionalUsageQueue(recorder, status)
		first := task2Normalize(t, normalizer, task2Event(1))
		second := task2Normalize(t, normalizer, task2Event(2))
		task2Offer(t, q, first, nil, true)
		task2Offer(t, q, second, nil, true)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := q.drain(ctx); err != nil {
			t.Fatalf("drain after append panic: %v", err)
		}
		if !slices.Equal(attempted, []string{first.SourceEventKey, second.SourceEventKey}) {
			t.Fatalf("append attempts: %v", attempted)
		}
		if err := firstContext.Err(); !errors.Is(err, context.Canceled) {
			t.Fatalf("failed append context: %v", err)
		}
		if got := status.Snapshot(); got.State != cp.CapabilityDegraded || got.Reason != cp.ReasonRecordingFailure {
			t.Fatalf("recording status after isolated panic: %+v", got)
		}
		task2WantStats(t, q, optionalUsageQueueStats{})
	})
}
