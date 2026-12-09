package billing_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
)

// bf402SendControl is the request-owner double for the public helper. The
// helper's contract is dispatch and structural validation; identity membership
// is proven by the canonical runtime owner in internal/core/runtime.
type bf402SendControl struct {
	mu         sync.Mutex
	prepared   []billing.PreparedSendInput
	recorded   []billing.PreparedSendDisposition
	receipts   []billing.PreparedSendReceipt
	prepareErr error
}

var _ billing.PreparedSendControl = (*bf402SendControl)(nil)

func (c *bf402SendControl) PrepareSend(_ context.Context, in billing.PreparedSendInput) (billing.PreparedSendReceipt, error) {
	c.mu.Lock()
	c.prepared = append(c.prepared, in)
	c.mu.Unlock()
	if c.prepareErr != nil {
		return billing.PreparedSendReceipt{}, c.prepareErr
	}
	return billing.PreparedSendReceipt{
		StoreID: "store-bf402", AccountID: "acct-bf402", CallID: "call-bf402",
		BLegID: "b-leg-bf402", SendOrdinal: 1, RequestDigest: in.RequestDigest,
		Token: "token-bf402",
	}, nil
}

func (c *bf402SendControl) RecordSendDisposition(_ context.Context, receipt billing.PreparedSendReceipt, disposition billing.PreparedSendDisposition) error {
	c.mu.Lock()
	c.receipts = append(c.receipts, receipt)
	c.recorded = append(c.recorded, disposition)
	c.mu.Unlock()
	return nil
}

func (c *bf402SendControl) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.prepared), len(c.recorded)
}

func bf402ValidInput() billing.PreparedSendInput {
	return billing.PreparedSendInput{
		Backend:              "openai-chat",
		Model:                "gpt-4o",
		EconomicProfileID:    "profile-bf402",
		RequestDigest:        "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		InputCeiling:         economics.RouteOutputBound{Tokens: 900, Present: true},
		CatalogOutputCeiling: economics.RouteOutputBound{Tokens: 128, Present: true},
		TransmittedOutputCap: economics.RouteOutputBound{Tokens: 64, Present: true},
		OutputCapEnforced:    true,
		Multiplicity:         1,
		ProviderAccountRef:   "provider-acct",
	}
}

