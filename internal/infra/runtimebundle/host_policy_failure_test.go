package runtimebundle

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	coregeoip "github.com/aiproxer/aiproxer/internal/core/geoip"
	"github.com/aiproxer/aiproxer/internal/infra/runtimehost"
	"github.com/aiproxer/aiproxer/internal/plugins/features/policyautomation"
	"github.com/aiproxer/aiproxer/internal/stdhttp/selfdefense"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipruntime/hostadmission"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
)

type policyFailurePlane struct {
	owner            *coregeoip.IPBlocks
	entries          atomic.Int32
	executions       atomic.Int32
	entered, release chan struct{}
	closed           atomic.Bool
}

func (p *policyFailurePlane) Handler() http.Handler {
	return selfdefense.Middleware(selfdefense.Input{IPBlocks: p.owner}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.entries.Add(1)
		if r.URL.Path == "/held" {
			close(p.entered)
			<-p.release
		}
		w.WriteHeader(http.StatusOK)
	}))
}
func (*policyFailurePlane) Quiesce(context.Context) error       { return nil }
func (p *policyFailurePlane) Close() error                      { p.closed.Store(true); return nil }
func (p *policyFailurePlane) ExecutorView() aipsdk.ExecutorView { return p }
func (p *policyFailurePlane) Execute(context.Context, *aipapi.Call) (aipapi.EventStream, error) {
	p.executions.Add(1)
	return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventMessageStarted}}), nil
}

func (*policyFailurePlane) CancelALeg(context.Context, aipapi.ALegCancelRequest) error { return nil }

func (*policyFailurePlane) WallClock() func() time.Time { return nil }

type policyTransport func(*http.Request) (*http.Response, error)

func (f policyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type policyAudit struct {
	host     *Host
	critical chan slog.Record
	ordered  atomic.Bool
}

func (*policyAudit) Enabled(context.Context, slog.Level) bool { return true }
func (a *policyAudit) WithAttrs([]slog.Attr) slog.Handler     { return a }
func (a *policyAudit) WithGroup(string) slog.Handler          { return a }
func (a *policyAudit) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelError {
		select {
		case <-a.host.CriticalFailure():
			a.ordered.Store(a.host.manager.ShuttingDown())
		default:
		}
		a.critical <- r.Clone()
	}
	return nil
}

