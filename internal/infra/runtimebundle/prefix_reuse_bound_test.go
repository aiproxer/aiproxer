package runtimebundle_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

const (
	prefixHTTPPolicy = `{memory_budget_bytes: 1048576, max_entries: 16, idle_ttl: 1m}`
	prefixHTTPSeed   = `{"messages":[{"role":"user","content":"original"}],"model":"prefix-fixture:fixture-model","stream":true}`
	prefixHTTPResume = `{"messages":[{"role":"user","content":"original"},{"role":"assistant","content":"answer"},{"role":"user","content":"next"}],"model":"prefix-fixture:fixture-model","stream":true}`
)

type prefixCountedStream struct {
	aipapi.ManagedEventStream
	recvs, closes int
	closeErr      error
}

func (s *prefixCountedStream) Recv(ctx context.Context) (aipapi.Event, error) {
	s.recvs++
	return s.ManagedEventStream.Recv(ctx)
}

func (s *prefixCountedStream) Close() error {
	s.closes++
	return errors.Join(s.ManagedEventStream.Close(), s.closeErr)
}

type prefixBrokenWriter struct {
	header http.Header
	writes int
}

func (w *prefixBrokenWriter) Header() http.Header { return w.header }
func (*prefixBrokenWriter) WriteHeader(int)       {}
func (w *prefixBrokenWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, io.ErrClosedPipe
}

func TestPrefixReuseHTTP_ConsumedFailureNeverPublishes(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"none", "stream", "close", "writer", "future-status"} {
		t.Run(failure, func(t *testing.T) {
			f := newPrefixHTTPFixture(t, prefixHTTPPolicy)
			base := f.prefix.Store.Stats().Bytes
			events := []aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "answer"}, {Kind: aipapi.EventResponseFinished, ResponseStatus: "completed"}}
			switch failure {
			case "stream":
				events[3] = aipapi.Event{Kind: aipapi.EventError, ErrorCode: "upstream_error", ErrorMessage: "fixture stream failure"}
			case "future-status":
				events[3].ResponseStatus = "future-terminal"
			}
			s := &prefixCountedStream{ManagedEventStream: aipapi.NewFixedEventStream(events)}
			if failure == "close" {
				s.closeErr = io.ErrClosedPipe
			}
			f.open = func(context.Context, aipapi.Call) (aipapi.ManagedEventStream, error) { return s, nil }
			if failure == "writer" {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(strings.Replace(prefixHTTPSeed, `"stream":true`, `"stream":false`, 1)))
				req.Header.Set("Content-Type", "application/json")
				w := &prefixBrokenWriter{header: make(http.Header)}
				f.handler.ServeHTTP(w, req)
				if w.writes == 0 {
					t.Fatal("downstream write was not exercised")
				}
			} else {
				rec := f.post(t, prefixHTTPSeed, nil)
				if rec.Code != 200 || !strings.Contains(rec.Body.String(), "answer") {
					t.Fatalf("stream not consumed: HTTP=%d body=%s", rec.Code, rec.Body.String())
				}
			}
			stats := f.prefix.Store.Stats()
			wantRecvs := 4
			if failure == "stream" {
				wantRecvs = 5 // The original error path consumes EOF after EventError.
			}
			if len(f.calls) != 1 || s.recvs != wantRecvs || s.closes != 1 {
				t.Fatalf("execution/consumption/cleanup replayed: calls=%d recv=%d close=%d", len(f.calls), s.recvs, s.closes)
			}
			if failure == "none" {
				if stats.Entries != 1 || stats.Bytes <= base {
					t.Fatalf("success control did not retain: %+v", stats)
				}
			} else if stats.Entries != 0 || stats.Bytes != base {
				t.Fatalf("failed consumed turn retained state: %+v base=%d", stats, base)
			}
		})
	}
}

