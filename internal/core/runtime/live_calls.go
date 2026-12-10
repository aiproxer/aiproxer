package runtime

import (
	"context"

	"github.com/aiproxer/aiproxer/internal/agentfacts"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/frontendid"
	"github.com/aiproxer/aiproxer/internal/core/identity"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/secretguard"
)

func (e *Executor) liveFacts(ctx context.Context, view scope.PrincipalScopeView, ingress aipapi.Invocation) leglifecycle.LiveFacts {
	agent := "unknown"
	if accepted, ok := identity.AcceptClientUserAgent(ingress.ClientUserAgent); ok {
		if recognized, ok := agentfacts.MatchIdentity(accepted); ok {
			agent = string(recognized.Family)
		}
	}
	var clientIP string
	if addr, ok := execctx.SourceAddr(ctx); ok {
		clientIP = addr.WithZone("").Unmap().String()
	}
	return leglifecycle.LiveFacts{
		StartedAt: e.now().UTC(), Frontend: frontendid.From(ctx), ClientIP: clientIP, Agent: agent,
		Principal: liveScopeID(view.PrincipalID), Credential: liveScopeID(view.CredentialID),
		Tenant: liveScopeID(view.TenantID), Department: liveScopeID(view.DepartmentID),
		TenantKnown: view.TenantID.IsKnown(), DepartmentKnown: view.DepartmentID.IsKnown(),
	}
}

func (e *Executor) startLiveCall(ctx context.Context, id string, facts leglifecycle.LiveFacts, turn bool) (*leglifecycle.ALeg, error) {
	if leg := e.lifecycleCoordinator().StartObservedALeg(id, turn, facts); leg != nil {
		return leg, nil
	}
	return nil, e.sessionBlockDenied(ctx, id)
}

func (e *Executor) finishBlockedSessionTurn(ctx context.Context, turn execctx.SecureSessionTurn) {
	if e.SecureSession == nil || turn.SessionID == "" || turn.TurnID == "" {
		return
	}
	auditCtx, cancel := cleanupContext(ctx, defaultAuthorityCleanupTimeout)
	defer cancel()
	_ = e.SecureSession.FinishTurn(auditCtx, turn.SessionID, turn.TurnID, app.TurnOutcome{Kind: app.TurnOutcomeSurfacedFailure})
}

func (e *Executor) sessionBlockDenied(ctx context.Context, id string) error {
	if e.Log != nil && e.lifecycleCoordinator().SampleSessionBlockRefusal() {
		e.Log.WarnContext(ctx, "operator session block refusal", "a_leg_id", id)
	}
	return aipapi.NewPolicyDeniedError("pre_request_admission", "operator_session_block", "session_blocked", "permission_denied", "Session blocked by operator", leglifecycle.ErrSessionBlocked)
}

func liveScopeID(value scope.Value) string {
	if !value.IsKnown() {
		return ""
	}
	return value.String()
}

func liveModel(ctx context.Context, model string) string {
	if len(model) > 512 {
		return ""
	}
	if matcher, ok := secretguard.RequestMatcherFromContext(ctx); ok && matcher != nil {
		findings, err := matcher.ScanString(ctx, model)
		if err != nil || len(findings) != 0 {
			return ""
		}
	}
	return model
}

type liveLocalStream struct {
	aipapi.EventStream
	observation *leglifecycle.LiveObservation
	recv        operatorRecvContext
}

func (s *liveLocalStream) Recv(ctx context.Context) (aipapi.Event, error) {
	if err := s.observation.Err(); err != nil {
		s.recv.close()
		s.observation.End()
		return aipapi.Event{}, err
	}
	event, err := s.EventStream.Recv(s.recv.bindObservation(ctx, s.observation))
	if opErr := s.observation.Err(); opErr != nil {
		s.recv.close()
		s.observation.End()
		return aipapi.Event{}, opErr
	}
	if err != nil || event.Kind == aipapi.EventResponseFinished {
		s.recv.close()
		s.observation.End()
	}
	return event, err
}

func (s *liveLocalStream) Close() error {
	s.recv.close()
	defer s.observation.End()
	return s.EventStream.Close()
}
