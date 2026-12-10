package app

import (
	"context"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

// ResumeDeadline computes metadata from a validated activity timestamp. It does
// not validate authority. A zero result means no finite owner-policy bound.
func (m *Manager) ResumeDeadline(lastActivity time.Time) time.Time {
	if m.cfg.ResumeWindow <= 0 {
		return time.Time{}
	}
	return lastActivity.Add(m.cfg.ResumeWindow)
}

func (m *Manager) loadValidatedResumeRecord(ctx context.Context, in BeginInput) (domain.Record, error) {
	var zero domain.Record
	fp := FingerprintResumeToken(m.cfg.FingerprintKey, domain.ResumeToken(strings.TrimSpace(in.Session.ResumeToken)), m.materialForResumeFingerprint(in))

	rec, err := m.store.LoadByResumeFingerprint(ctx, fp)
	if err != nil {
		return zero, err
	}

	if hint := strings.TrimSpace(in.Session.SessionID); hint != "" && hint != string(rec.SessionID) {
		return zero, domain.ErrInvalidResumeToken
	}

	if !ownersMatch(rec.Owner, in.Principal) {
		return zero, domain.ErrOwnerMismatch
	}

	if hint := strings.TrimSpace(in.Session.ALegID); hint != "" && hint != rec.ALegID {
		return zero, domain.ErrSessionNotFound
	}

	if in.WorkspaceMatchRequired && strings.TrimSpace(in.Workspace.ID) == "" {
		return zero, domain.ErrPolicyUnavailable
	}
	if strings.TrimSpace(rec.Workspace.ID) != "" && strings.TrimSpace(in.Workspace.ID) != strings.TrimSpace(rec.Workspace.ID) {
		return zero, domain.ErrWorkspaceDenied
	}

	if rec.Status.IsQuarantined() {
		return zero, domain.ErrSessionQuarantined
	}

	if !rec.ResumeEligible {
		return zero, domain.ErrResumeExpired
	}
	if m.cfg.ResumeWindow > 0 && in.Now.Sub(rec.LastActivityAt) > m.cfg.ResumeWindow {
		return zero, domain.ErrResumeExpired
	}

	return rec, nil
}

// CheckResumeEligibility returns the currently validated resume record without
// readiness checks or turn effects. Missing or invalid authority is a silent miss.
// This point-in-time read does not replace the ordinary BeginTurn authorization.
func (m *Manager) CheckResumeEligibility(ctx context.Context, in BeginInput) (domain.Record, bool) {
	if ctx.Err() != nil || !m.isResume(in.Session) {
		return domain.Record{}, false
	}
	if !domain.PrincipalIDPresent(in.Principal) {
		return domain.Record{}, false
	}
	rec, err := m.loadValidatedResumeRecord(ctx, in)
	if err != nil {
		return domain.Record{}, false
	}
	return rec, true
}