func TestPrefixReuseHTTP_PolicyAndTokenDenialsKeepOriginalOrdering(t *testing.T) {
	t.Parallel()
	for _, denial := range []string{"token", "policy"} {
		t.Run(denial, func(t *testing.T) {
			f := newPrefixHTTPFixture(t, prefixHTTPPolicy)
			one := f.post(t, prefixHTTPSeed, nil)
			before := f.prefix.Store.Stats()
			if one.Code != 200 || before.Entries != 1 {
				t.Fatalf("seed: HTTP=%d stats=%+v", one.Code, before)
			}
			headers := one.Header().Clone()
			if denial == "token" {
				headers.Set(aipsdk.HeaderResumeToken, "invalid-current-bearer")
			} else if err := f.ps.ALegLifecycle.ApplySessionSnapshot(1, []leglifecycle.SessionBlock{{ALegID: f.calls[0].Session.ALegID}}); err != nil {
				t.Fatal(err)
			}
			bad := f.post(t, `{"messages":[`, headers)
			if bad.Code != 400 {
				t.Fatalf("original JSON error must precede session denial: HTTP=%d body=%s", bad.Code, bad.Body.String())
			}
			rec := f.post(t, prefixHTTPResume, headers)
			if rec.Code == 200 || len(f.calls) != 1 {
				t.Fatalf("normal authority failed to deny before backend: HTTP=%d calls=%d body=%s", rec.Code, len(f.calls), rec.Body.String())
			}
			if after := f.prefix.Store.Stats(); after.Entries != before.Entries || after.Bytes != before.Bytes || after.Hits != before.Hits || after.VerifiedResumes != before.VerifiedResumes {
				t.Fatalf("denial read/published retained state: before=%+v after=%+v", before, after)
			}
		})
	}
}