func TestFinancialSafetyBF402(t *testing.T) {
	t.Run("sdk_absent_legacy_noop", func(t *testing.T) {
		ctx := context.Background()
		receipt, err := billing.BeforePreparedSend(ctx, bf402ValidInput())
		require.NoError(t, err)
		require.Equal(t, billing.PreparedSendReceipt{}, receipt)

		require.NoError(t, billing.RecordPreparedSendDisposition(ctx,
			billing.PreparedSendReceipt{StoreID: "s", AccountID: "a", CallID: "c", BLegID: "b", SendOrdinal: 1, RequestDigest: bf402ValidInput().RequestDigest, Token: "t"},
			billing.PreparedSendDisposition{State: billing.SendDispositionProvenUnpaid}))
	})

	t.Run("sdk_dispatch_final_facts", func(t *testing.T) {
		control := &bf402SendControl{}
		ctx := billing.WithPreparedSendControl(context.Background(), control)

		in := bf402ValidInput()
		receipt, err := billing.BeforePreparedSend(ctx, in)
		require.NoError(t, err)
		require.Equal(t, "token-bf402", receipt.Token)
		require.Equal(t, int64(1), receipt.SendOrdinal)
		require.NoError(t, receipt.Validate())

		prepared, _ := control.counts()
		require.Equal(t, 1, prepared)
		control.mu.Lock()
		got := control.prepared[0]
		control.mu.Unlock()
		require.Equal(t, in, got, "the helper must not rewrite adapter final facts")

		disposition := billing.PreparedSendDisposition{
			State: billing.SendDispositionProvenUnpaid, EvidenceKey: "provider-unpaid-proof", ReasonCode: "provider_auth",
		}
		require.NoError(t, billing.RecordPreparedSendDisposition(ctx, receipt, disposition))
		_, recorded := control.counts()
		require.Equal(t, 1, recorded)
	})

	t.Run("sdk_fact_validation", func(t *testing.T) {
		cases := map[string]func(*billing.PreparedSendInput){
			"empty_digest":         func(in *billing.PreparedSendInput) { in.RequestDigest = "" },
			"absent_input_ceiling": func(in *billing.PreparedSendInput) { in.InputCeiling = economics.RouteOutputBound{} },
			"absent_output_bounds": func(in *billing.PreparedSendInput) {
				in.CatalogOutputCeiling, in.TransmittedOutputCap = economics.RouteOutputBound{}, economics.RouteOutputBound{}
			},
			"enforced_without_cap": func(in *billing.PreparedSendInput) {
				in.TransmittedOutputCap, in.OutputCapEnforced = economics.RouteOutputBound{}, true
			},
			"multiplicity_two":         func(in *billing.PreparedSendInput) { in.Multiplicity = 2 },
			"missing_economic_profile": func(in *billing.PreparedSendInput) { in.EconomicProfileID = "" },
			"missing_provider_account": func(in *billing.PreparedSendInput) { in.ProviderAccountRef = "" },
			"uppercase_digest_rejected": func(in *billing.PreparedSendInput) {
				in.RequestDigest = "0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef"
			},
		}
		for name, mutate := range cases {
			t.Run(name, func(t *testing.T) {
				control := &bf402SendControl{}
				ctx := billing.WithPreparedSendControl(context.Background(), control)
				in := bf402ValidInput()
				mutate(&in)
				_, err := billing.BeforePreparedSend(ctx, in)
				require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
				prepared, _ := control.counts()
				require.Zero(t, prepared, "invalid facts never reach the authorization owner")
			})
		}
	})

	t.Run("sdk_receipt_structure", func(t *testing.T) {
		control := &bf402SendControl{}
		ctx := billing.WithPreparedSendControl(context.Background(), control)
		digest := bf402ValidInput().RequestDigest
		valid := billing.PreparedSendReceipt{
			StoreID: "store-bf402", AccountID: "acct-bf402", CallID: "call-bf402",
			BLegID: "b-leg-bf402", SendOrdinal: 1, RequestDigest: digest, Token: "token-bf402",
		}
		malformed := []billing.PreparedSendReceipt{
			{},
			{StoreID: valid.StoreID, AccountID: valid.AccountID, CallID: valid.CallID, BLegID: valid.BLegID, RequestDigest: digest, Token: valid.Token},
			{StoreID: valid.StoreID, AccountID: valid.AccountID, CallID: valid.CallID, BLegID: valid.BLegID, SendOrdinal: 1, RequestDigest: "not-a-digest", Token: valid.Token},
			{StoreID: valid.StoreID, AccountID: valid.AccountID, CallID: valid.CallID, BLegID: valid.BLegID, SendOrdinal: 1, RequestDigest: digest},
		}
		unpaid := billing.PreparedSendDisposition{State: billing.SendDispositionProvenUnpaid, EvidenceKey: "provider-unpaid-proof"}
		for _, receipt := range malformed {
			err := billing.RecordPreparedSendDisposition(ctx, receipt, unpaid)
			require.ErrorIs(t, err, billing.ErrPreparedSendIdentity)
		}
		_, recorded := control.counts()
		require.Zero(t, recorded, "a malformed receipt never reaches the disposition owner")

		require.NoError(t, billing.RecordPreparedSendDisposition(ctx, valid, unpaid))
		_, recorded = control.counts()
		require.Equal(t, 1, recorded)
	})

	t.Run("sdk_disposition_vocabulary", func(t *testing.T) {
		control := &bf402SendControl{}
		ctx := billing.WithPreparedSendControl(context.Background(), control)
		receipt := billing.PreparedSendReceipt{
			StoreID: "store-bf402", AccountID: "acct-bf402", CallID: "call-bf402",
			BLegID: "b-leg-bf402", SendOrdinal: 1, RequestDigest: bf402ValidInput().RequestDigest, Token: "token-bf402",
		}
		for _, state := range []billing.SendDispositionState{"", "paid", "settled"} {
			err := billing.RecordPreparedSendDisposition(ctx, receipt, billing.PreparedSendDisposition{State: state})
			require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
		}
		for name, disposition := range map[string]billing.PreparedSendDisposition{
			"proven_unpaid_without_proof":    {State: billing.SendDispositionProvenUnpaid},
			"repair_required_without_reason": {State: billing.SendDispositionRepairRequired},
		} {
			err := disposition.Validate()
			require.ErrorIs(t, err, billing.ErrPreparedSendRefused, name)
		}
		_, recorded := control.counts()
		require.Zero(t, recorded)

		require.NoError(t, billing.RecordPreparedSendDisposition(ctx, receipt, billing.PreparedSendDisposition{State: billing.SendDispositionEvidencePending}))
		_, recorded = control.counts()
		require.Equal(t, 1, recorded)

		require.NoError(t, billing.RecordPreparedSendDisposition(ctx, receipt, billing.PreparedSendDisposition{
			State: billing.SendDispositionRepairRequired, ReasonCode: "provider_evidence_conflict",
		}))
		_, recorded = control.counts()
		require.Equal(t, 2, recorded)

		require.NoError(t, billing.RecordPreparedSendDisposition(ctx, receipt, billing.PreparedSendDisposition{
			State: billing.SendDispositionProvenUnpaid, EvidenceKey: "provider-unpaid-proof",
		}))
		_, recorded = control.counts()
		require.Equal(t, 3, recorded)
	})

	t.Run("sdk_owner_refusal_propagates", func(t *testing.T) {
		control := &bf402SendControl{prepareErr: billing.ErrPreparedSendReplay}
		ctx := billing.WithPreparedSendControl(context.Background(), control)
		_, err := billing.BeforePreparedSend(ctx, bf402ValidInput())
		require.ErrorIs(t, err, billing.ErrPreparedSendReplay)
	})

	t.Run("sdk_evidenced_requires_key", func(t *testing.T) {
		err := billing.PreparedSendDisposition{State: billing.SendDispositionEvidenced}.Validate()
		require.Error(t, err)
		require.False(t, errors.Is(err, billing.ErrPreparedSendIdentity))
	})
}
