package policyautomation_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
)

type privatePanic struct{ formats atomic.Int32 }

func (p *privatePanic) Error() string  { p.formats.Add(1); panic("secret Error invoked") }
func (p *privatePanic) String() string { p.formats.Add(1); panic("secret String invoked") }

type panicBody struct {
	io.Reader
	payload *privatePanic
}

func (b panicBody) Close() error { panic(b.payload) }

type faultAudit struct {
	events          auditEvents
	panicOnCritical bool
}

func (faultAudit) Enabled(context.Context, slog.Level) bool { return true }
func (h faultAudit) WithAttrs([]slog.Attr) slog.Handler     { return h }
func (h faultAudit) WithGroup(string) slog.Handler          { return h }
func (h faultAudit) Handle(_ context.Context, r slog.Record) error {
	if h.panicOnCritical && r.Level == slog.LevelError {
		panic(&privatePanic{})
	}
	h.events <- r.Clone()
	return nil
}

func TestService_BackgroundPublishPanicRetainsSafeCriticalOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		payload := &privatePanic{}
		owner := coregeoip.NewIPBlocks(time.Now)
		failure := make(chan struct{})
		events := make(auditEvents, 8)
		service, err := policyautomation.New(policyautomation.Inputs{
			ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() { close(failure) },
			Logger: slog.New(events),
			Publish: func(in policyautomation.Contributions) error {
				if err := ownerPublisher(owner)(in); err != nil {
					return err
				}
				if len(in.IPBlocks) != 0 {
					panic(payload)
				}
				return nil
			},
			HTTPClient: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) { return response("198.51.100.1"), nil })},
		})
		if err != nil {
			t.Fatal(err)
		}
		putSource(t, service, "a", definition("a"))
		<-failure
		if err := service.Close(); err != nil {
			t.Fatal(err)
		}
		if payload.formats.Load() != 0 {
			t.Fatal("background panic payload formatted")
		}
		if snap := service.Snapshot(); !snap.Closed || snap.Outcome != "publication_uncertain" {
			t.Fatalf("background failure not retained: %+v", snap)
		}
		assertDenied(t, owner, "198.51.100.1", true)
	})
}

func TestService_UnexpectedEvaluatorPanicUnlocksCancelsAndJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		payload := &privatePanic{}
		var fail atomic.Bool
		failure, started, cancelled := make(chan struct{}), make(chan struct{}), make(chan struct{})
		service, err := policyautomation.New(policyautomation.Inputs{
			Now: func() time.Time {
				if fail.Swap(false) {
					panic(payload)
				}
				return time.Now()
			},
			ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() { close(failure) },
			Publish: ownerPublisher(coregeoip.NewIPBlocks(time.Now)),
			HTTPClient: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				close(started)
				<-r.Context().Done()
				close(cancelled)
				return nil, r.Context().Err()
			})},
		})
		if err != nil {
			t.Fatal(err)
		}
		putSource(t, service, "a", definition("a"))
		<-started
		fail.Store(true)
		<-time.After(time.Second)
		<-failure
		<-cancelled
		if err := service.Close(); err != nil {
			t.Fatal(err)
		}
		if !service.Snapshot().Closed || payload.formats.Load() != 0 {
			t.Fatal("logic fault did not safely unwind locked evaluator")
		}
	})
}

func TestService_PreInstallPanicsKeepDeadlineAndIndependentProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		payload := &privatePanic{}
		owner := coregeoip.NewIPBlocks(time.Now)
		attempt := 0
		critical := false
		service, err := policyautomation.New(policyautomation.Inputs{
			ParseIPBlock: func(line string) (netip.Prefix, error) {
				if line == "panic-parser" {
					panic(payload)
				}
				return coregeoip.ParseIPBlock(line)
			},
			CriticalFailure: func() { critical = true },
			Publish:         ownerPublisher(owner),
			HTTPClient: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/b" {
					return response("203.0.113.1"), nil
				}
				attempt++
				switch attempt {
				case 1:
					return response("198.51.100.1"), nil
				case 2:
					return response("panic-parser"), nil
				default:
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: panicBody{Reader: strings.NewReader("198.51.100.2"), payload: payload}}, nil
				}
			})},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer closeService(t, service)
		putSource(t, service, "a", definition("a"))
		synctest.Wait()
		deadline := service.Snapshot().Sources[0].FreshUntil
		<-time.After(time.Minute)
		synctest.Wait()
		state := service.Snapshot().Sources[0]
		if state.FreshUntil != deadline || state.Pending || state.Status != "degraded" || critical {
			t.Fatalf("parser panic renewed/terminalized sound last-good: %+v critical=%t", state, critical)
		}
		putSource(t, service, "b", definition("b"))
		synctest.Wait()
		assertDenied(t, owner, "203.0.113.1", true)
		<-time.After(time.Minute)
		synctest.Wait()
		if service.Snapshot().Sources[0].FreshUntil != deadline || critical || payload.formats.Load() != 0 {
			t.Fatal("body cleanup panic renewed authority, escaped or formatted payload")
		}
		assertDenied(t, owner, "198.51.100.1", false)
		assertDenied(t, owner, "198.51.100.2", false)
		assertDenied(t, owner, "203.0.113.1", true)
	})
}