func TestPrefixReuseHTTP_BoundReadRechecksRevocationAndScope(t *testing.T) {
	t.Parallel()
	f := newPrefixHTTPFixture(t, prefixHTTPPolicy)
	one := f.post(t, prefixHTTPSeed, nil)
	if one.Code != 200 || f.prefix.Store.Stats().Entries != 1 {
		t.Fatal("seed did not retain")
	}
	checked := false
	f.onBind = func(ctx context.Context, in prefixreuse.ProbeInput, session aipapi.SessionRef) {
		checked = true
		lease, ok := f.prefix.Store.Acquire(ctx, in)
		if !ok {
			t.Fatal("actual bound authorized request could not acquire seed")
		}
		defer lease.Release()
		if len(lease.CopyHistory(ctx, in)) == 0 {
			t.Fatal("authorized read control unavailable")
		}
		view, _ := scope.ScopeFromContext(ctx)
		view.PrincipalID = scope.Known("different-owner")
		if got := lease.CopyHistory(scope.WithScope(ctx, view), in); got != nil {
			t.Fatal("bound lease exposed retained data under changed current scope")
		}
		before, err := f.ps.SecureSessions.LoadByID(ctx, domain.SessionID(session.AuthoritativeSessionID))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.ps.SecureSessions.Quarantine(ctx, domain.QuarantineInput{SessionID: before.SessionID, TurnID: "test-turn", EventID: "test-revocation", ReasonCode: "test", At: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if got := lease.CopyHistory(ctx, in); got != nil {
			t.Fatal("bound lease exposed retained data after authoritative revocation")
		}
		after, err := f.ps.SecureSessions.LoadByID(ctx, before.SessionID)
		if err != nil || after.LastActivityAt != before.LastActivityAt {
			t.Fatalf("no-touch read mutated activity: err=%v", err)
		}
	}
	rec := f.post(t, prefixHTTPResume, one.Header())
	if !checked || rec.Code == 200 || len(f.calls) != 1 || f.prefix.Store.Stats().VerifiedResumes != 0 {
		t.Fatalf("revocation must flow through original denial without execution: checked=%t HTTP=%d calls=%d stats=%+v", checked, rec.Code, len(f.calls), f.prefix.Store.Stats())
	}
}

func TestPrefixReuseHTTP_LiveGenerationFencesReadAndPublication(t *testing.T) {
	t.Parallel()
	f := newPrefixHTTPFixture(t, prefixHTTPPolicy)
	one := f.post(t, prefixHTTPSeed, nil)
	before := f.prefix.Store.Stats()
	checked := false
	f.onBind = func(ctx context.Context, probe prefixreuse.ProbeInput, _ aipapi.SessionRef) {
		checked = true
		lease, ok := f.prefix.Store.Acquire(ctx, probe)
		if !ok {
			t.Fatal("actual active generation could not acquire")
		}
		defer lease.Release()
		if len(lease.CopyHistory(ctx, probe)) == 0 {
			t.Fatal("active read control unavailable")
		}
		binding, ok := runtimehost.BindingFromContext(ctx)
		if !ok {
			t.Fatal("missing real request binding")
		}
		prior := f.manager.DetachActive()
		if prior == nil || prior.Lifecycle() != runtimehost.GenRetiring || binding.Status().Lifecycle != runtimehost.GenActive {
			t.Fatal("fixture must change live lifecycle while preserving frozen dispatch snapshot")
		}
		if got := lease.CopyHistory(ctx, probe); got != nil {
			t.Fatal("retiring live binding permitted retained read")
		}
	}
	two := f.post(t, prefixHTTPResume, one.Header())
	if !checked || two.Code != 200 || len(f.calls) != 2 {
		t.Fatalf("original admitted turn changed: HTTP=%d calls=%d", two.Code, len(f.calls))
	}
	if after := f.prefix.Store.Stats(); after.Bytes != before.Bytes || after.Entries != before.Entries {
		t.Fatalf("retiring generation published staged extension: before=%+v after=%+v", before, after)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := f.manager.ShutdownDetached(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.prefix.Store.Stats(); got.Bytes != 0 || got.Entries != 0 {
		t.Fatalf("shutdown retained ownership: %+v", got)
	}
}

func TestPrefixReuseHTTP_StoreMetadataRefusalIsVisible(t *testing.T) {
	t.Parallel()
	f := newPrefixHTTPFixture(t, `{memory_budget_bytes: 1, max_entries: 1, idle_ttl: 1m}`)
	var logs bytes.Buffer
	f.ps.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	candidate, err := runtimebundle.CompileGeneration(t.Context(), runtimebundle.GenerationCompileInput{Process: f.ps, Compose: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
		if in.Frontends.PrefixReuse.Store != nil {
			t.Fatal("impossible metadata budget allocated a cache")
		}
		return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = candidate.Close() })
	if !strings.Contains(logs.String(), `"level":"WARN"`) || !strings.Contains(logs.String(), `"reason":"store_metadata_budget"`) {
		t.Fatalf("store refusal is not visible at the ordinary log level: %s", logs.String())
	}
	if rec := f.post(t, prefixHTTPSeed, nil); rec.Code != http.StatusOK || len(f.calls) != 1 {
		t.Fatalf("cache metadata refusal changed ordinary serving: HTTP=%d calls=%d", rec.Code, len(f.calls))
	}
}

func TestPrefixReuseHTTP_RefusedWorkerStartIsVisible(t *testing.T) {
	t.Parallel()
	f := newPrefixHTTPFixture(t, prefixHTTPPolicy, func(f *prefixHTTPFixture) {
		f.cfg.Observability.Metrics.Enabled = true
		f.cfg.Observability.Metrics.Path = "/metrics"
	})
	before := prefixDecisions(t, f.ps.Metrics.Registry)["store_start_refused"]
	candidate, err := runtimebundle.CompileGeneration(t.Context(), runtimebundle.GenerationCompileInput{Process: f.ps, Compose: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
		in.Frontends.PrefixReuse.Store.Close()
		return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = candidate.Close() })
	if err := candidate.StartPublished(t.Context()); err != nil {
		t.Fatalf("optional worker refusal blocked generation: %v", err)
	}
	if got := prefixDecisions(t, f.ps.Metrics.Registry)["store_start_refused"]; got != before+1 {
		t.Fatalf("inert cache worker was not visible: before=%v after=%v", before, got)
	}
}

func TestPrefixReuseHTTP_PublishedExpiryTicksUntilQuiesce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newPrefixHTTPFixture(t, `{memory_budget_bytes: 1048576, max_entries: 16, idle_ttl: 1s}`)
		if rec := f.post(t, prefixHTTPSeed, nil); rec.Code != http.StatusOK || f.prefix.Store.Stats().Entries != 1 {
			t.Fatal("published generation did not seed history")
		}
		synctest.Wait()
		<-time.After(2 * time.Second)
		synctest.Wait()
		if stats := f.prefix.Store.Stats(); stats.Entries != 0 || stats.Expired != 1 {
			t.Fatalf("real ledger did not keep expiry worker alive: %+v", stats)
		}
		if rec := f.post(t, prefixHTTPSeed, nil); rec.Code != http.StatusOK || f.prefix.Store.Stats().Entries != 1 {
			t.Fatal("expiry stopped the published generation")
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := f.manager.ShutdownDetached(ctx); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		<-time.After(2 * time.Second)
		synctest.Wait()
		if stats := f.prefix.Store.Stats(); stats.Bytes != 0 || stats.Entries != 0 || f.prefix.Store.Start(t.Context()) {
			t.Fatalf("quiesced worker retained or restarted: %+v", stats)
		}
	})
}

func TestPrefixReuseHTTP_QuiesceReleasesIdleCacheBeforeRequestDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newPrefixHTTPFixture(t, prefixHTTPPolicy)
		if one := f.post(t, prefixHTTPSeed, nil); one.Code != http.StatusOK || f.prefix.Store.Stats().Entries != 1 {
			t.Fatal("original generation did not seed history")
		}
		old := f.prefix.Store
		request, ok := f.manager.Acquire()
		if !ok {
			t.Fatal("could not pin the outgoing generation")
		}
		defer request.Release()
		prior := request.Generation()
		var next *prefixreuse.Store
		replacement, err := runtimebundle.CompileGeneration(t.Context(), runtimebundle.GenerationCompileInput{Process: f.ps, Compose: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
			next = in.Frontends.PrefixReuse.Store
			return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
		}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = replacement.Close() })
		if err := f.manager.Publish(f.manager.PrepareRequestPlane("replacement", replacement)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case <-prior.Drained():
			t.Fatal("outgoing request unexpectedly drained")
		default:
		}
		if got := old.Stats(); got.Bytes != 0 || got.Entries != 0 || old.Start(t.Context()) {
			t.Fatalf("idle cache survived quiesce behind an outstanding request: %+v", got)
		}
		if next == nil {
			t.Fatal("replacement has no cache")
		}
		if rec := f.post(t, prefixHTTPSeed, nil); rec.Code != http.StatusOK || next.Stats().Entries != 1 {
			t.Fatalf("replacement cache could not seed before old request drained: HTTP=%d stats=%+v", rec.Code, next.Stats())
		}
		request.Release()
		synctest.Wait()
	})
}

