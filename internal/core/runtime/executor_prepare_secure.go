package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"

	"github.com/aiproxer/aiproxer/internal/core/routing"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	coretraffic "github.com/aiproxer/aiproxer/internal/core/traffic"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	sdk "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/prerequest"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/routehint"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcatalog"
	sdktraffic "github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
	aipworkspace "github.com/aiproxer/aiproxer/pkg/aipsdk/workspace"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
)

const (
	syntheticLocalPrincipalID     = "local-dev"
	syntheticLocalPrincipalIssuer = "aip-localhost"
)

// SecureSessionPrepInput carries fact-based inputs required to prepare a secure-session turn
// for a canonical request.
type SecureSessionPrepInput struct {
	TraceID       string
	Session       aipapi.SessionRef
	ContinuityKey string
}

// PreparedSecureSession holds the pre-turn resolution state before BeginTurn commit.
// Preparation performs scope/principal resolution, context diagnostic binding, session openers,
// and workspace resolution, but strictly DOES NOT invoke BeginTurn or mutate session/store state
// (Requirements 6.2, 14.1, 19).
type PreparedSecureSession struct {
	executor           *Executor
	outCtx             context.Context
	traceID            string
	principal          execview.PrincipalView
	hasPrincipal       bool
	scope              scope.PrincipalScopeView
	wsView             aipworkspace.WorkspaceView
	preSession         session.SessionView
	beginIn            app.BeginInput
	nativeSessionGroup string
}

func (p *PreparedSecureSession) Context() context.Context              { return p.outCtx }
func (p *PreparedSecureSession) TraceID() string                       { return p.traceID }
func (p *PreparedSecureSession) Principal() execview.PrincipalView     { return p.principal }
func (p *PreparedSecureSession) HasPrincipal() bool                    { return p.hasPrincipal }
func (p *PreparedSecureSession) Scope() scope.PrincipalScopeView       { return p.scope }
func (p *PreparedSecureSession) Workspace() aipworkspace.WorkspaceView { return p.wsView }
func (p *PreparedSecureSession) PreSession() session.SessionView       { return p.preSession }
func (p *PreparedSecureSession) BeginInput() app.BeginInput            { return p.beginIn }

func (p *PreparedSecureSession) groupForTurn(br app.BeginResult) string {
	if !br.IsNew {
		return ""
	}
	return p.nativeSessionGroup
}

func (p *PreparedSecureSession) ExecuteBeginTurn(ctx context.Context) (app.BeginResult, error) {
	return p.executeBeginTurn(ctx, false)
}

func (p *PreparedSecureSession) executeBeginTurn(ctx context.Context, retain bool) (app.BeginResult, error) {
	if p == nil || p.executor == nil || p.executor.SecureSession == nil {
		return app.BeginResult{}, fmt.Errorf("executor: secure session manager is required")
	}
	e := p.executor
	execCtx := p.outCtx
	if ctx != nil {
		execCtx = ctx
	}
	var br app.BeginResult
	var err error
	if retain {
		br, err = e.SecureSession.BeginRetainedTurn(execCtx, p.beginIn)
	} else {
		br, err = e.SecureSession.BeginTurn(execCtx, p.beginIn)
	}
	if err != nil {
		mapped := err
		if e != nil && e.SessionDenialMapper != nil {
			mapped = e.SessionDenialMapper(err)
		}
		if e != nil && e.SecureSessionMetrics != nil {
			if errors.Is(err, domain.ErrStorageUnavailable) {
				e.SecureSessionMetrics.ObserveStorageUnavailable()
			}
			code := aipapi.SessionDenialPublicCode(mapped)
			if code == "" {
				code = "unknown"
			}
			e.SecureSessionMetrics.ObserveBeginTurnDenied(code)
		}
		if e != nil && e.Log != nil {
			logCode := aipapi.SessionDenialPublicCode(mapped)
			if logCode == "" {
				logCode = "unknown"
			}
			e.Log.InfoContext(execCtx, "secure_session: begin turn denied", "code", logCode, "trace_id", strings.TrimSpace(p.traceID), "client_session_id", HashOpaqueIDForLog(p.beginIn.Session.ClientSessionID))
		}
		return app.BeginResult{}, fmt.Errorf("executor: secure session: %w", mapped)
	}
	if metrics := e.SecureSessionMetrics; metrics != nil {
		observe := metrics.ObserveBeginTurnResume
		if br.IsNew {
			observe = metrics.ObserveBeginTurnNew
		}
		if err := safety.Call(safety.BoundaryWorker, "secure_session_begin_metric", func() error {
			observe()
			return nil
		}); err != nil && e.Log != nil {
			_ = safety.Call(safety.BoundaryWorker, "secure_session_begin_metric_diagnostic", func() error {
				e.Log.ErrorContext(execCtx, "secure-session begin metric failed", "error", err)
				return nil
			})
		}
	}
	return br, nil
}

