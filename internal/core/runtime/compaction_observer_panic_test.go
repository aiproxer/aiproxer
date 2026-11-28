package runtime_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	compactiondetect "github.com/aiproxer/aiproxer/internal/infra/compactiondetect"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"go.opentelemetry.io/otel/trace"
)

const compactionPanicSecret = "private-compaction-observer-panic"

type compactionObserverPanic string

func (p compactionObserverPanic) Error() string  { return string(p) }
func (p compactionObserverPanic) String() string { return string(p) }

type panickingCompactionObserver struct{ spans chan<- trace.SpanContext }

func (o panickingCompactionObserver) OnCompaction(ctx context.Context, _ compaction.Event) error {
	o.spans <- trace.SpanContextFromContext(ctx)
	panic(compactionObserverPanic(compactionPanicSecret))
}

type compactionPanicHandler struct {
	slog.Handler
	handle func(context.Context, slog.Record)
}

func (h compactionPanicHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelError
}

func (h compactionPanicHandler) Handle(ctx context.Context, rec slog.Record) error {
	h.handle(ctx, rec)
	return nil
}

func TestCompactionWiring_ObserverPanicReportingCannotBlockStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := &recordingCompactionObserver{}
		observerSpans := make(chan trace.SpanContext, 2)
		ex := compactionTestExecutor(t, compactiondetect.New(compactiondetect.Config{}), nil)
		ex.ObserverPanicReports = &runtime.ObserverPanicReports{}
		ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(ex.Bus, extensions.SnapshotOptions{
			FeaturePlanes: testkit.FreezeTestBundle(testkit.TestFeatureBundle{
				CompactionObservers: []compaction.Observer{panickingCompactionObserver{observerSpans}, rec},
			}),
		})
		ex.Backends = map[string]execbackend.Backend{
			"openai": openStubBackend(func() aipapi.ManagedEventStream {
				return aipapi.NewFixedEventStream([]aipapi.Event{
					{Kind: aipapi.EventResponseStarted},
					{Kind: aipapi.EventItem, Item: &aipapi.Item{
						Kind: aipapi.ItemKindCompaction, ID: "cmp-1", Status: aipapi.ItemStatusCompleted,
						Compaction: &aipapi.CompactionItem{EncapsulatedID: "enc-1"},
					}},
					{Kind: aipapi.EventResponseFinished},
				})
			}),
		}
		span := trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: trace.TraceID{1},
			SpanID:  trace.SpanID{2},
		})
		ctx := trace.ContextWithSpanContext(t.Context(), span)
		release := make(chan struct{})
		defer close(release)
		type diagnostic struct {
			span  trace.SpanContext
			attrs map[string]string
		}
		reports := make(chan diagnostic, 2)
		ex.Log = slog.New(compactionPanicHandler{slog.DiscardHandler, func(ctx context.Context, rec slog.Record) {
			attrs := make(map[string]string)
			rec.Attrs(func(a slog.Attr) bool {
				attrs[a.Key] = a.Value.String()
				return true
			})
			reports <- diagnostic{trace.SpanContextFromContext(ctx), attrs}
			<-release
			panic("diagnostic sink panicked")
		}})
		done := make(chan error, 1)
		go func() {
			es, err := ex.Execute(ctx, compactCall("observer-panic", bigItems("CONTEXT CHECKPOINT COMPACTION\ncompact now")))
			if err != nil {
				done <- err
				return
			}
			for err == nil {
				_, err = es.Recv(ctx)
			}
			if closeErr := es.Close(); closeErr != nil {
				err = closeErr
			}
			done <- err
		}()
		synctest.Wait()
		select {
		case got := <-reports:
			want := <-observerSpans
			if got.span.TraceID() != span.TraceID() || got.span.SpanID() != want.SpanID() {
				t.Errorf("configured logger received trace %s span %s, want trace %s span %s",
					got.span.TraceID(), got.span.SpanID(), span.TraceID(), want.SpanID())
			}
			if len(got.attrs) != 2 || got.attrs["operation"] != "compaction_observer" ||
				got.attrs["panic_boundary"] != "extension_execution" {
				t.Errorf("unexpected observer panic diagnostic fields: %v", got.attrs)
			}
		default:
			t.Error("configured host logger received no observer panic diagnostic")
		}
		select {
		case err := <-done:
			if !errors.Is(err, io.EOF) {
				t.Errorf("request ended with %v, want EOF", err)
			}
		default:
			t.Error("request stalled behind the diagnostic sink")
		}
		events := rec.snapshot()
		if len(events) != 2 || events[0].Phase != compaction.PhaseStarted || events[1].Phase != compaction.PhaseCompleted {
			t.Errorf("later observer did not receive both lifecycle events in order: %v", events)
		}
		if len(reports) != 0 {
			t.Error("saturated diagnostic slot admitted a second report")
		}
	})
}