func TestPrefixReuseHTTP_CandidateRollbackReplacementAndPinnedBudget(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var clockReads atomic.Int64
		f := newPrefixHTTPFixture(t, prefixHTTPPolicy, func(f *prefixHTTPFixture) {
			f.cfg.Observability.Metrics.Enabled = true
			f.cfg.Observability.Metrics.Path = "/metrics"
			f.cfg.Continuity.MaxLegs = 1
			f.cfg.Server.PrefixReuse.MaxEntries = 1
			f.opts.Testing.Clock = func() time.Time { clockReads.Add(1); return time.Now() }
		})
		one := f.post(t, prefixHTTPSeed, nil)
		if one.Code != 200 || f.prefix.Store.Stats().Entries != 1 {
			t.Fatal("seed did not retain")
		}
		var retired []string
		observer, ok := f.ps.Continuity.(b2bua.ALegRetirementObserver)
		if !ok {
			t.Fatal("real continuity store has no retirement owner")
		}
		observer.SetALegRetirementObserver(func(id string) { retired = append(retired, id) })
		beforeRejected := prefixDecisions(t, f.ps.Metrics.Registry)
		var rejected *prefixreuse.Store
		var candidateActive bool
		reject := errors.New("reject composed candidate")
		_, err := runtimebundle.CompileGeneration(t.Context(), runtimebundle.GenerationCompileInput{Process: f.ps, Compose: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
			rejected = in.Frontends.PrefixReuse.Store
			before := clockReads.Load()
			rejected.Sweep(ctx)
			candidateActive = clockReads.Load() != before
			return nil, reject
		}})
		if candidateActive || !errors.Is(err, reject) || rejected == nil || rejected.Stats().Bytes != 0 || rejected.Start(t.Context()) {
			t.Fatalf("rejected candidate did not rollback inert store: err=%v store=%v", err, rejected)
		}
		if got := prefixDecisions(t, f.ps.Metrics.Registry); got["aip_prefix_reuse_charged_bytes"] != beforeRejected["aip_prefix_reuse_charged_bytes"] || got["published"] != beforeRejected["published"] {
			t.Fatalf("rejected candidate altered process diagnostics/charges: before=%v after=%v", beforeRejected, got)
		}
		if rec := f.post(t, prefixHTTPResume, one.Header()); rec.Code != 200 || f.prefix.Store.Stats().VerifiedResumes != 1 {
			t.Fatalf("rejected candidate lost accepted index: HTTP=%d stats=%+v", rec.Code, f.prefix.Store.Stats())
		}
		// Advance virtual wall time so MaxLegs eviction has an unambiguous oldest row.
		time.Sleep(time.Millisecond)
		if _, err := f.ps.Continuity.CreateALeg(t.Context(), "evict-seed"); err != nil {
			t.Fatal(err)
		}
		if got := f.prefix.Store.Stats(); got.Entries != 0 || got.Retired != 1 || len(retired) != 1 || retired[0] != f.calls[0].Session.ALegID {
			t.Fatalf("rejection retargeted accepted retirement consumers: stats=%+v retired=%v", got, retired)
		}
		time.Sleep(time.Millisecond)
		one = f.post(t, prefixHTTPSeed, nil)
		if one.Code != 200 || f.prefix.Store.Stats().Entries != 1 {
			t.Fatalf("accepted generation stopped serving after rejection: HTTP=%d body=%s stats=%+v", one.Code, one.Body.String(), f.prefix.Store.Stats())
		}
		var pin *prefixreuse.Lease
		f.onBind = func(ctx context.Context, in prefixreuse.ProbeInput, _ aipapi.SessionRef) {
			var ok bool
			pin, ok = f.prefix.Store.Acquire(ctx, in)
			if !ok {
				t.Fatal("failed to pin real retained entry")
			}
		}
		if rec := f.post(t, prefixHTTPResume, one.Header()); rec.Code != 200 {
			t.Fatalf("accepted resume: %d %s", rec.Code, rec.Body.String())
		}
		defer pin.Release()
		var next *prefixreuse.Store
		replacement, err := runtimebundle.CompileGeneration(t.Context(), runtimebundle.GenerationCompileInput{Process: f.ps, Compose: func(ctx context.Context, cfg *config.Config, log *slog.Logger, in httpcontract.StandardHTTPInput) (http.Handler, error) {
			next = in.Frontends.PrefixReuse.Store
			return stdhttp.ComposeStandardHTTP(ctx, cfg, log, in)
		}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = replacement.Close() })
		prior := f.manager.Active()
		if err := f.manager.Publish(f.manager.PrepareRequestPlane("replacement", replacement)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if _, err := f.manager.RetireGeneration(ctx, prior); err != nil && !errors.Is(err, runtimehost.ErrAlreadyClosed) {
			t.Fatal(err)
		}
		if f.prefix.Store.Stats().Bytes == 0 {
			t.Fatal("quiesce released still-pinned backing")
		}
		if f.prefix.Store.Start(t.Context()) {
			t.Fatal("retired worker restarted")
		}
		f.onBind = nil
		time.Sleep(time.Millisecond)
		if rec := f.post(t, prefixHTTPSeed, nil); rec.Code != 200 || next.Stats().Entries != 0 || next.Stats().BudgetRefused == 0 {
			t.Fatalf("overlap escaped shared process entry budget: HTTP=%d next=%+v", rec.Code, next.Stats())
		}
		pin.Release()
		time.Sleep(time.Millisecond)
		if rec := f.post(t, prefixHTTPSeed, nil); rec.Code != 200 || next.Stats().Entries != 1 {
			t.Fatalf("last-pin release did not restore shared capacity: HTTP=%d next=%+v", rec.Code, next.Stats())
		}
		if got := f.prefix.Store.Stats(); got.Bytes != 0 {
			t.Fatalf("last reader failed to release retired backing: %+v", got)
		}
		before := clockReads.Load()
		next.Sweep(ctx)
		if clockReads.Load() == before {
			t.Fatal("accepted replacement store was not started")
		}
		if err := f.manager.ShutdownDetached(ctx); err != nil {
			t.Fatal(err)
		}
		if next.Stats().Bytes != 0 || next.Start(t.Context()) {
			t.Fatal("replacement shutdown did not close/join store")
		}
		if got := prefixDecisions(t, f.ps.Metrics.Registry); got["aip_prefix_reuse_charged_bytes"] != 0 || got["aip_prefix_reuse_charged_entries"] != 0 || got["verified_resume"] != 2 || got["budget"] == 0 || got["retired"] != 1 || got["probe_count"] == 0 {
			t.Fatalf("process diagnostics reset or retained closed stores across generations: %v", got)
		}
	})
}