func (p *PreparedSecureSession) ResolveALeg(ctx context.Context, alegID string) (b2bua.ALegRecord, routeAuthoritySnapshot, error) {
	if p == nil || p.executor == nil || p.executor.Store == nil {
		return b2bua.ALegRecord{}, routeAuthoritySnapshot{}, fmt.Errorf("executor: store is required to fetch a-leg")
	}
	e := p.executor
	execCtx := p.outCtx
	if ctx != nil {
		execCtx = ctx
	}
	aLeg, err := e.Store.FetchALeg(execCtx, alegID)
	if err != nil {
		return b2bua.ALegRecord{}, routeAuthoritySnapshot{}, fmt.Errorf("executor: fetch a-leg after secure session: %w", err)
	}
	if e.lifecycleCoordinator().SessionBlockedFor(aLeg.ALegID, p.scope) {
		return b2bua.ALegRecord{}, routeAuthoritySnapshot{}, e.sessionBlockDenied(execCtx, aLeg.ALegID)
	}
	routeAuth, err := e.snapshotRouteOverride(execCtx, aLeg.ALegID)
	if err != nil {
		return b2bua.ALegRecord{}, routeAuthoritySnapshot{}, err
	}
	if err := waitRouteAuthoritySnapshotBarrier(execCtx, aLeg.ALegID); err != nil {
		return b2bua.ALegRecord{}, routeAuthoritySnapshot{}, fmt.Errorf("executor: route authority snapshot barrier: %w", err)
	}
	return aLeg, routeAuth, nil
}

func (p *PreparedSecureSession) BindSession(br app.BeginResult, aLeg b2bua.ALegRecord) session.SessionView {
	s := p.preSession
	s.ALegID = aLeg.ALegID
	s.AuthoritativeSessionID = string(br.Record.SessionID)
	s.IsNew = br.IsNew
	s.AuthoritativeFirstTurn = br.IsNew
	s.ResumeEligible = br.Record.ResumeEligible
	s.TurnID = string(br.TurnID)
	s.WorkspaceID = strings.TrimSpace(p.wsView.ID)
	return s
}

func (p *PreparedSecureSession) SecureTurn(br app.BeginResult) execctx.SecureSessionTurn {
	return execctx.SecureSessionTurn{
		SessionID: br.Record.SessionID,
		TurnID:    br.TurnID,
		Policy:    br.EffectivePolicy,
	}
}

// PersistFrontendIngressFact appends the customer FE-ingress journal fact
// when a MeteringRecorder is configured and binds its FactID (Requirements 15.1–15.3, 19).
func (p *PreparedSecureSession) PersistFrontendIngressFact(ctx context.Context, holder *checkpoint.RequestHolder) (string, error) {
	if p == nil || p.executor == nil {
		return "", fmt.Errorf("executor: executor is required")
	}
	execCtx := p.outCtx
	if ctx != nil {
		execCtx = ctx
	}
	return p.executor.persistFrontendIngressFact(execCtx, holder)
}

