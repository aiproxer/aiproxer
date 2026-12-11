package runtime

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/modelview"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/b2bualineage"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

const prefixReferenceSelector = "capacity:capacity-model"

type prefixFixture struct {
	e               *Executor
	mem             *memory.Store
	gate            *prefixReadinessStore
	st              *b2bua.MemoryStore
	now             time.Time
	ctx             context.Context
	session         aipapi.SessionRef
	opens           atomic.Int32
	touches         atomic.Int32
	continuityClock atomic.Int32
}

type prefixReadinessStore struct {
	*memory.Store
	calls atomic.Int32
	deny  atomic.Bool
}

func (s *prefixReadinessStore) CheckReadiness(ctx context.Context, p domain.PolicyMetadata) error {
	s.calls.Add(1)
	if s.deny.Load() {
		return domain.ErrStorageUnavailable
	}
	return s.Store.CheckReadiness(ctx, p)
}

func newPrefixFixture(t testing.TB, window, ttl time.Duration, seedPolicy ...domain.PolicyMetadata) *prefixFixture {
	t.Helper()
	f := &prefixFixture{now: time.Unix(1700000000, 0)}
	var err error
	f.st, err = b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{TTL: ttl, Now: func() time.Time { f.continuityClock.Add(1); return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	f.mem = memory.New(memory.Options{SimulateDurable: true})
	key := []byte("prefix-reuse-synthetic-test-key-32")
	f.gate = &prefixReadinessStore{Store: f.mem}
	mgr, err := app.NewManager(f.gate, app.NewRandGenerator(key), b2bualineage.New(f.st), app.ManagerConfig{ResumeWindow: window, FingerprintKey: key, StoreDurable: true, ObserveActivityTouch: func(float64) { f.touches.Add(1) }})
	if err != nil {
		t.Fatal(err)
	}
	bus := hooks.New(hooks.Config{})
	f.e = NewExecutor(ExecutorConfig{
		Core: CoreRuntime{Store: f.st, ALegLifecycle: leglifecycle.NewCoordinator(leglifecycle.CoordinatorConfig{}), Now: func() time.Time { return f.now }, Backends: map[string]execbackend.Backend{
			"capacity": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				f.opens.Add(1)
				return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventMessageStarted}, {Kind: aipapi.EventTextDelta, Delta: "ok"}, {Kind: aipapi.EventResponseFinished}}), nil
			}},
		}},
		Routing:   RoutingRuntime{RouteOverrideReader: f.st},
		Security:  SecurityRuntime{SecureSession: mgr, SyntheticLocalPrincipal: true},
		Extension: ExtensionRuntime{Bus: bus, RuntimeSnapshot: extensions.NewRequestRuntimeSnapshot(bus, extensions.SnapshotOptions{Generation: 7})},
	})
	f.ctx = modelview.WithIdentity(t.Context(), modelview.Derive(7, "synthetic-config", "", ""))
	p, err := f.e.PrepareSecureSession(f.ctx, SecureSessionPrepInput{TraceID: "seed"})
	if err != nil {
		t.Fatal(err)
	}
	if len(seedPolicy) != 0 {
		p.beginIn.GlobalPolicy = seedPolicy[0]
	}
	br, err := p.ExecuteBeginTurn(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = p.ResolveALeg(f.ctx, br.Record.ALegID); err != nil {
		t.Fatal(err)
	}
	f.touches.Store(0)
	f.gate.calls.Store(0)
	f.session = aipapi.SessionRef{AuthoritativeSessionID: string(br.Record.SessionID), ResumeToken: string(br.Response.ResumeToken), ALegID: br.Record.ALegID}
	return f
}

func (f *prefixFixture) request(ctx context.Context, session aipapi.SessionRef, selector string) (*prefixReuseRequest, context.Context) {
	return f.e.newPrefixReuseRequest(ctx, "legacy-instance", "chat.completions", session, selector)
}

func prefixCall(s aipapi.SessionRef, selector string) *aipapi.Call {
	return &aipapi.Call{Session: s, Route: aipapi.RouteIntent{Selector: selector}, Items: []aipapi.Item{textMessageItem(aipapi.RoleUser, "synthetic")}}
}

