package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/aiproxer/aiproxer/internal/core/modelregistry"
	"github.com/aiproxer/aiproxer/internal/core/modelview"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/workspace"
)

// prefixReuseInfraEligible reports the scope prerequisites shared by both
// prefix-reuse classes: the in-memory continuity owners, the authoritative
// secure-session and A-leg lifecycle owners, and disabled workspace
// resolution (scope keys require an empty workspace). Feature topology does
// not participate here.
func (e *Executor) prefixReuseInfraEligible() bool {
	st, ok := e.Store.(*b2bua.MemoryStore)
	override, same := e.RouteOverrideReader.(*b2bua.MemoryStore)
	s := e.RuntimeSnapshot
	if !ok || st == nil || !same || override != st || s == nil || e.Bus == nil || s.HookBus() != e.Bus || e.SecureSession == nil || e.ALegLifecycle == nil || e.SecureSessionRequireWorkspaceID || e.SecureSessionWorkspaceResolveFailClosed {
		return false
	}
	_, ok = s.Workspace().(workspace.DisabledResolver)
	return ok
}

// canProbePrefixReuse is the strict wire decoder-resume eligibility, frozen
// with the executor generation from actual capabilities rather than feature
// flags. Wire resume skips decoding verified history on the strength of
// pre-decode wire hints, so any hook, transform, opener, preserver or other
// feature topology that could intervene between decode and execution
// rejects the composition; unsupported compositions retain the ordinary
// cold path.
func (e *Executor) canProbePrefixReuse() bool {
	if !e.prefixReuseInfraEligible() {
		return false
	}
	s := e.RuntimeSnapshot
	submit, parts, _, tools := e.Bus.HookChainLengths()
	return submit == 0 && parts == 0 && tools == 0 &&
		len(s.SessionOpeners()) == 0 && len(s.ToolCatalogFilters()) == 0 &&
		len(s.RequestTransforms()) == 0 && len(s.PreRequestHandlers()) == 0 &&
		len(s.RouteHintProviders()) == 0 && len(s.LocalTurnHandlers()) == 0 &&
		len(s.CompactionPreservers()) == 0 && len(s.AttemptTransforms()) == 0 &&
		len(s.SecretGuards()) == 0 && s.SessionClassifier() == nil && s.ControlToolProvider() == nil &&
		e.ConversationBootstrap == nil && e.InterleavedProcessor == nil &&
		e.CompactionDetector == nil && e.AttemptGuard == nil
}

// canDerivePrefixReuse is the post-decode derived-value eligibility. It
// requires only the shared scope infrastructure: every derived lookup and
// publication is revalidated after decode against the actual authoritative
// Begin/route scope and the exact current input frame, so feature topology
// that intervenes after decode can only turn a hit into a miss, never into
// a false reuse. It never by itself authorizes wire decoder resume.
func (e *Executor) canDerivePrefixReuse() bool {
	return e.prefixReuseInfraEligible()
}

func (e *Executor) secureSessionBeginInput(in SecureSessionPrepInput, p execview.PrincipalView, s scope.PrincipalScopeView, ws workspace.WorkspaceView, now time.Time) app.BeginInput {
	return app.BeginInput{
		Now: now, TraceID: strings.TrimSpace(in.TraceID),
		Session: app.SessionWire{
			ClientSessionID: strings.TrimSpace(in.Session.ClientSessionID),
			ContinuityKey:   in.ContinuityKey,
			ALegID:          strings.TrimSpace(in.Session.ALegID),
			SessionID:       strings.TrimSpace(in.Session.AuthoritativeSessionID),
			ResumeToken:     strings.TrimSpace(in.Session.ResumeToken),
		},
		Principal:              principalRefFromScope(p, s),
		Workspace:              domain.WorkspaceRef{ID: strings.TrimSpace(ws.ID)},
		GlobalPolicy:           app.DefaultGlobalPolicy(),
		ClientHints:            domain.ClientHints{ClientSessionID: strings.TrimSpace(in.Session.ClientSessionID)},
		WorkspaceMatchRequired: e.SecureSessionRequireWorkspaceID,
	}
}

type prefixReuseContextKey struct{}

// The request is also the single staged-candidate identity. It retains neither
// a context nor bearer carriers. Only the internal frontend binding creates it.
type prefixReuseRequest struct {
	e                                     *Executor
	frontend, operation, selector         string
	envelope                              [32]byte
	mu                                    sync.Mutex
	started, invalid, confirmed, consumed bool
	lookup                                *prefixScopeKey
	actual                                *prefixTurnReceipt
	store                                 *prefixreuse.Store
	probeInput                            prefixreuse.ProbeInput
	memo                                  *prefixreuse.RequestMemo
	memoLease                             *prefixreuse.Lease
	collectors                            []func() []prefixreuse.DerivedItem
}

