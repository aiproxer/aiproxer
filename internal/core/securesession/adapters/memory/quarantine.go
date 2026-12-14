package memory

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

// Quarantine marks a session terminal and appends a secret_guard blocked audit row.
func (s *Store) Quarantine(ctx context.Context, in domain.QuarantineInput) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := in.Validate(); err != nil {
		return err
	}
	in.TurnID = domain.TurnID(quarantineField(string(in.TurnID)))
	in.ReasonCode = quarantineField(in.ReasonCode)
	in.EventID = quarantineField(in.EventID)
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.byID[in.SessionID]
	if !ok {
		return domain.ErrSessionNotFound
	}
	plan, err := domain.PlanQuarantine(row.rec, in)
	if err != nil {
		return err
	}
	if !plan.Apply {
		return nil
	}
	seq, err := nextAuditSeqLocked(row)
	if err != nil {
		return err
	}
	row.rec.Status = plan.Status
	row.rec.ResumeEligible = plan.ResumeEligible
	row.rec.QuarantinedAt = plan.QuarantinedAt
	row.rec.QuarantineReasonCode = plan.ReasonCode
	row.rec.QuarantineEventID = plan.EventID
	row.audit = append(row.audit, domain.AuditItem{
		SessionID: row.rec.SessionID,
		TurnID:    in.TurnID,
		Seq:       seq,
		Action:    plan.AuditAction,
		Result:    plan.AuditResult,
		CreatedAt: plan.QuarantinedAt.UTC(),
	})
	row.auditMaxSeq = max(row.auditMaxSeq, seq)
	return nil
}

// The dedicated quarantine slot has a fixed payload allowance. A digest
// preserves correlation for larger fields while quarantine still commits.
func quarantineField(value string) string {
	const maxBytes = 256
	if len(value) <= maxBytes {
		return strings.Clone(value)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(value)))
}