func prefixLegacyBillableCall(s aipapi.SessionRef) aipapi.Call {
	return aipapi.Call{
		Session: s, Route: aipapi.RouteIntent{Selector: prefixReferenceSelector},
		Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("synthetic")}}},
	}
}

func TestPrefixReuse_RealOwnersNoTouch(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, 2*time.Minute)
	before, err := f.mem.LoadByALegID(f.ctx, f.session.ALegID)
	if err != nil {
		t.Fatal(err)
	}
	legBefore, ovBefore, err := f.st.PeekALegRoute(f.ctx, f.session.ALegID)
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Second)
	r, ctx := f.request(f.ctx, f.session, prefixReferenceSelector)
	for range 4 {
		p, ok := r.probe(ctx, f.session, prefixReferenceSelector)
		if !ok || !p.valid(ctx) {
			t.Fatal("real unchanged reference resume must produce usable proof")
		}
		if want := before.LastActivityAt.Add(time.Minute); p.deadline != want {
			t.Fatalf("probe deadline=%v want original owner bound %v", p.deadline, want)
		}
	}
	after, _ := f.mem.LoadByALegID(f.ctx, f.session.ALegID)
	legAfter, ovAfter, _ := f.st.PeekALegRoute(f.ctx, f.session.ALegID)
	if !reflect.DeepEqual(before, after) || legBefore != legAfter || ovBefore != ovAfter || f.touches.Load() != 0 || f.opens.Load() != 0 || f.gate.calls.Load() != 0 {
		t.Fatal("probe mutated authority or admitted a turn")
	}
	if _, ok := r.takeReceipt(ctx); ok {
		t.Fatal("lookup proof is not turn confirmation")
	}
}

func TestPrefixReuse_AuthorityMisses(t *testing.T) {
	for _, tc := range []string{"token", "principal", "tenant", "issuer", "session", "aleg", "absent", "expired", "override", "dynamic", "model-only", "cancelled"} {
		t.Run(tc, func(t *testing.T) {
			f := newPrefixFixture(t, time.Minute, time.Minute)
			s, ctx, selector := f.session, f.ctx, prefixReferenceSelector
			switch tc {
			case "token":
				s.ResumeToken = "wrong"
			case "session":
				s.AuthoritativeSessionID = "wrong"
			case "aleg":
				s.ALegID = "wrong"
			case "absent":
				s.ResumeToken = ""
			case "principal", "tenant", "issuer":
				v := localSyntheticScopeForRuntime()
				if tc == "principal" {
					v.PrincipalID = scope.Known("other")
				}
				if tc == "tenant" {
					v.TenantID = scope.Known("other")
				}
				if tc == "issuer" {
					v.SafeClaims = map[string]string{"issuer": "other"}
				}
				ctx = scope.WithScope(ctx, v)
			case "expired":
				f.now = f.now.Add(time.Minute + time.Nanosecond)
			case "override":
				if _, err := f.st.Replace(ctx, s.ALegID, "capacity:other", f.now); err != nil {
					t.Fatal(err)
				}
			case "dynamic":
				selector = "capacity:capacity-model|capacity:other"
			case "model-only":
				selector = "capacity-model"
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			r, ctx := f.request(ctx, s, selector)
			if _, ok := r.probe(ctx, s, selector); ok {
				t.Fatal("ambiguous/unauthorized input was eligible")
			}
			if f.touches.Load() != 0 || f.opens.Load() != 0 {
				t.Fatal("miss admitted effects")
			}
		})
	}
}

func TestPrefixReuse_ConfirmationSingleUseAndActualBeginTime(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, 2*time.Minute)
	f.now = f.now.Add(10 * time.Second)
	r, ctx := f.request(f.ctx, f.session, prefixReferenceSelector)
	proof, ok := r.probe(ctx, f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("probe miss")
	}
	stream, err := f.e.Execute(ctx, prefixCall(f.session, prefixReferenceSelector))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = aipapi.Collect(ctx, stream); err != nil {
		t.Fatal(err)
	}
	receipt, ok := r.takeReceipt(ctx)
	if !ok {
		t.Fatal("actual successful turn must confirm candidate")
	}
	if want := f.now.Add(time.Minute); receipt.deadline != want {
		t.Fatalf("publication deadline=%v want actual BeginInput.Now bound %v", receipt.deadline, want)
	}
	if !proof.deadline.Before(receipt.deadline) {
		t.Fatal("lookup deadline was refreshed")
	}
	if _, ok = r.takeReceipt(ctx); ok {
		t.Fatal("receipt reused")
	}
	if f.touches.Load() != 1 || f.opens.Load() != 1 {
		t.Fatalf("ordinary turn effects must occur exactly once: touch=%d open=%d", f.touches.Load(), f.opens.Load())
	}
}

