package runtime

// BF704 deferred follow-up 3 — the runtime-only writer of the positive
// no-dispatch carrier.
//
// This is the ONLY producer of usageevidence.SendNoDispatchRecord in the tree. It
// runs when one attempt observes an adapter-issued pre-send refusal
// (billing.ErrPreparedSendNotDispatched, the same sentinel the call-scoped
// DispatchAttestation counts) and writes that record through the optional
// terminal-sink capability. It writes no money and changes no funding row.
//
// The operator repair paths never reach this function: the admin no-charge repair
// (exposure_reconcile.go) and the send repair (financial_account_recovery.go)
// live in a different package and construct no SendNoDispatchRecord, so the
// synthetic never_started placeholder they append cannot mint provenance.

import (
	"context"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
)

// recordSendNoDispatch writes the positive runtime no-dispatch record for this
// attempt's B-leg.
//
// It is called only from the two sites that already established the
// adapter-issued pre-send refusal for this attempt (the canonical open lane and
// the wire lane); those call sites decide the fact, never this helper. A host
// without the optional capability records nothing and stays exactly as it is
// today: no provenance, no release.
func (tx *attemptTx) recordSendNoDispatch(ctx context.Context) {
	if tx == nil || tx.reqFacts.billingCallState == nil || tx.e == nil {
		return
	}
	sink := tx.e.TerminalUsageSink
	if sink == nil {
		return
	}
	recorder, ok := sink.(billingport.SendNoDispatchRecorder)
	if !ok || recorder == nil {
		return
	}
	reqFacts := tx.reqFacts
	storeID := strings.TrimSpace(reqFacts.billingStoreID)
	accountID := strings.TrimSpace(reqFacts.billingAccountID)
	callID := reqFacts.billingCallID
	bLegID := strings.TrimSpace(tx.bleg.BLegID)
	if storeID == "" || accountID == "" || callID == "" || bLegID == "" {
		return
	}
	// The send ordinal is the owner-issued ordinal this refusal ended, or 0 when
	// the B-leg was refused before any send identity existed. Both are positive
	// claims about the same B-leg, and the ordinal is part of the carrier key so
	// one B-leg can never accumulate a second, independent record.
	sendOrdinal := tx.financial.issuedSendOrdinal()
	primary := tx.cand.Primary
	backend := strings.TrimSpace(primary.Backend)
	if backend == "" {
		backend = "unknown"
	}
	model := strings.TrimSpace(primary.Model)
	if model == "" {
		model = "unknown"
	}
	record, err := usageevidence.SealSendNoDispatch(usageevidence.SendNoDispatchRecord{
		StoreID: storeID, AccountID: accountID, CallID: callID,
		ALegID: strings.TrimSpace(reqFacts.aLegID), BLegID: bLegID,
		SendOrdinal: sendOrdinal,
		BackendID:   backend, ProviderID: billingProviderID(primary), ModelID: model,
		ReasonCode: usageevidence.SendNoDispatchReasonPreparedSendRefused,
		RecordedAt: tx.e.now().UTC(),
	})
	if err != nil {
		tx.e.logNoDispatchProvenanceFailure(ctx, callID.String(), bLegID, err.Error())
		return
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), billingHandoffTimeout)
	defer cancel()
	if _, err := recorder.RecordSendNoDispatch(persistCtx, record); err != nil {
		// The proof is durable evidence, so a lost write must be visible. It is
		// never a release licence: without the row the call stays held.
		tx.e.logNoDispatchProvenanceFailure(persistCtx, callID.String(), bLegID, err.Error())
	}
}

func (e *Executor) logNoDispatchProvenanceFailure(ctx context.Context, callID, bLegID, detail string) {
	if e == nil || e.Log == nil {
		return
	}
	e.Log.WarnContext(ctx, "billing send no-dispatch provenance failed",
		"event", "billing_send_no_dispatch_provenance_failed",
		"detail", detail, "call_id", callID, "b_leg_id", bLegID)
}

// issuedSendOrdinal reports the owner-issued ordinal of the attempt's last send,
// or 0 when the attempt never obtained a send identity. A send that was refused
// before authorization still carries an ordinal: the owner allocated it before
// calling the durable authority.
func (f *financialAttempt) issuedSendOrdinal() int64 {
	if f == nil {
		return 0
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.last == nil {
		return 0
	}
	return f.last.ordinal
}