type prefixScopeKey struct {
	generation                  *Executor
	frontend, operation         string
	owner                       domain.PrincipalRef
	origin                      scope.Origin
	subject                     scope.SubjectKind
	session                     domain.SessionID
	aleg, selector, wireModel   string
	backend, model, nativeModel string
	revision                    int64
	modelView                   modelview.Identity
	registry, catalog           string
}

type prefixScopeProof struct {
	request  *prefixReuseRequest
	key      prefixScopeKey
	deadline time.Time
}

// Confirmation is necessary, not sufficient, for publication: the frontend
// must additionally prove a successful consumed terminal outcome and active store.
type prefixTurnReceipt struct {
	request  *prefixReuseRequest
	key      prefixScopeKey
	deadline time.Time
}

func (e *Executor) newPrefixReuseRequest(ctx context.Context, frontend, operation string, session aipapi.SessionRef, selector string) (*prefixReuseRequest, context.Context) {
	r := &prefixReuseRequest{e: e, frontend: frontend, operation: operation, selector: strings.TrimSpace(selector), envelope: prefixEnvelope(session, selector)}
	if e == nil || !e.prefixReuseDerivedEligible || frontend == "" || operation == "" || ctx == nil {
		r.invalid = true
	}
	if ctx == nil {
		return r, ctx
	}
	return r, context.WithValue(ctx, prefixReuseContextKey{}, r)
}