func TestPrefixReuse_PolicyDoesNotChangeDecodeIdentity(t *testing.T) {
	policy := app.DefaultGlobalPolicy()
	policy.PolicyVersion = "prior-global-version"
	f := newPrefixFixture(t, time.Minute, time.Minute, policy)
	r, ctx := f.request(f.ctx, f.session, prefixReferenceSelector)
	proof, ok := r.probe(ctx, f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("existing stored-policy session was not eligible")
	}
	rec, err := f.e.SecureSession.LoadByALegID(ctx, f.session.ALegID)
	if err != nil {
		t.Fatal(err)
	}
	s, _, ok := f.e.resolveRequestScope(ctx)
	if !ok {
		t.Fatal("request scope unavailable")
	}
	rec.Policy = app.DefaultGlobalPolicy()
	rec.Policy.PolicyVersion = "current-global-version"
	changed, _, ok := r.current(ctx, rec, s)
	if !ok || changed != proof.key {
		t.Fatal("policy-only change invalidated pure decode identity")
	}
	stream, err := f.e.Execute(ctx, prefixCall(f.session, prefixReferenceSelector))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aipapi.Collect(ctx, stream); err != nil {
		t.Fatal(err)
	}
	receipt, ok := r.takeReceipt(ctx)
	if !ok || receipt.key != proof.key {
		t.Fatal("effective execution policy changed decode publication identity")
	}
	if f.touches.Load() != 1 || f.opens.Load() != 1 {
		t.Fatal("decode reuse bypassed normal turn effects")
	}
	if _, ok := r.takeReceipt(ctx); ok {
		t.Fatal("decode publication receipt was reusable")
	}
}

func TestPrefixReuse_FirstTurnCannotLookupButCanConfirm(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, time.Minute)
	r, ctx := f.request(f.ctx, aipapi.SessionRef{}, prefixReferenceSelector)
	if _, ok := r.probe(ctx, aipapi.SessionRef{}, prefixReferenceSelector); ok {
		t.Fatal("first turn lookup")
	}
	stream, err := f.e.Execute(ctx, prefixCall(aipapi.SessionRef{}, prefixReferenceSelector))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = aipapi.Collect(ctx, stream); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.takeReceipt(ctx); !ok {
		t.Fatal("actual new turn must seed")
	}
}

func TestPrefixReuse_RouteChangeAtNormalBarrierInvalidatesProofAndPublication(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, time.Minute)
	r, ctx := f.request(f.ctx, f.session, prefixReferenceSelector)
	proof, ok := r.probe(ctx, f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("probe miss")
	}
	barrier := newRouteAuthoritySnapshotBarrier()
	ctx = withRouteAuthoritySnapshotBarrier(ctx, barrier)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	defer barrier.releaseWaiters()
	done := make(chan error, 1)
	go func() {
		s, err := f.e.Execute(ctx, prefixCall(f.session, prefixReferenceSelector))
		if err == nil {
			_, err = aipapi.Collect(ctx, s)
		}
		done <- err
	}()
	if err := barrier.waitUntilArrived(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Replace(ctx, f.session.ALegID, "capacity:other", f.now); err != nil {
		t.Fatal(err)
	}
	if proof.valid(ctx) {
		t.Fatal("superseded proof allowed another cache-derived read")
	}
	barrier.releaseWaiters()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, ok := r.takeReceipt(ctx); ok {
		t.Fatal("route changed during normal execution but publication confirmed")
	}
	if f.touches.Load() != 1 || f.opens.Load() != 1 {
		t.Fatal("normal authority/barrier was bypassed or replayed")
	}
}