// PrepareSecureSession prepares fact-based inputs for secure-session execution.
// It executes scope resolution, session openers, and workspace resolution, but
// strictly DOES NOT call BeginTurn or mutate session/store state (Requirements 6.2, 14.1, 19).
func (e *Executor) PrepareSecureSession(ctx context.Context, in SecureSessionPrepInput) (*PreparedSecureSession, error) {
	if e == nil || e.SecureSession == nil {
		return nil, fmt.Errorf("executor: secure session manager is required")
	}

	ctx, nativeHint := affinity.TakeNativeHint(ctx)
	traceID := strings.TrimSpace(in.TraceID)
	outCtx := ctx
	var principal execview.PrincipalView
	hasPrincipal := false
	var reqScope scope.PrincipalScopeView
	if s, p, ok := e.resolveRequestScope(ctx); ok {
		reqScope, principal, hasPrincipal, outCtx = s, p, true, scope.WithScope(execview.WithPrincipal(outCtx, p), s)
	}
	outCtx = diag.WithCallDiag(outCtx, traceID, "")

	preSession := session.SessionView{
		AuthoritativeSessionID: strings.TrimSpace(in.Session.AuthoritativeSessionID),
		ClientSessionHint:      strings.TrimSpace(in.Session.ClientSessionID),
		ALegID:                 "",
		IsNew:                  false,
		ResumeEligible:         false,
	}

	snap := e.RuntimeSnapshot
	if snap != nil {
		openIn := session.OpenInput{TraceID: traceID, Principal: principal, Session: preSession}
		openRes := extensions.RunSessionOpenStage(
			outCtx,
			e.Log,
			e.ExtensionMetrics,
			snap.SessionOpeners(),
			openIn,
		)
		if len(openRes.SessionLabelUpserts) > 0 {
			if preSession.Labels == nil {
				preSession.Labels = make(map[string]string, len(openRes.SessionLabelUpserts))
			}
			maps.Copy(preSession.Labels, openRes.SessionLabelUpserts)
		}
	}

	var wsView aipworkspace.WorkspaceView
	if snap != nil {
		wsStart := time.Now()
		wsCtx, wsSpan := otel.Tracer(otelScopeExecutor).Start(outCtx, "aip.executor.workspace_resolve")
		var werr error
		wsView, werr = snap.Workspace().Resolve(wsCtx)
		outcome := "ok"
		if werr != nil {
			if e != nil && e.SecureSessionWorkspaceResolveFailClosed {
				outcome = "fail_closed"
				wsSpan.RecordError(werr)
				wsSpan.SetStatus(codes.Error, "workspace resolve failed")
				wsSpan.End()
				outCtx = wsCtx
				if e.ExtensionMetrics != nil {
					e.ExtensionMetrics.ObserveStage(extensions.MetricsStageWorkspaceResolve, outcome, time.Since(wsStart).Seconds())
				}
				mapped := domain.ErrWorkspaceUnresolved
				if e.SessionDenialMapper != nil {
					mapped = e.SessionDenialMapper(domain.ErrWorkspaceUnresolved)
				}
				if e.SecureSessionMetrics != nil {
					code := aipapi.SessionDenialPublicCode(mapped)
					if code == "" {
						code = "unknown"
					}
					e.SecureSessionMetrics.ObserveBeginTurnDenied(code)
				}
				if e.Log != nil {
					e.Log.InfoContext(outCtx, "secure_session: workspace resolve denied", "code", aipapi.SessionDenialPublicCode(mapped), "trace_id", strings.TrimSpace(traceID), "error", werr)
				}
				return nil, fmt.Errorf("executor: secure session: %w", mapped)
			}
			outcome = "fail_open"
			if e.Log != nil {
				e.Log.DebugContext(wsCtx, "workspace: resolve error (fail-open)", "error", werr)
			}
			wsSpan.RecordError(werr)
			wsSpan.SetStatus(codes.Error, "workspace resolve failed")
		} else {
			wsSpan.SetStatus(codes.Ok, "")
		}
		wsSpan.End()
		outCtx = wsCtx
		if e.ExtensionMetrics != nil {
			e.ExtensionMetrics.ObserveStage(extensions.MetricsStageWorkspaceResolve, outcome, time.Since(wsStart).Seconds())
		}
	}

	beginIn := e.secureSessionBeginInput(in, principal, reqScope, wsView, e.now())

	var nativeSessionGroup string
	if reqScope.Origin == scope.OriginClient && reqScope.AuthMethod.String() != "local_noop" {
		owner := beginIn.Principal
		nativeSessionGroup = e.NativeHintKey.Group(nativeHint, owner.Tenant, owner.Issuer, owner.ID, reqScope.TenantID.IsKnown())
	}

	return &PreparedSecureSession{
		nativeSessionGroup: nativeSessionGroup,
		executor:           e,
		outCtx:             outCtx,
		traceID:            traceID,
		principal:          principal,
		hasPrincipal:       hasPrincipal,
		scope:              reqScope,
		wsView:             wsView,
		preSession:         preSession,
		beginIn:            beginIn,
	}, nil
}

