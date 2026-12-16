package runtime

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

type bf705PanicDispositionControl struct {
	*bf402Control
	panicNext atomic.Bool
}

func (c *bf705PanicDispositionControl) RecordDisposition(ctx context.Context, in billingport.SendDispositionInput) error {
	if c.panicNext.CompareAndSwap(true, false) {
		panic("disposition control boom")
	}
	return c.bf402Control.RecordDisposition(ctx, in)
}

func TestFinancialAttempt_RecordSendDispositionPanicReleasesDispositionGate(t *testing.T) {
	control := &bf705PanicDispositionControl{bf402Control: &bf402Control{}}
	attempt := &financialAttempt{
		control: control, storeID: bf402Store, accountID: bf402Account,
		callID: "call-bf705", bLegID: "leg-bf705", backend: bf402BackendID,
		model: bf402ModelID, wireModel: bf402ModelID,
		nextOrdinal: 1, sends: make(map[int64]*financialSend),
	}
	receipt, err := attempt.PrepareSend(context.Background(), bf402PreparedFacts(bf402Digest("bf705-panic"), bf402FinalEstimate))
	require.NoError(t, err)
	disposition := billing.PreparedSendDisposition{
		State:       billing.SendDispositionProvenUnpaid,
		EvidenceKey: "provider_auth_invalid:v1:1",
	}
	control.panicNext.Store(true)
	require.Error(t, attempt.RecordSendDisposition(context.Background(), receipt, disposition))
	require.NoError(t, attempt.RecordSendDisposition(context.Background(), receipt, disposition),
		"a panicking disposition write must not leave the send gate permanently held")
}