func TestPrefixReuse_ExpiredProofNeverRefreshes(t *testing.T) {
	for _, bounds := range [][2]time.Duration{{time.Second, time.Minute}, {time.Minute, time.Second}, {0, 0}} {
		t.Run(bounds[0].String()+"/"+bounds[1].String(), func(t *testing.T) {
			f := newPrefixFixture(t, bounds[0], bounds[1])
			r, ctx := f.request(f.ctx, f.session, prefixReferenceSelector)
			p, ok := r.probe(ctx, f.session, prefixReferenceSelector)
			if !ok {
				t.Fatal("probe miss, including zero-policy profile")
			}
			if bounds[0] == 0 && bounds[1] == 0 {
				if !p.deadline.IsZero() {
					t.Fatal("zero policy invented expiry")
				}
				return
			}
			f.now = f.now.Add(time.Second)
			if p.valid(ctx) {
				t.Fatal("proof survived conservative exact owner deadline")
			}
			if _, ok := r.probe(ctx, f.session, prefixReferenceSelector); ok {
				t.Fatal("probe extended owner deadline")
			}
		})
	}
}

func TestPrefixReuse_OpenFailureCannotConfirm(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, time.Minute)
	f.e.Backends["capacity"] = execbackend.Backend{Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
		return nil, errors.New("synthetic failure")
	}}
	r, ctx := f.request(f.ctx, f.session, prefixReferenceSelector)
	if _, err := f.e.Execute(ctx, prefixCall(f.session, prefixReferenceSelector)); err == nil {
		t.Fatal("expected open failure")
	}
	if _, ok := r.takeReceipt(ctx); ok {
		t.Fatal("failed turn confirmed")
	}
}

func TestPrefixReuse_ProfileUsesActualFrozenCapabilities(t *testing.T) {
	for _, name := range []string{"workspace", "required-workspace", "fail-closed", "opener", "classifier", "other-store", "missing-store", "missing-override", "missing-snapshot"} {
		t.Run(name, func(t *testing.T) {
			f := newPrefixFixture(t, time.Minute, time.Minute)
			cfg := ExecutorConfig{Core: f.e.CoreRuntime, Security: f.e.SecurityRuntime, Routing: f.e.RoutingRuntime, Extension: f.e.ExtensionRuntime}
			opts := extensions.SnapshotOptions{Generation: 7}
			switch name {
			case "workspace":
				opts.Workspace = voidWS{}
			case "required-workspace":
				cfg.Security.SecureSessionRequireWorkspaceID = true
			case "fail-closed":
				cfg.Security.SecureSessionWorkspaceResolveFailClosed = true
			case "opener":
				opts.FeaturePlanes = freezeBundle(testFeatureBundle{SessionOpeners: []session.Opener{&captureSessionOpener{}}})
			case "classifier":
				opts.FeaturePlanes = freezeBundle(testFeatureBundle{SessionClassifier: newSpySessionClassifier("classifier", nil)})
			case "other-store":
				other, _ := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
				cfg.Routing.RouteOverrideReader = other
			case "missing-store":
				cfg.Core.Store = nil
			case "missing-override":
				cfg.Routing.RouteOverrideReader = nil
			}
			cfg.Extension.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(cfg.Extension.Bus, opts)
			if name == "missing-snapshot" {
				cfg.Extension.RuntimeSnapshot = nil
			}
			f.e = NewExecutor(cfg)
			r, ctx := f.request(f.ctx, f.session, prefixReferenceSelector)
			if _, ok := r.probe(ctx, f.session, prefixReferenceSelector); ok {
				t.Fatal("unsupported real capability profile probed")
			}
		})
	}
}

