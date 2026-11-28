package runtime

// BF704 deferred follow-up 5, runtime hop.
//
// The unpaid provenance claim travels producer -> public helper -> runtime
// attempt -> neutral port. The store and compose tests pin the ends; this row
// pins the middle: the real financialAttempt must forward the producer's
// disposition context verbatim, or the Enterprise binding would never observe
// the claim and the approved path would be stranded.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
)

// bf704ClaimPort records the claim observed on the context each disposition
// arrives with.
type bf704ClaimPort struct {
	*bf402Control
	claims []billingport.UnpaidProvenance
}

func (c *bf704ClaimPort) RecordDisposition(ctx context.Context, in billingport.SendDispositionInput) error {
	claim, _ := billingport.UnpaidProvenanceFrom(ctx)
	c.claims = append(c.claims, claim)
	return c.bf402Control.RecordDisposition(ctx, in)
}

// TestFinancialSafetyBF704UnpaidRuntimeHop proves the real attempt owner
// forwards the producer's claim to the neutral port, and forwards an absent
// claim as absent.
func TestFinancialSafetyBF704UnpaidRuntimeHop(t *testing.T) {
	t.Run("claim_forwarded", func(t *testing.T) {
		base := &bf402Control{}
		port := &bf704ClaimPort{bf402Control: base}
		attempt := &financialAttempt{
			control: port, storeID: bf402Store, accountID: bf402Account,
			callID: "call-bf402", bLegID: "leg-bf402", backend: bf402BackendID,
			model: bf402ModelID, wireModel: bf402ModelID,
			nextOrdinal: 1, sends: make(map[int64]*financialSend),
		}
		claim, err := billingport.PreGenerationAuthRejectionProvenance("call-bf402", "leg-bf402", 1)
		require.NoError(t, err)
		key, err := billingport.PreGenerationAuthRejectionEvidenceKey(1)
		require.NoError(t, err)

		receipt, err := attempt.PrepareSend(context.Background(), bf402PreparedFacts(bf402Digest("bf704-hop"), bf402FinalEstimate))
		require.NoError(t, err)

		ctx := billingport.WithUnpaidProvenance(context.Background(), claim)
		require.NoError(t, attempt.RecordSendDisposition(ctx, receipt, billing.PreparedSendDisposition{
			State: billing.SendDispositionProvenUnpaid, EvidenceKey: key,
		}))
		require.Len(t, port.claims, 1, "the runtime must forward the producer's disposition context")
		require.True(t, port.claims[0].Present(), "the forwarded claim must carry the approved producer")
		require.Equal(t, billingport.UnpaidProducerPreGenerationAuthRejection, port.claims[0].Producer())
		require.True(t, port.claims[0].Names("call-bf402", "leg-bf402", 1),
			"the forwarded claim must still name the physical send it proved")
	})

	t.Run("absent_claim_forwarded_as_absent", func(t *testing.T) {
		base := &bf402Control{}
		port := &bf704ClaimPort{bf402Control: base}
		attempt := &financialAttempt{
			control: port, storeID: bf402Store, accountID: bf402Account,
			callID: "call-bf402", bLegID: "leg-bf402", backend: bf402BackendID,
			model: bf402ModelID, wireModel: bf402ModelID,
			nextOrdinal: 1, sends: make(map[int64]*financialSend),
		}
		receipt, err := attempt.PrepareSend(context.Background(), bf402PreparedFacts(bf402Digest("bf704-hop-absent"), bf402FinalEstimate))
		require.NoError(t, err)
		require.NoError(t, attempt.RecordSendDisposition(context.Background(), receipt, billing.PreparedSendDisposition{
			State: billing.SendDispositionProvenUnpaid, EvidenceKey: "provider_auth_invalid:v1:1",
		}))
		require.Len(t, port.claims, 1)
		require.False(t, port.claims[0].Present(),
			"a caller without a claim must reach the port without one, so the seam refuses it")
	})
}
