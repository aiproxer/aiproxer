package keepwarm

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	maxAccountingAttempts = 3
	maxAccountingSlots    = 128
)

var (
	ErrAccountingNotPending = errors.New("keepwarm: operation is not pending reconciliation")
	ErrAccountingReplay     = errors.New("keepwarm: accounting replay not confirmed")
)

type PendingAccounting struct {
	ALegID      string `json:"a_leg_id,omitempty"`
	OperationID string `json:"operation_id"`
	Disposition string `json:"disposition"`
}

type accountingObligation struct {
	record   RenewalRecord
	deliver  func(context.Context, RenewalRecord) error
	timeout  time.Duration
	inReplay bool
}

// AccountingReconciliation reserves capacity before provider I/O. It holds
// unacknowledged usage across generation retirement, not process restart. It
// never evicts an obligation to make room and owns no automatic retry worker.
type AccountingReconciliation struct {
	mu      sync.Mutex
	used    int
	pending map[string]*accountingObligation
}

func (r *AccountingReconciliation) reserve() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.used >= maxAccountingSlots {
		return false
	}
	r.used++
	return true
}

func (r *AccountingReconciliation) finish(obligation *accountingObligation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if obligation == nil {
		r.used--
		return
	}
	if r.pending == nil {
		r.pending = make(map[string]*accountingObligation)
	}
	r.pending[obligation.record.OperationID] = obligation
}

// Pending lists only operation IDs and dispositions for the authorized A-leg.
func (r *AccountingReconciliation) Pending(aLegID string) []PendingAccounting {
	if aLegID == "" {
		return []PendingAccounting{}
	}
	return r.pendingFor(aLegID)
}

// PendingAll lists replay coordinates, not usage evidence, for at most
// maxAccountingSlots obligations. It is for process operators only.
func (r *AccountingReconciliation) PendingAll() []PendingAccounting {
	return r.pendingFor("")
}

func (r *AccountingReconciliation) pendingFor(aLegID string) []PendingAccounting {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []PendingAccounting{}
	for id, entry := range r.pending {
		if aLegID != "" && entry.record.ALegID != aLegID {
			continue
		}
		disposition := "delivery_unconfirmed"
		if entry.record.UsageUnknown {
			disposition = "usage_unknown"
		}
		item := PendingAccounting{OperationID: id, Disposition: disposition}
		if aLegID == "" {
			item.ALegID = entry.record.ALegID
		}
		out = append(out, item)
	}
	slices.SortFunc(out, func(a, b PendingAccounting) int { return strings.Compare(a.OperationID, b.OperationID) })
	return out
}

func (r *AccountingReconciliation) occupancy() (pending, used int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending), r.used
}

// Replay makes one operator-requested attempt against the original sink. The
// operation and evidence are unchanged: if the first call committed before
// failing, the durable sink's operation-level idempotency makes replay safe.
func (r *AccountingReconciliation) Replay(ctx context.Context, aLegID, operationID string) error {
	r.mu.Lock()
	entry := r.pending[operationID]
	if entry == nil || entry.record.ALegID != aLegID {
		r.mu.Unlock()
		return ErrAccountingNotPending
	}
	if entry.inReplay {
		r.mu.Unlock()
		return ErrAccountingReplay
	}
	entry.inReplay = true
	r.mu.Unlock()

	err := guardedCall(operationAccounting, func() error {
		ctx, cancel := context.WithTimeout(ctx, entry.timeout)
		defer cancel()
		return entry.deliver(ctx, cloneAccountingRecord(entry.record))
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	entry.inReplay = false
	if err != nil {
		return ErrAccountingReplay
	}
	delete(r.pending, operationID)
	r.used--
	return nil
}

// EnableAccountingReplay attaches the process recovery store once operators can
// reach it. Renewals already admitted for accounting keep their delivery mode.
func (m *Manager) EnableAccountingReplay(reconciliation *AccountingReconciliation) {
	m.reconciliation.CompareAndSwap(nil, reconciliation)
}

func (m *Manager) accountRenewal(parent context.Context, timeout time.Duration, record RenewalRecord, reconciliation *AccountingReconciliation) {
	record = cloneAccountingRecord(record)
	err := guardedCall(operationAccounting, func() error {
		return m.deliverAccounting(parent, timeout, record)
	})
	unconfirmed := err != nil && (record.Accounting != nil || record.UsageUnknown)
	if reconciliation != nil {
		var pending *accountingObligation
		if unconfirmed {
			// Never retain arbitrary callback errors in the process-owned record.
			record.Err = nil
			pending = &accountingObligation{record: record, deliver: m.hooks.Accounting, timeout: timeout}
		}
		reconciliation.finish(pending)
	}
	if unconfirmed {
		msg := "keepwarm accounting unconfirmed and reconciliation unavailable"
		if reconciliation != nil {
			msg = "keepwarm accounting needs reconciliation"
			m.metric("accounting_pending")
		}
		_ = guardedCall(operationAccounting, func() error {
			slog.Warn(msg, "operation_id", record.OperationID)
			return nil
		})
	}
	if err != nil {
		m.metric("accounting_error")
		if isPanicFailure(err) {
			m.metric(metricAccountingPanic)
		}
	}
}

func (m *Manager) deliverAccounting(parent context.Context, timeout time.Duration, record RenewalRecord) error {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	var err error
	for range maxAccountingAttempts {
		err = guardedCall(operationAccounting, func() error {
			return m.hooks.Accounting(ctx, cloneAccountingRecord(record))
		})
		if err == nil || isPanicFailure(err) || ctx.Err() != nil {
			break
		}
	}
	return err
}

// A hook receives its own value copy, including the optional token fields.
// A callback that panics after changing its copy cannot poison a later replay.
func cloneAccountingRecord(record RenewalRecord) RenewalRecord {
	if record.Accounting != nil {
		evidence := *record.Accounting
		for _, quantity := range []**int64{
			&evidence.InputTokens, &evidence.OutputTokens, &evidence.CacheReadTokens,
			&evidence.CacheWriteTokens, &evidence.ReasoningTokens, &evidence.TotalTokens,
		} {
			if *quantity != nil {
				*quantity = new(**quantity)
			}
		}
		record.Accounting = &evidence
	}
	return record
}