func TestPrefixReuse_CurrentRevocationAndRequestIsolation(t *testing.T) {
	for _, name := range []string{"quarantine", "blocked", "expired-block", "automatic-block", "expired-automatic-block", "model-view", "other-request", "other-principal", "cancelled"} {
		t.Run(name, func(t *testing.T) {
			f := newPrefixFixture(t, time.Minute, time.Minute)
			r, ctx := f.request(f.ctx, f.session, prefixReferenceSelector)
			p, ok := r.probe(ctx, f.session, prefixReferenceSelector)
			if !ok {
				t.Fatal("probe miss")
			}
			switch name {
			case "quarantine":
				if err := f.mem.Quarantine(ctx, domain.QuarantineInput{SessionID: domain.SessionID(f.session.AuthoritativeSessionID), TurnID: "synthetic-turn", ReasonCode: "test", EventID: "test", At: f.now}); err != nil {
					t.Fatal(err)
				}
			case "blocked", "expired-block", "automatic-block", "expired-automatic-block":
				var expiry *time.Time
				switch name {
				case "expired-block", "expired-automatic-block":
					v := f.now.Add(-time.Hour)
					expiry = &v
				case "automatic-block":
					v := f.now.Add(time.Hour)
					expiry = &v
				}
				if name == "automatic-block" || name == "expired-automatic-block" {
					prepared, err := leglifecycle.PrepareAutomaticSessionBlocks([]leglifecycle.AutomaticSessionBlock{{SessionBlockKey: leglifecycle.SessionBlockKey{ALegID: f.session.ALegID}, ExpiresAt: *expiry}})
					if err != nil {
						t.Fatal(err)
					}
					f.e.ALegLifecycle.InstallAutomaticSessionBlocks(prepared)
				} else if err := f.e.ALegLifecycle.ApplySessionSnapshot(1, []leglifecycle.SessionBlock{{ALegID: f.session.ALegID, ExpiresAt: expiry}}); err != nil {
					t.Fatal(err)
				}
			case "model-view":
				ctx = modelview.WithIdentity(ctx, modelview.Derive(8, "other-view", "", ""))
			case "other-request":
				_, ctx = f.request(f.ctx, f.session, prefixReferenceSelector)
			case "other-principal":
				ctx = scope.WithScope(ctx, scope.PrincipalScopeView{Origin: scope.OriginClient, PrincipalID: scope.Known("other")})
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if p.valid(ctx) {
				t.Fatal("prior proof remained usable under revoked/changed request authority")
			}
			if name == "expired-block" || name == "automatic-block" || name == "expired-automatic-block" {
				if !f.e.ALegLifecycle.HasSessionBlockEntry(f.session.ALegID) {
					t.Fatal("probe deleted block")
				}
			}
			if name == "automatic-block" || name == "expired-automatic-block" {
				fresh, freshCtx := f.request(ctx, f.session, prefixReferenceSelector)
				if _, ok := fresh.probe(freshCtx, f.session, prefixReferenceSelector); ok {
					t.Fatal("new lookup ignored automatic block")
				}
			}
			if f.touches.Load() != 0 || f.opens.Load() != 0 {
				t.Fatal("validation admitted effects")
			}
		})
	}
}

func TestPrefixReuse_OwnerDeadlineMetadataIsPure(t *testing.T) {
	for _, policy := range []time.Duration{time.Second, 2 * time.Second, 0, -time.Second} {
		t.Run(policy.String(), func(t *testing.T) {
			f := newPrefixFixture(t, policy, policy)
			// Any accidental clock read makes these pure metadata calls fail.
			f.e.Now = func() time.Time { panic("metadata sampled runtime clock") }
			input := time.Now()
			clockBefore := f.continuityClock.Load()
			for range 3 {
				resume := f.e.SecureSession.ResumeDeadline(input)
				aleg := f.st.ALegDeadline(input)
				if f.continuityClock.Load() != clockBefore {
					t.Fatal("deadline sampled continuity clock")
				}
				if policy <= 0 {
					if !resume.IsZero() || !aleg.IsZero() {
						t.Fatal("nonpositive policy added finite bound")
					}
				} else {
					if want := input.Add(policy); resume != want || aleg != want {
						t.Fatal("metadata lost timestamp/monotonic bound")
					}
				}
			}
		})
	}
}

func TestPrefixReuse_BindsEnvelopeAndCandidate(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, time.Minute)
	r, ctx := f.request(f.ctx, f.session, prefixReferenceSelector)
	s := f.session
	s.ClientSessionID = "changed"
	if _, ok := r.probe(ctx, s, prefixReferenceSelector); ok {
		t.Fatal("request envelope switched")
	}
	p, ok := r.probe(ctx, f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("original probe miss")
	}
	other, otherCtx := f.request(f.ctx, f.session, prefixReferenceSelector)
	if p.valid(otherCtx) {
		t.Fatal("proof transferred to another candidate")
	}
	if _, ok = other.takeReceipt(ctx); ok {
		t.Fatal("candidate consumed another request receipt")
	}
}