func TestService_UnknownInstallCancelsSiblingAndJoinsDespiteBrokenDiagnostic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		payload := &privatePanic{}
		owner := coregeoip.NewIPBlocks(time.Now)
		started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		failure := make(chan struct{})
		events := make(auditEvents, 16)
		fail := false
		tr := &borrowedTransport{roundTrip: func(r *http.Request) (*http.Response, error) {
			close(started)
			<-r.Context().Done()
			close(cancelled)
			<-release
			panic(payload)
		}}
		service, err := policyautomation.New(policyautomation.Inputs{
			ParseIPBlock:    coregeoip.ParseIPBlock,
			CriticalFailure: func() { close(failure) },
			Logger:          slog.New(faultAudit{events: events, panicOnCritical: true}),
			Publish: func(in policyautomation.Contributions) error {
				if err := ownerPublisher(owner)(in); err != nil {
					return err
				}
				if fail {
					panic(payload)
				}
				return nil
			},
			HTTPClient: &http.Client{Transport: tr},
		})
		if err != nil {
			t.Fatal(err)
		}
		putSource(t, service, "a", definition("a"))
		<-started
		fail = true
		if _, err := service.PutSource(context.Background(), "b", definition("b"), actor); !errors.Is(err, policyautomation.ErrCritical) {
			t.Fatalf("unknown install returned no-install/success: %v", err)
		}
		<-failure
		<-cancelled
		done := make(chan error, 1)
		go func() { done <- service.Close() }()
		synctest.Wait()
		if snap := service.Snapshot(); !snap.Closed || snap.Outcome != "publication_uncertain" {
			t.Fatalf("missing retained outcome: %+v", snap)
		}
		select {
		case <-done:
			t.Fatal("cleanup failed to join blocked sibling")
		default:
		}
		if _, err := service.DeleteSource(context.Background(), "a", actor); !errors.Is(err, policyautomation.ErrClosed) {
			t.Fatalf("terminal mutation: %v", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if tr.closes.Load() != 0 || payload.formats.Load() != 0 {
			t.Fatal("borrowed transport closed or private payload formatted")
		}
		// The critical sink was broken: do not claim it emitted the event.
		for len(events) > 0 {
			if (<-events).Level == slog.LevelError {
				t.Fatal("broken sink falsely emitted critical event")
			}
		}
	})
}

type borrowedTransport struct {
	roundTrip transportFunc
	closes    atomic.Int32
}

func (b *borrowedTransport) RoundTrip(r *http.Request) (*http.Response, error) { return b.roundTrip(r) }
func (b *borrowedTransport) CloseIdleConnections()                             { b.closes.Add(1) }