func prefixEnvelope(s aipapi.SessionRef, selector string) [32]byte {
	h := sha256.New()
	for _, v := range []string{s.ClientSessionID, s.ContinuityKey, s.ALegID, s.AuthoritativeSessionID, s.ResumeToken, selector} {
		v = strings.TrimSpace(v)
		var n [8]byte
		binary.LittleEndian.PutUint64(n[:], uint64(len(v)))
		_, _ = h.Write(n[:])
		_, _ = h.Write([]byte(v))
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func prefixRequest(ctx context.Context) *prefixReuseRequest {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(prefixReuseContextKey{}).(*prefixReuseRequest)
	return r
}

func prefixReuseInvalidate(ctx context.Context) {
	r := prefixRequest(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	r.invalid = true
	memo, lease := r.memo, r.memoLease
	r.memo, r.memoLease = nil, nil
	r.mu.Unlock()
	r.releaseMemo(memo, lease)
}

func (r *prefixReuseRequest) probe(ctx context.Context, session aipapi.SessionRef, selector string) (prefixScopeProof, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// The pre-decode wire proof exists only under strict decoder-resume
	// eligibility; derived-only requests prove scope post-decode through
	// probeActual instead.
	if r.invalid || !r.e.prefixReuseEligible || r.started || prefixRequest(ctx) != r || r.envelope != prefixEnvelope(session, selector) {
		return prefixScopeProof{}, false
	}
	e := r.e
	s, p, ok := e.resolveRequestScope(ctx)
	if !ok {
		return prefixScopeProof{}, false
	}
	in := e.secureSessionBeginInput(SecureSessionPrepInput{Session: session, ContinuityKey: session.ContinuityKey}, p, s, workspace.WorkspaceView{}, e.now())
	rec, ok := e.SecureSession.CheckResumeEligibility(ctx, in)
	if !ok {
		return prefixScopeProof{}, false
	}
	key, deadline, ok := r.current(ctx, rec, s)
	if !ok {
		return prefixScopeProof{}, false
	}
	if r.lookup != nil && *r.lookup != key {
		r.invalid = true
		return prefixScopeProof{}, false
	}
	r.lookup = &key
	return prefixScopeProof{request: r, key: key, deadline: deadline}, true
}

// probeActual revalidates the post-decode actual scope recorded by
// prefixReuseObserve from the authoritative Begin result. It builds the
// proof only from that actual key, rechecked against current authority;
// wire hints never contribute. It never consumes the turn receipt.
func (r *prefixReuseRequest) probeActual(ctx context.Context) (prefixScopeProof, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.invalid || r.actual == nil || prefixRequest(ctx) != r {
		return prefixScopeProof{}, false
	}
	e := r.e
	s, _, ok := e.resolveRequestScope(ctx)
	if !ok {
		return prefixScopeProof{}, false
	}
	rec, err := e.SecureSession.LoadByALegID(ctx, r.actual.key.aleg)
	if err != nil {
		return prefixScopeProof{}, false
	}
	key, _, ok := r.current(ctx, rec, s)
	if !ok || key != r.actual.key {
		r.invalid = true
		return prefixScopeProof{}, false
	}
	if r.lookup != nil && *r.lookup != key {
		r.invalid = true
		return prefixScopeProof{}, false
	}
	if !prefixBefore(e.now(), r.actual.deadline) {
		return prefixScopeProof{}, false
	}
	return prefixScopeProof{request: r, key: r.actual.key, deadline: r.actual.deadline}, true
}

// current uses only no-touch owners. Positive policies constrain the validated
// timestamps, never the probe time. Zero policies add no owner bound.
func (r *prefixReuseRequest) current(ctx context.Context, rec domain.Record, s scope.PrincipalScopeView) (prefixScopeKey, time.Time, bool) {
	e := r.e
	owner := principalRefFromScope(s.Principal(), s)
	syntheticLocal := owner == (domain.PrincipalRef{ID: syntheticLocalPrincipalID, Issuer: syntheticLocalPrincipalIssuer})
	httpLocal := owner.Issuer == "" && owner.Tenant == "" &&
		e.SessionAuditPolicy.AccessMode == sdkauth.AccessSingleUser &&
		e.SessionAuditPolicy.HandlerKind == sdkauth.HandlerLocalNoop &&
		e.SessionAuditPolicy.RequiredLevel == sdkauth.LevelNone
	local := e.SyntheticLocalPrincipal && s.SubjectKind == scope.SubjectLocal && s.AuthMethod == scope.Known("local_noop") && (syntheticLocal || httpLocal)
	if !s.PrincipalID.IsKnown() || !s.TenantID.IsKnown() && !local || ctx.Err() != nil || execctx.AuxiliaryDepth(ctx) > 0 || s.Origin != scope.OriginClient || !domain.PrincipalIDPresent(owner) || rec.Owner != owner || rec.Status.IsQuarantined() || !rec.ResumeEligible || rec.Workspace.ID != "" || rec.ALegID == "" || rec.SessionID == "" || e.ALegLifecycle.HasSessionBlockEntry(rec.ALegID) {
		return prefixScopeKey{}, time.Time{}, false
	}
	st, ok := e.Store.(*b2bua.MemoryStore)
	if !ok || st == nil {
		return prefixScopeKey{}, time.Time{}, false
	}
	leg, ov, err := st.PeekALegRoute(ctx, rec.ALegID)
	if err != nil || ov.Active {
		return prefixScopeKey{}, time.Time{}, false
	}
	primary, model, reg, cat, ok := r.route(ctx)
	if !ok {
		return prefixScopeKey{}, time.Time{}, false
	}
	deadline := prefixDeadline(e.SecureSession.ResumeDeadline(rec.LastActivityAt), st.ALegDeadline(leg.LastSeenAt))
	if d, ok := ctx.Deadline(); ok {
		deadline = prefixDeadline(deadline, d)
	}
	if !prefixBefore(e.now(), deadline) {
		return prefixScopeKey{}, time.Time{}, false
	}
	return prefixScopeKey{generation: e, frontend: r.frontend, operation: r.operation, owner: rec.Owner, origin: s.Origin, subject: s.SubjectKind, session: rec.SessionID, aleg: rec.ALegID, selector: r.selector, wireModel: primary.WireModel(), backend: primary.Backend, model: primary.Model, nativeModel: primary.NativeModel, revision: ov.Revision, modelView: model, registry: reg, catalog: cat}, deadline, true
}

func (r *prefixReuseRequest) route(ctx context.Context) (routing.Primary, modelview.Identity, string, string, bool) {
	e := r.e
	id, hasID := modelview.FromContext(ctx)
	reg, _ := modelregistry.BoundViewFromContext(ctx)
	cat, _ := modelcatalog.BoundViewFromContext(ctx)
	if hasID && (id.RegistryGeneration != reg.Generation() || id.CatalogGeneration != cat.Generation()) {
		return routing.Primary{}, id, "", "", false
	}
	if _, err := routing.DefaultRouteFallback(ctx); err != nil {
		return routing.Primary{}, id, "", "", false
	}
	var resolver routing.NativeModelResolver
	if rr, ok := routing.NativeModelResolverFromContext(ctx); ok {
		// Only the immutable existing registry view is understood here. Unknown
		// resolver implementations are never invoked to establish early authority.
		v, ok := rr.(modelregistry.BoundView)
		if !ok || v.Generation() != reg.Generation() {
			return routing.Primary{}, id, "", "", false
		}
		resolver = v
	}
	// The shared preparation honors origin-dependent aliases/default bindings.
	// No execution-class resolver is needed for the only eligible shape: a direct primary.
	sel, err := routing.PrepareSelector(r.selector, e.routeAliases(ctx), e.DefaultBackend, nil, config.ExecutionCompositionSafe, routing.DefaultRouteModelResolver(ctx, resolver))
	if err != nil || len(sel.Alternatives) != 1 || sel.Alternatives[0].Primary == nil || sel.Affinity != routing.AffinityNone {
		return routing.Primary{}, id, "", "", false
	}
	p := sel.Alternatives[0].Primary
	if p.Backend == "" || p.Model == "" || len(p.Params) != 0 {
		return routing.Primary{}, id, "", "", false
	}
	if _, ok := e.Backends[p.Backend]; !ok {
		return routing.Primary{}, id, "", "", false
	}
	return *p, id, reg.Generation(), cat.Generation(), true
}

func prefixBefore(now, deadline time.Time) bool { return deadline.IsZero() || now.Before(deadline) }
func prefixDeadline(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

func (p prefixScopeProof) valid(ctx context.Context) bool {
	r := p.request
	if r == nil || prefixRequest(ctx) != r {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.invalid || !prefixBefore(r.e.now(), p.deadline) {
		return false
	}
	s, _, ok := r.e.resolveRequestScope(ctx)
	if !ok {
		return false
	}
	rec, err := r.e.SecureSession.LoadByALegID(ctx, p.key.aleg)
	if err != nil {
		return false
	}
	key, _, ok := r.current(ctx, rec, s)
	if !ok || key != p.key {
		r.invalid = true
		return false
	}
	return true
}

func prefixReuseStart(ctx context.Context, e *Executor, call *aipapi.Call) {
	r := prefixRequest(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.e != e || r.started || call == nil || r.envelope != prefixEnvelope(call.Session, call.Route.Selector) {
		r.invalid = true
	}
	r.started = true
}

func prefixReuseObserve(ctx context.Context, e *Executor, prep *PreparedSecureSession, br app.BeginResult, leg b2bua.ALegRecord, route routeAuthoritySnapshot) {
	r := prefixRequest(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.invalid || r.e != e {
		return
	}
	key, _, ok := r.current(ctx, br.Record, prep.scope)
	if !ok || route.active() || route.State.Revision != key.revision || leg.ALegID != key.aleg || r.lookup != nil && *r.lookup != key {
		r.invalid = true
		return
	}
	st, ok := e.Store.(*b2bua.MemoryStore)
	if !ok || st == nil {
		r.invalid = true
		return
	}
	deadline := prefixDeadline(e.SecureSession.ResumeDeadline(prep.beginIn.Now), st.ALegDeadline(leg.LastSeenAt))
	if d, ok := ctx.Deadline(); ok {
		deadline = prefixDeadline(deadline, d)
	}
	r.actual = &prefixTurnReceipt{request: r, key: key, deadline: deadline}
}

func prefixReuseConfirm(ctx context.Context, e *Executor, prep *preparedRequest, plan *routePlanState) {
	r := prefixRequest(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.invalid || r.e != e || r.actual == nil || plan == nil || plan.sel == nil || len(plan.sel.Alternatives) != 1 || plan.sel.Alternatives[0].Primary == nil {
		return
	}
	primary := plan.sel.Alternatives[0].Primary
	key := r.actual.key
	if prep.call.Route.Selector != r.selector || primary.Backend != key.backend || primary.Model != key.model || primary.NativeModel != key.nativeModel || primary.WireModel() != key.wireModel || !prefixBefore(e.now(), r.actual.deadline) {
		r.invalid = true
		return
	}
	r.confirmed = true
}

func (r *prefixReuseRequest) takeReceipt(ctx context.Context) (prefixTurnReceipt, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if prefixRequest(ctx) != r || r.invalid || !r.confirmed || r.consumed || r.actual == nil || !prefixBefore(r.e.now(), r.actual.deadline) {
		return prefixTurnReceipt{}, false
	}
	s, _, ok := r.e.resolveRequestScope(ctx)
	if !ok {
		return prefixTurnReceipt{}, false
	}
	rec, err := r.e.SecureSession.LoadByALegID(ctx, r.actual.key.aleg)
	if err != nil {
		return prefixTurnReceipt{}, false
	}
	key, _, ok := r.current(ctx, rec, s)
	if !ok || key != r.actual.key {
		r.invalid = true
		return prefixTurnReceipt{}, false
	}
	r.consumed = true
	return *r.actual, true
}