// The concrete faulting service is test-owned through ProcessServices.Close.
// Host binding, Manager admission, IPBlocks install and drain/join are real;
// featurehost construction and rollback are checked in its own package.
func newPolicyFailureHost(t *testing.T, client *http.Client, fault *atomic.Bool) (*Host, *policyFailurePlane, *policyAudit, *policyautomation.Service) {
	t.Helper()
	mgr := runtimehost.NewManager(4, nil)
	owner := coregeoip.NewIPBlocks(time.Now)
	plane := &policyFailurePlane{owner: owner, entered: make(chan struct{}), release: make(chan struct{})}
	gen := mgr.PrepareRequestPlane("policy", plane)
	if err := mgr.Publish(gen); err != nil {
		t.Fatal(err)
	}
	audit := &policyAudit{critical: make(chan slog.Record, 1)}
	h, err := bindHost(filepath.Join(t.TempDir(), "config.yaml"), bindHostInput{
		Manager: mgr, Process: &ProcessServices{IPBlocks: owner},
		Compose: stubHandlerComposer, Logger: slog.New(audit),
	})
	if err != nil {
		t.Fatal(err)
	}
	audit.host = h
	service, err := policyautomation.New(policyautomation.Inputs{
		ParseIPBlock: coregeoip.ParseIPBlock, CriticalFailure: h.critical.fail, HTTPClient: client, Logger: slog.New(audit),
		Publish: func(in policyautomation.Contributions) error {
			rules := make([]coregeoip.IPBlock, 0, len(in.IPBlocks))
			for _, rule := range in.IPBlocks {
				deadline := rule.ExpiresAt
				rules = append(rules, coregeoip.IPBlock{Prefix: rule.Prefix, ExpiresAt: &deadline})
			}
			prepared, err := coregeoip.PrepareAutomaticIPBlocks(rules)
			if err != nil {
				return err
			}
			owner.InstallAutomatic(prepared)
			if fault.Load() {
				panic("private install fault")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.process.closers = []func() error{service.Close}
	return h, plane, audit, service
}

func TestHost_EarlyCriticalFailurePreventsExposureAndFencesManager(t *testing.T) {
	t.Parallel()
	failure := &hostCriticalFailure{signal: make(chan struct{})}
	failure.fail()
	failure.fail()
	select {
	case <-failure.signal:
	default:
		t.Fatal("early critical outcome was lost")
	}
	manager := runtimehost.NewManager(4, nil)
	plane := &policyFailurePlane{owner: coregeoip.NewIPBlocks(time.Now)}
	if err := manager.Publish(manager.PrepareRequestPlane("early", plane)); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := manager.ShutdownDetached(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	exposed := false
	host, err := bindHost(filepath.Join(t.TempDir(), "config.yaml"), bindHostInput{
		Manager: manager, Process: &ProcessServices{critical: failure},
		Compose: stubHandlerComposer, Logger: slog.New(slog.DiscardHandler),
		BindPolicyCommands: func(hostadmission.PolicyCommandExecutor) { exposed = true },
	})
	if host != nil || !errors.Is(err, errHostCritical) || !manager.ShuttingDown() || exposed {
		t.Fatalf("early failure exposed host=%p error=%v fenced=%v callback=%v", host, err, manager.ShuttingDown(), exposed)
	}
}

func TestHost_PolicyUnknownInstallFencesNewWorkButDrainsRetainsAndJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, cancelled, releaseFetch := make(chan struct{}), make(chan struct{}), make(chan struct{})
		client := &http.Client{Transport: policyTransport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/blocked" {
				close(started)
				<-r.Context().Done()
				close(cancelled)
				<-releaseFetch
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("198.51.100.1"))}, nil
		})}
		var fault atomic.Bool
		host, plane, audit, service := newPolicyFailureHost(t, client, &fault)
		grant := management.Grant{Actor: "management-api"}
		def := policyautomation.SourceDefinition{URL: "https://feed.invalid/a", Mode: "reputation", RefreshInterval: time.Minute, MaxStale: 2 * time.Minute}
		if _, err := service.PutSource(context.Background(), "a", def, grant); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !host.IPBlocks().Denied(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("actual source did not install")
		}
		if _, err := host.IPBlocks().Put(netip.MustParsePrefix("192.0.2.0/24"), 0, ""); err != nil {
			t.Fatal(err)
		}
		def.URL = "https://feed.invalid/blocked"
		if _, err := service.PutSource(context.Background(), "b", def, grant); err != nil {
			t.Fatal(err)
		}
		<-started
		stream, err := host.ExecutorView().Execute(context.Background(), &aipapi.Call{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			select {
			case <-releaseFetch:
			default:
				close(releaseFetch)
			}
			select {
			case <-plane.release:
			default:
				close(plane.release)
			}
			_ = stream.Close()
			_ = host.Close(context.Background())
		}()
		held := httptest.NewRecorder()
		handlerDone := make(chan struct{})
		go func() {
			req := httptest.NewRequest("GET", "/held", nil)
			req.RemoteAddr = "203.0.113.1:1234"
			host.HTTPHandler().ServeHTTP(held, req)
			close(handlerDone)
		}()
		<-plane.entered

		fault.Store(true)
		if _, err := service.DeleteSource(context.Background(), "a", grant); !errors.Is(err, policyautomation.ErrCritical) {
			t.Fatalf("unknown install: %v", err)
		}
		<-host.CriticalFailure()
		if !errors.Is(host.CriticalFailureError(), errHostCritical) {
			t.Fatal("Host did not retain the safe terminal cause")
		}
		<-cancelled
		if !audit.ordered.Load() {
			t.Fatal("diagnostics ran before Manager fence and retained signal")
		}
		record := <-audit.critical
		var outcome string
		record.Attrs(func(a slog.Attr) bool {
			if a.Key == "outcome" {
				outcome = a.Value.String()
			}
			return true
		})
		if outcome != "publication_uncertain" {
			t.Fatalf("missing actual static degradation: %q", outcome)
		}
		if host.IPBlocks().Denied(netip.MustParseAddr("198.51.100.1")) {
			t.Fatal("fixture did not actually install removal before panic")
		}
		if !host.IPBlocks().Denied(netip.MustParseAddr("192.0.2.1")) {
			t.Fatal("manual lane changed")
		}
		refused := httptest.NewRecorder()
		host.HTTPHandler().ServeHTTP(refused, httptest.NewRequest("GET", "/new", nil))
		if refused.Code != 503 || plane.entries.Load() != 1 {
			t.Fatalf("new HTTP entered uncertain owner: status=%d entries=%d", refused.Code, plane.entries.Load())
		}
		if _, err := host.ExecutorView().Execute(context.Background(), &aipapi.Call{}); !errors.Is(err, runtimehost.ErrNoActiveExecutor) || plane.executions.Load() != 1 {
			t.Fatalf("new Executor entered uncertain owner: %v", err)
		}

		closedDependency := false
		host.process.closers = append([]func() error{func() error { closedDependency = true; return nil }}, host.process.closers...)
		done := make(chan error, 1)
		go func() { done <- host.Close(context.Background()) }()
		synctest.Wait()
		if plane.closed.Load() || closedDependency {
			t.Fatal("teardown under held handler/stream")
		}
		close(plane.release)
		<-handlerDone
		if held.Code != 200 {
			t.Fatalf("accepted handler revoked: %d", held.Code)
		}
		synctest.Wait()
		if plane.closed.Load() {
			t.Fatal("stream pin was revoked")
		}
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if closedDependency {
			t.Fatal("dependency closed before source sibling joined")
		}
		select {
		case <-done:
			t.Fatal("Host returned before blocked source joined")
		default:
		}
		close(releaseFetch)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !closedDependency || !plane.closed.Load() {
			t.Fatal("ordered teardown did not finish")
		}
		if host.CanAcquireActive() {
			t.Fatal("old Host resurrected after join")
		}
	})
}