func TestService_InertConstructionAndBorrowedClientOwnership(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, in := range []policyautomation.Inputs{{}, {ParseIPBlock: coregeoip.ParseIPBlock}, {Publish: func(policyautomation.Contributions) error { return nil }}, {ParseIPBlock: coregeoip.ParseIPBlock, Publish: ownerPublisher(coregeoip.NewIPBlocks(time.Now))}} {
			if _, err := policyautomation.New(in); err == nil {
				t.Fatal("missing required dependency accepted")
			}
		}
		owned, err := policyautomation.New(policyautomation.Inputs{CriticalFailure: func() {}, ParseIPBlock: coregeoip.ParseIPBlock, Publish: ownerPublisher(coregeoip.NewIPBlocks(time.Now))})
		if err != nil {
			t.Fatal(err)
		}
		closeService(t, owned)
		closeService(t, owned)
		if !owned.Snapshot().Closed {
			t.Fatal("default owned client did not close")
		}
		calls := 0
		tr := &borrowedTransport{roundTrip: func(*http.Request) (*http.Response, error) { calls++; return response(""), nil }}
		redirects := 0
		client := &http.Client{Transport: tr, Timeout: time.Hour, CheckRedirect: func(*http.Request, []*http.Request) error { redirects++; return nil }}
		publishes := 0
		s, err := policyautomation.New(policyautomation.Inputs{CriticalFailure: func() {}, ParseIPBlock: coregeoip.ParseIPBlock, Publish: func(policyautomation.Contributions) error { publishes++; return nil }, HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		snap := s.Snapshot()
		if calls != 0 || publishes != 0 || len(snap.Sources) != 0 || snap.Lifetime != "process_local" {
			t.Fatalf("empty service did work: %+v calls=%d publications=%d", snap, calls, publishes)
		}
		invalidGrant := actor
		invalidGrant.Actor = ""
		if _, err := s.PutSource(context.Background(), "invalid", definition(""), invalidGrant); err == nil {
			t.Fatal("invalid actor accepted")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if tr.closes.Load() != 0 || client.Timeout != time.Hour || client.CheckRedirect == nil || redirects != 0 {
			t.Fatal("borrowed client mutated or transport closed")
		}
		if publishes != 0 || calls != 0 {
			t.Fatal("empty shutdown did work")
		}
	})
}

func TestService_ShorterBorrowedTimeoutRemainsBoundedWithoutClientTimerOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan *http.Request, 1)
		client := &http.Client{Timeout: time.Second, Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			started <- r
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		service, err := policyautomation.New(policyautomation.Inputs{
			ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: func() {},
			Publish: ownerPublisher(coregeoip.NewIPBlocks(time.Now)), HTTPClient: client,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer closeService(t, service)
		putSource(t, service, "a", definition("a"))
		req := <-started
		if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) != time.Second {
			t.Fatal("shorter borrowed timeout was extended")
		}
		<-time.After(time.Second)
		synctest.Wait()
		if req.Context().Err() == nil || client.Timeout != time.Second || service.Snapshot().Sources[0].Pending {
			t.Fatal("deadline or borrowed-client ownership changed")
		}
	})
}

func TestService_RequestCancellationIsNotAcquisitionOwnershipAndFetchTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		started := make(chan *http.Request, 1)
		cancelled := make(chan struct{})
		s := newService(t, owner, transportFunc(func(r *http.Request) (*http.Response, error) {
			started <- r
			<-r.Context().Done()
			close(cancelled)
			return nil, r.Context().Err()
		}))
		defer closeService(t, s)
		ctx, cancel := context.WithCancel(context.Background())
		state, err := s.PutSource(ctx, "a", definition("a"), actor)
		if err != nil || state.Status != "pending" || !state.Pending {
			t.Fatalf("accepted acquisition falsely current: %+v %v", state, err)
		}
		cancel()
		req := <-started
		synctest.Wait()
		if req.Context().Err() != nil {
			t.Fatal("request cancellation escaped into process-owned acquisition")
		}
		deadline, ok := req.Context().Deadline()
		if !ok || time.Until(deadline) != 5*time.Second {
			t.Fatalf("fetch not bounded to 5s: %v %v", deadline, ok)
		}
		<-time.After(5 * time.Second)
		<-cancelled
		synctest.Wait()
		state = s.Snapshot().Sources[0]
		if state.Status != "degraded" || state.Outcome != "acquisition" || state.Pending || !state.FreshUntil.IsZero() {
			t.Fatalf("timeout state: %+v", state)
		}
		if _, err := s.PutSource(ctx, "b", definition("b"), actor); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled mutation accepted: %v", err)
		}
		assertDenied(t, owner, "198.51.100.1", false)
	})
}

func TestService_ReplaceDeleteAndIDReuseDiscardBlockedCompletion(t *testing.T) {
	for _, operation := range []string{"replace", "delete_reuse"} {
		t.Run(operation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				owner := coregeoip.NewIPBlocks(time.Now)
				started := make(chan struct{})
				release := make(chan struct{})
				s := newService(t, owner, transportFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/old" {
						close(started)
						<-release
						return response("198.51.100.1\n"), nil
					}
					return response("198.51.100.2\n"), nil
				}))
				defer closeService(t, s)
				putSource(t, s, "a", definition("old"))
				<-started
				if operation == "delete_reuse" {
					if removed, err := s.DeleteSource(context.Background(), "a", actor); err != nil || !removed {
						t.Fatalf("delete: %v %v", removed, err)
					}
				}
				putSource(t, s, "a", definition("new"))
				close(release)
				synctest.Wait()
				assertDenied(t, owner, "198.51.100.1", false)
				assertDenied(t, owner, "198.51.100.2", true)
				state := s.Snapshot().Sources[0]
				if !reflect.DeepEqual(state.Definition, definition("new")) || state.Status != "current" {
					t.Fatalf("obsolete completion changed replacement: %+v", state)
				}
			})
		})
	}
}