func (e *Executor) prepareSubmitAndALegSecure(
	ctx context.Context,
	bus *hooks.Bus,
	call *aipapi.Call,
	releaseTurn *func(),
) (
	ibt *identityBoundTurn,
	workingCall *aipapi.Call,
	outCtx context.Context,
	err error,
) {
	snap := e.RuntimeSnapshot
	work := *call
	// The frontend's route and origin are the baseline the final authority is
	// measured against: a hook that rewrites the selector, or an administrator's
	// route override, replaces them.
	frontendOrigin := routing.RouteOriginFromContext(ctx)
	frontendSelector := strings.TrimSpace(call.Route.Selector)
	traceID := strings.TrimSpace(work.ID)
	if traceID == "" {
		traceID = diag.RequestCallID(work.ID)
	}
	work.ID, call.ID = traceID, traceID

	prep, err := e.PrepareSecureSession(ctx, SecureSessionPrepInput{
		TraceID:       traceID,
		Session:       work.Session,
		ContinuityKey: work.Session.ContinuityKey,
	})
	if err != nil {
		return nil, nil, ctx, err
	}
	outCtx = prep.Context()

	br, err := prep.executeBeginTurn(outCtx, releaseTurn != nil)
	if err != nil {
		return nil, nil, outCtx, err
	}
	if releaseTurn != nil {
		*releaseTurn = br.RetentionRelease()
	}

	work.Session.AuthoritativeSessionID = string(br.Record.SessionID)
	work.Session.ALegID = strings.TrimSpace(br.Record.ALegID)
	work.Session.ResumeToken = ""

	aLeg, routeAuth, err := prep.ResolveALeg(outCtx, br.Record.ALegID)
	if err != nil {
		if errors.Is(err, leglifecycle.ErrSessionBlocked) {
			e.finishBlockedSessionTurn(outCtx, prep.SecureTurn(br))
		}
		return nil, nil, outCtx, err
	}

	prefixReuseObserve(outCtx, e, prep, br, aLeg, routeAuth)

	work.Session.ContinuityKey = strings.TrimSpace(aLeg.ContinuityKey)
	work.Session.ALegID = aLeg.ALegID

	// Preserve unaugmented customer request for ingress accounting (P2) and
	// semantic delta preservation (P1). The pre-open observer may append a
	// proxy-generated continuity block; that block must not contaminate the
	// customer-perspective checkpoint nor cause the semantic source watermark
	// to be consumed before RequestOpened extracts user decisions/constraints.
	// Capture the immutable customer view before mutation and keep it for
	// metering and ingress provenance.
	// Request-local ingress snapshot (ibt.ingressCall below): shares
	// immutable Parameters bytes with work; later stages mutate work's own
	// Tools slice/fields wholesale, never Parameters bytes in place.
	unaugmentedForIngress := cloneCallSharingToolParameters(work)

	// TP-2 pre-open seam: after the per-turn override snapshot and route
	// authority barrier (inside ResolveALeg) and before secret-guard, submit,
	// request stages and route-plan construction. Runs once per logical request
	// (prepare runs once; retries reuse prep), before the primary B-leg opens.
	// Fail-open: preserver errors never propagate; auxiliary turns skipped
	// inside the observer.
	// execctx views attach later, so carry the minimal trusted session view
	// (authoritative IDs plus session-open label upserts) on the observer ctx;
	// pre-open policy then sees the same session overrides as post-open.
	// P1: The real preserver's BeforeRequest would commit the source high
	// watermark based on the current call. That would make source.Prepare in
	// RequestOpened see original items as already processed (injection only
	// appends a developer item) and submit an empty SanitizedDelta while still
	// being extraction-eligible via previewBound. Preserve the staged delta
	// until successful open by not consuming watermark during preparation; the
	// plugin's BeforeRequest is changed to stage without advancing the watermark.
	// P2: Metering must use the unaugmented customer view, not the injected one.
	// One label projection feeds both the per-turn compaction gate below and the
	// session view the preservation callbacks later observe, so gate and
	// callbacks cannot resolve different policy.
	policyLabels := policyLabelsFromMetadata(br.EffectivePolicy)
	compaction := e.prepareCompactionTurn(outCtx, session.SessionView{
		AuthoritativeSessionID: work.Session.AuthoritativeSessionID,
		ALegID:                 aLeg.ALegID,
		TurnID:                 string(br.TurnID),
		Labels:                 prep.PreSession().Labels,
	}, policyLabels, traceID, aLeg.ALegID, &work)

	preSession := prep.BindSession(br, aLeg)
	secureTurn := prep.SecureTurn(br)
	secureTurnOK := true

	ibt, err = newIdentityBoundTurn(traceID, &work, prep.Principal(), prep.Scope(), prep.HasPrincipal(), prep.Workspace(), aLeg, routeAuth, secureTurn, secureTurnOK, preSession)
	if err != nil {
		return nil, nil, outCtx, fmt.Errorf("executor: create identity bound turn: %w", err)
	}
	ibt.compaction = compaction
	logicalRoute, routeProvenance := ibt.routeAuth.policyBinding()
	ibt.policyTurn = policydecision.NewTurn(policydecision.TurnFacts{
		Scope: ibt.scope, LogicalRoute: logicalRoute, RouteProvenance: routeProvenance,
		SessionKnown: true, SessionID: string(br.Record.SessionID),
		SessionTenant: br.Record.Owner.Tenant, SessionIssuer: br.Record.Owner.Issuer,
		SessionPrincipal: br.Record.Owner.ID, SessionWorkspace: br.Record.Workspace.ID,
	})
	outCtx = policydecision.WithTurn(outCtx, ibt.policyTurn)
	var baseEvidence *extensions.DecisionEvidence
	workingCall = &work
	if snap != nil {
		guardViews := execctx.Views{
			Principal: ibt.principal,
			Scope:     ibt.scope,
			Session:   ibt.preSession,
			Attempt:   execview.AttemptView{TraceID: ibt.traceID},
			Workspace: ibt.workspace,
		}
		baseEvidence = &extensions.DecisionEvidence{
			Emitter:       e.policyEvidenceEmitter(snap),
			Views:         guardViews,
			TimeoutBudget: snap.TimeoutBudgetSource(),
			TimeoutGuard:  snap.ProviderTimeoutGuard(),
		}
		outCtx = extensions.WithDecisionEvidence(outCtx, baseEvidence)
		if err := e.runSecretGuardStage(outCtx, workingCall, secretGuardStageInput{
			TraceID:   ibt.traceID,
			Principal: ibt.principal,
			Scope:     ibt.scope,
			Session:   ibt.preSession,
			Workspace: ibt.workspace,
			SessionID: ibt.secureTurn.SessionID,
			TurnID:    ibt.secureTurn.TurnID,
		}); err != nil {
			return nil, nil, outCtx, err
		}
	}
	// Stage session_classification sits after secret_guard and before submit_request
	// (design "Current extension ordering" / "Canonical Execution Integration"):
	// the authoritative secure session, A-leg and workspace are already bound, and
	// no classification evaluation may observe or precede secret-guard processing.
	// A validated result is projected onto ibt.preSession here so every later
	// same-turn view observes one immutable classification. The stage returns
	// nothing: a missing plane is a no-op and a classifier/store/remote failure
	// never rejects the request.
	e.runSessionClassificationStage(outCtx, workingCall, ibt)
	// Meter only the unaugmented customer view, not proxy-appended continuity.
	outCtx, _, err = captureFrontendIngressBeforeSubmit(outCtx, unaugmentedForIngress, ibt.scope, e.now())
	if err != nil {
		return nil, nil, outCtx, err
	}
	outCtx, err = e.admitRequestAuthority(outCtx, workingCall.ID, ibt.aLeg.ALegID, ibt.traceID, ibt.scope, &unaugmentedForIngress)
	if err != nil {
		return nil, nil, outCtx, err
	}
	authorityHandedOff := false
	defer func() {
		if !authorityHandedOff {
			_ = e.releaseRequestAuthority(outCtx)
		}
	}()
	failAfterRequestAdmit := func(err error) (*identityBoundTurn, *aipapi.Call, context.Context, error) {
		return nil, nil, outCtx, err
	}
	submitMeta := &sdk.SubmitMeta{TraceID: ibt.traceID, Annotations: map[string]string{}}
	if e.Log != nil {
		outCtx = hooks.WithDiagnosticsLogger(outCtx, e.Log)
	}
	if snap != nil {
		submitViews := execctx.Views{
			Principal:   ibt.principal,
			Scope:       ibt.scope,
			Session:     ibt.preSession,
			Attempt:     execview.AttemptView{TraceID: ibt.traceID},
			Workspace:   ibt.workspace,
			Annotations: submitMeta.Annotations,
		}
		baseEvidence = baseEvidence.WithViews(submitViews)
		outCtx = extensions.WithDecisionEvidence(outCtx, baseEvidence)
		outCtx = hooks.WithSubmitEvidence(outCtx, extensions.NewSubmitEvidenceFunc(baseEvidence))
	}
	if err := bus.RunSubmit(outCtx, workingCall, submitMeta); err != nil {
		return failAfterRequestAdmit(err)
	}
	if snap != nil {
		bundle := coretraffic.PortBundleFromSnapshot(snap)
		if !bundle.EmitIsNoop() {
			ctpCall := *workingCall
			ctpSess := workingCall.Session
			ctpSess.ResumeToken = ""
			ctpCall.Session = ctpSess
			if rawPayload, jerr := aipapi.MarshalCallJSON(&ctpCall); jerr == nil {
				meta := sdktraffic.CaptureMeta{
					TraceID:     ibt.traceID,
					ALegID:      strings.TrimSpace(ibt.aLeg.ALegID),
					SessionID:   ctpCall.Session.CorrelationID(),
					PrincipalID: strings.TrimSpace(ibt.principal.ID),
					Scope:       ibt.scope.Clone(),
				}
				bundle.Emit(
					outCtx,
					sdktraffic.LegCTP,
					meta,
					"aip/canonical+json",
					"application/json",
					rawPayload,
				)
			} else if e.Log != nil {
				e.Log.DebugContext(outCtx, "submit traffic marshal skipped", "leg", sdktraffic.LegCTP, "error", jerr)
			}
		}
	}
	// Retain the unaugmented clone directly as the ingress view instead of
	// cloning it again: unaugmentedForIngress already clones work's Tools
	// slice and every other mutable field (only immutable Parameters bytes
	// are shared), no workingCall mutation can reach it, admission is the
	// last writer, and the only later use reads it as the cache-control
	// baseline. Clone isolation for ingressCall is therefore unchanged.
	ibt.ingressCall = &unaugmentedForIngress
	if err := e.selectLocalAndBootstrap(outCtx, ibt, workingCall, frontendSelector); err != nil {
		return failAfterRequestAdmit(err)
	}
	if snap != nil {
		// --- Task 3.2 seam: snapshot once after authoritative A-leg resolution ---
		// Preserve ingress before projection; project exclusion+steering ONCE
		// before backend request/pre-request transforms, context estimation,
		// billing, routing/capability/baseline. Fail closed on snapshot/
		// projection errors; evidence stays bounded content-free.
		// P2: ingress is customer perspective (unaugmented); backend is the
		// augmented workingCall that already carries the continuity block.
		// Request-local backend scratch: snapshot/projection and the
		// catalog, request-transform, and pre-request stages below replace
		// Tools wholesale on this clone's own slice if they change tools.
		backendClone := cloneCallSharingToolParameters(*workingCall)
		var filtered aipapi.Call
		snapView, projEv, projected, perr := e.snapshotAndProjectViews(outCtx, ibt.aLeg.ALegID, backendClone, &filtered)
		if perr != nil {
			return failAfterRequestAdmit(perr)
		}
		ibt.conversationSnapshot = snapView
		ibt.conversationEvidence = projEv
		ibt.conversationSummary = newConversationProjectionSummary(snapView, projEv)
		ibt.convSnapshotSet = true
		ibt.conversationFilteredBaseline = &filtered
		conversationprojection.ApplyDirectiveProjection(outCtx, backendClone, projected, projEv, false)
		backendClone = projected
		workingCall = &backendClone
		ann := maps.Clone(submitMeta.Annotations)
		if ann == nil {
			ann = make(map[string]string, len(submitMeta.Annotations))
		}
		reqMeta := request.RequestMeta{
			TraceID:     ibt.traceID,
			Annotations: ann,
			Principal:   ibt.principal,
			Scope:       ibt.scope,
			Session:     ibt.preSession,
			Workspace:   ibt.workspace,
		}
		if reqMeta.Annotations == nil {
			reqMeta.Annotations = make(map[string]string, len(submitMeta.Annotations))
		}
		pdViews := decisionViewsFromRequestMeta(reqMeta, execview.AttemptView{TraceID: ibt.traceID})
		outCtx = extensions.WithDecisionEvidence(outCtx, baseEvidence.WithViews(pdViews))
		catalogMeta := toolcatalog.CatalogMeta{
			TraceID:     ibt.traceID,
			Annotations: ann,
			Principal:   ibt.principal,
			Session:     ibt.preSession,
			Workspace:   ibt.workspace,
		}
		catSvc := toolcatalog.Services{State: snap.State(), Aux: snap.Aux()}
		if err := extensions.RunToolCatalogFilterStage(
			outCtx,
			e.Log,
			e.ExtensionMetrics,
			snap.ToolCatalogFilters(),
			workingCall,
			catalogMeta,
			catSvc,
		); err != nil {
			return failAfterRequestAdmit(err)
		}
		reqSvc := request.Services{State: snap.State(), Aux: snap.Aux()}
		if err := extensions.RunRequestTransformStage(
			outCtx,
			e.Log,
			e.ExtensionMetrics,
			snap.RequestTransforms(),
			workingCall,
			reqMeta,
			reqSvc,
		); err != nil {
			return failAfterRequestAdmit(err)
		}
		preMeta := prerequest.Meta{
			TraceID:        ibt.traceID,
			Annotations:    ann,
			Principal:      ibt.principal,
			Scope:          ibt.scope,
			Session:        ibt.preSession,
			Workspace:      ibt.workspace,
			AuxiliaryDepth: execctx.AuxiliaryDepth(outCtx),
		}
		preSvc := prerequest.Services{State: snap.State(), Aux: snap.Aux()}
		if err := extensions.RunPreRequestStage(
			outCtx,
			e.Log,
			e.ExtensionMetrics,
			snap.PreRequestHandlers(),
			workingCall,
			preMeta,
			preSvc,
		); err != nil {
			return failAfterRequestAdmit(err)
		}
	}
	var routeHintProviders []routehint.Provider
	if snap != nil {
		routeHintProviders = snap.RouteHintProviders()
	}
	// Request-local effective call: shares immutable Parameters bytes with
	// workingCall; route hints may replace Tools on this clone's own slice.
	// When route hint providers exist they are handed this call (and may
	// retain it): keep effective fully detached in that case, exactly as
	// the deep clone below detaches the working call after the stage, so a
	// provider write to Parameters bytes cannot reach the ingress snapshot
	// or the caller's call through the shared backing.
	effective := cloneCallSharingToolParameters(*workingCall)
	if len(routeHintProviders) > 0 {
		effective = aipapi.CloneCall(*workingCall)
	}
	// The early conversation projection needs an explicit empty Instructions
	// container, while the returned working call and ingress snapshot use the
	// canonical nil form. Normalize only the returned call so both contracts
	// hold (see TestConversationViewSecureProjectionPair).
	if len(effective.Instructions) == 0 {
		effective.Instructions = nil
	}
	if ibt.routeAuth.active() {
		effective.Route.Selector = ibt.routeAuth.State.Selector
	}
	workingCall = &effective
	if snap != nil {
		providers := routeHintProviders
		hintIn := routehint.Input{
			TraceID:   ibt.traceID,
			Call:      &effective,
			Principal: ibt.principal,
			Session:   ibt.preSession,
			Workspace: ibt.workspace,
		}
		prefs, err := extensions.RunRouteHintStage(
			outCtx,
			e.Log,
			providers,
			&effective,
			hintIn,
		)
		if err != nil {
			return failAfterRequestAdmit(err)
		}
		outCtx = execctx.WithRouteCandidatePreferences(outCtx, prefs)
		if len(providers) != 0 {
			// A provider may retain both the pointer and nested mutable values.
			detached := aipapi.CloneCall(effective)
			workingCall = &detached
		}
	}
	// The pre-hook ingress view owns this client directive, not a request-wide transform.
	restoreAutomaticCacheControlFromBaseline(unaugmentedForIngress, workingCall)
	call.Session = workingCall.Session
	if br.IsNew && len(br.Response.ResumeToken) > 0 {
		call.Session.ResumeToken = string(br.Response.ResumeToken)
	}
	outCtx = diag.EnsureCallDiag(outCtx, ibt.traceID, ibt.aLeg.ALegID)
	views := execctx.ViewsFromSecureSubmit(execctx.SecureSubmitViewsInput{
		TraceID:                ibt.traceID,
		ALeg:                   ibt.aLeg,
		Call:                   *workingCall,
		HookAnnotations:        submitMeta.Annotations,
		AuthoritativeSessionID: string(br.Record.SessionID),
		TurnID:                 string(br.TurnID),
		ResumeEligible:         br.Record.ResumeEligible,
		// The secure-session authority decides the first turn, not a
		// timestamp: only an authoritative first turn may derive a project.
		AuthoritativeFirstTurn: br.IsNew,
		PolicyLabels:           policyLabels,
		// The classification stage already decided this turn's classification;
		// projecting it here keeps every later same-turn view on one immutable
		// snapshot instead of letting a consumer re-derive it (requirements 4.2, 9.5).
		Classification: ibt.preSession.Classification,
	})
	if ibt.hasPrincipal {
		views.Principal = ibt.principal
		views.Scope = ibt.scope
	}
	views.Workspace = ibt.workspace
	views.NativeSessionGroup = prep.groupForTurn(br)
	views.Session.WorkspaceID = strings.TrimSpace(ibt.workspace.ID)
	if len(ibt.preSession.Labels) > 0 {
		if views.Session.Labels == nil {
			views.Session.Labels = make(map[string]string)
		}
		maps.Copy(views.Session.Labels, ibt.preSession.Labels)
	}
	outCtx = execctx.WithSecureSessionTurn(outCtx, ibt.secureTurn)
	if e.SecureSessionRecorder != nil {
		// Structural client records describe ingress, not backend-only projection.
		in := buildClientTurnRecordInput(e.now(), ibt.traceID, br, ibt.ingressCall)
		in.NativeSessionGroup = views.NativeSessionGroup
		if err := e.SecureSessionRecorder.RecordClientTurnAfterGate(outCtx, in); err != nil {
			if e.SecureSessionMetrics != nil {
				e.SecureSessionMetrics.ObserveRecorderClientTurnFailed(e.SecureSessionRecordingMandatory)
			}
			if e.SecureSessionRecordingMandatory {
				return failAfterRequestAdmit(fmt.Errorf("executor: secure session recording: %w", err))
			}
			if e.Log != nil {
				e.Log.DebugContext(outCtx, "secure_session recorder client turn", "error", err)
			}
		}
	}
	outCtx = execctx.WithViews(outCtx, views)
	if err := e.emitSessionStartIfNeeded(
		outCtx,
		ibt.traceID,
		principalSnapshotForSessionAudit(ibt.principal),
		br,
		*workingCall,
		ibt.aLeg,
	); err != nil {
		return failAfterRequestAdmit(err)
	}
	// The route origin is final at the last authority that could replace the
	// route: an overridden or rewritten route is not the proxy's own default
	// route, so it uses the current request-bound registry.
	outCtx = routing.WithRouteOrigin(outCtx, finalRouteOrigin(
		frontendOrigin,
		frontendSelector,
		workingCall.Route.Selector,
		routeAuth.active(),
	))
	authorityHandedOff = true
	return ibt, workingCall, outCtx, nil
}

func policyLabelsFromMetadata(p domain.PolicyMetadata) map[string]string {
	out := make(map[string]string)
	if s := strings.TrimSpace(p.PolicyVersion); s != "" {
		out["policy_version"] = s
	}
	if s := strings.TrimSpace(p.EffectiveTreatment); s != "" {
		out["effective_treatment"] = s
	}
	if s := strings.TrimSpace(p.AuditMode); s != "" {
		out["audit_mode"] = s
	}
	if s := strings.TrimSpace(p.RedactionProfile); s != "" {
		out["redaction_profile"] = s
	}
	out["transcript_enabled"] = "false"
	if p.TranscriptEnabled {
		out["transcript_enabled"] = "true"
	}
	return out
}

func principalSnapshotForSessionAudit(p execview.PrincipalView) coreauth.PrincipalSnapshot {
	return coreauth.NewPrincipalSnapshot(p.ID, p.DisplayName)
}