func TestHost_IndependentAndFreshResolvedPolicyRemainHealthy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &http.Client{Transport: policyTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("198.51.100.1"))}, nil
		})}
		var fault atomic.Bool
		old, _, _, _ := newPolicyFailureHost(t, client, &fault)
		other, _, _, _ := newPolicyFailureHost(t, client, &atomic.Bool{})
		defer func() {
			if err := other.Close(context.Background()); err != nil {
				t.Error(err)
			}
		}()
		old.critical.fail()
		if err := old.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		other.HTTPHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/healthy", nil))
		if rec.Code != 200 {
			t.Fatalf("independent Host fenced: %d", rec.Code)
		}
		fault.Store(false) // deliberate resolution precedes fresh construction/reconfiguration
		fresh, _, _, service := newPolicyFailureHost(t, client, &fault)
		defer func() {
			if err := fresh.Close(context.Background()); err != nil {
				t.Error(err)
			}
		}()
		def := policyautomation.SourceDefinition{URL: "https://feed.invalid/a", Mode: "reputation", RefreshInterval: time.Minute, MaxStale: time.Minute}
		if _, err := service.PutSource(context.Background(), "restored", def, management.Grant{Actor: "management-api"}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !fresh.IPBlocks().Denied(netip.MustParseAddr("198.51.100.1")) || fresh.IPBlocks().Denied(netip.MustParseAddr("203.0.113.1")) {
			t.Fatal("fresh explicit policy did not restore expected deny/allow")
		}
		for _, probe := range []struct {
			addr   string
			status int
		}{{"198.51.100.1:1234", 403}, {"203.0.113.1:1234", 200}} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("GET", "/restored", nil)
			req.RemoteAddr = probe.addr
			fresh.HTTPHandler().ServeHTTP(rec, req)
			if rec.Code != probe.status {
				t.Fatalf("fresh source HTTP outcome=%d want %d", rec.Code, probe.status)
			}
		}
		stream, err := fresh.ExecutorView().Execute(context.Background(), &aipapi.Call{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := stream.Recv(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}
		if old.CanAcquireActive() {
			t.Fatal("fresh recovery cleared old terminal fence")
		}
	})
}