func TestService_CloseFencesMutationsAndPublicationThenJoinsWithoutClearingDrainRules(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := coregeoip.NewIPBlocks(time.Now)
		started := make(chan struct{})
		cancelled := make(chan struct{})
		release := make(chan struct{})
		publishes := 0
		realPublish := ownerPublisher(owner)
		s, err := policyautomation.New(policyautomation.Inputs{CriticalFailure: func() {}, ParseIPBlock: coregeoip.ParseIPBlock, Publish: func(c policyautomation.Contributions) error { publishes++; return realPublish(c) }, HTTPClient: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/blocked" {
				close(started)
				<-r.Context().Done()
				close(cancelled)
				<-release
				return response("198.51.100.2\n"), nil
			}
			return response("198.51.100.1\n"), nil
		})}})
		if err != nil {
			t.Fatal(err)
		}
		putSource(t, s, "a", definition("a"))
		synctest.Wait()
		putSource(t, s, "b", definition("blocked"))
		<-started
		done := make(chan error, 1)
		go func() { done <- s.Close() }()
		<-cancelled
		synctest.Wait()
		before := publishes
		if !s.Snapshot().Closed {
			t.Fatal("close did not linearize before join")
		}
		select {
		case <-done:
			t.Fatal("Close returned before admitted fetch completed")
		default:
		}
		if _, err := s.PutSource(context.Background(), "new", definition("new"), actor); !errors.Is(err, policyautomation.ErrClosed) {
			t.Fatalf("post-close put: %v", err)
		}
		if _, err := s.DeleteSource(context.Background(), "a", actor); !errors.Is(err, policyautomation.ErrClosed) {
			t.Fatalf("post-close delete: %v", err)
		}
		assertDenied(t, owner, "198.51.100.1", true)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if publishes != before {
			t.Fatal("late result published after terminal fence")
		}
		assertDenied(t, owner, "198.51.100.1", true)
		assertDenied(t, owner, "198.51.100.2", false)
	})
}

func TestService_ExpiryEvaluationDoesNotWaitForFeedIO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		offset := time.Duration(0)
		now := func() time.Time { return time.Now().Add(offset) }
		owner := coregeoip.NewIPBlocks(now)
		started := make(chan struct{})
		s, err := policyautomation.New(policyautomation.Inputs{CriticalFailure: func() {}, Now: now, ParseIPBlock: coregeoip.ParseIPBlock, Publish: ownerPublisher(owner), HTTPClient: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/blocked" {
				close(started)
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return response("198.51.100.1\n"), nil
		})}})
		if err != nil {
			t.Fatal(err)
		}
		defer closeService(t, s)
		putSource(t, s, "a", definition("a"))
		synctest.Wait()
		putSource(t, s, "b", definition("blocked"))
		<-started
		synctest.Wait()
		offset = 2 * time.Minute
		<-time.After(time.Second)
		synctest.Wait()
		snap := s.Snapshot()
		if snap.Sources[0].Status != "expired" || !snap.Sources[1].Pending {
			t.Fatalf("blocked I/O prevented time evaluation: %+v", snap)
		}
		assertDenied(t, owner, "198.51.100.1", false)
	})
}

func TestService_AuditUsesOnlyFrozenSafeActorIDsAndCategories(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		owner := coregeoip.NewIPBlocks(time.Now)
		s, err := policyautomation.New(policyautomation.Inputs{CriticalFailure: func() {}, ParseIPBlock: coregeoip.ParseIPBlock, Publish: ownerPublisher(owner), Logger: slog.New(slog.NewJSONHandler(&logs, nil)), HTTPClient: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("https://private.invalid/?key=transport-secret response-body-secret")
		})}})
		if err != nil {
			t.Fatal(err)
		}
		defer closeService(t, s)
		grant := actor
		d := definition("secret-url?key=url-secret")
		state, err := s.PutSource(context.Background(), "safe-id", d, grant)
		if err != nil {
			t.Fatal(err)
		}
		grant.Actor = "changed-after-call"
		if state.Status != "pending" || !state.Pending {
			t.Fatal("accepted source falsely reports installed success")
		}
		synctest.Wait()
		state = s.Snapshot().Sources[0]
		if state.Actor != "management-api" || state.Status != "degraded" || !state.FreshUntil.IsZero() {
			t.Fatalf("untruthful/frozen state: %+v", state)
		}
		if _, err := s.DeleteSource(context.Background(), "safe-id", actor); err != nil {
			t.Fatal(err)
		}
		text := logs.String()
		for _, secret := range []string{"private.invalid", "secret-url", "url-secret", "transport-secret", "response-body-secret", "changed-after-call", "https://"} {
			if strings.Contains(text, secret) {
				t.Fatalf("audit leaked %q", secret)
			}
		}
		for _, safe := range []string{"management-api", "safe-id", "accepted", "degraded", "removed"} {
			if !strings.Contains(text, safe) {
				t.Fatalf("missing categorical audit %q", safe)
			}
		}
	})
}