func TestPrefixReuse_ActualPolicyRejectionCannotConfirm(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, time.Minute)
	r, ctx := f.request(f.ctx, f.session, prefixReferenceSelector)
	if _, ok := r.probe(ctx, f.session, prefixReferenceSelector); !ok {
		t.Fatal("probe miss")
	}
	f.gate.deny.Store(true)
	if _, err := f.e.Execute(ctx, prefixCall(f.session, prefixReferenceSelector)); !errors.Is(err, domain.ErrStorageUnavailable) {
		t.Fatalf("normal authority rejection changed: %v", err)
	}
	if _, ok := r.takeReceipt(ctx); ok {
		t.Fatal("rejected policy confirmed")
	}
	if f.opens.Load() != 0 || f.touches.Load() != 0 || f.gate.calls.Load() != 1 {
		t.Fatal("normal denial path changed")
	}
}

func TestPrefixReuse_AuthorizedKeysRemainIsolated(t *testing.T) {
	f := newPrefixFixture(t, time.Minute, time.Minute)
	v := localSyntheticScopeForRuntime()
	v.TenantID = scope.Known("tenant")
	f.ctx = scope.WithScope(f.ctx, v)
	f.session = prefixSessionForScope(f.ctx, t, f)
	r, ctx := f.request(f.ctx, f.session, prefixReferenceSelector)
	base, ok := r.probe(ctx, f.session, prefixReferenceSelector)
	if !ok {
		t.Fatal("base miss")
	}
	for _, name := range []string{"route", "frontend", "operation", "model-view", "session", "principal", "tenant", "issuer"} {
		t.Run(name, func(t *testing.T) {
			ctx, s, selector := f.ctx, f.session, prefixReferenceSelector
			frontend, operation := "legacy-instance", "chat.completions"
			switch name {
			case "route":
				selector = "capacity:other"
			case "frontend":
				frontend = "other-instance"
			case "operation":
				operation = "other-operation"
			case "model-view":
				ctx = modelview.WithIdentity(ctx, modelview.Derive(8, "other-view", "", ""))
			case "session", "principal", "tenant", "issuer":
				v := localSyntheticScopeForRuntime()
				v.TenantID = scope.Known("tenant")
				switch name {
				case "principal":
					v.PrincipalID = scope.Known("other")
				case "tenant":
					v.TenantID = scope.Known("other")
				case "issuer":
					v.SafeClaims = map[string]string{"issuer": "other"}
				}
				ctx = scope.WithScope(ctx, v)
				prep, err := f.e.PrepareSecureSession(ctx, SecureSessionPrepInput{})
				if err != nil {
					t.Fatal(err)
				}
				br, err := prep.ExecuteBeginTurn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err = prep.ResolveALeg(ctx, br.Record.ALegID); err != nil {
					t.Fatal(err)
				}
				s = aipapi.SessionRef{ResumeToken: string(br.Response.ResumeToken), AuthoritativeSessionID: string(br.Record.SessionID)}
			}
			other, ctx := f.e.newPrefixReuseRequest(ctx, frontend, operation, s, selector)
			proof, ok := other.probe(ctx, s, selector)
			if !ok || proof.key == base.key {
				t.Fatal("authorized distinct scope did not produce an isolated key")
			}
		})
	}
}

var prefixBenchProof prefixScopeProof

func BenchmarkPrefixReuse_RealOwnerProbe(b *testing.B) {
	f := newPrefixFixture(b, time.Minute, time.Minute)
	r, ctx := f.request(f.ctx, f.session, prefixReferenceSelector)
	if _, ok := r.probe(ctx, f.session, prefixReferenceSelector); !ok {
		b.Fatal("positive reference required")
	}
	b.ReportAllocs()
	for b.Loop() {
		var ok bool
		prefixBenchProof, ok = r.probe(ctx, f.session, prefixReferenceSelector)
		if !ok {
			b.Fatal("unexpected miss")
		}
	}
}
