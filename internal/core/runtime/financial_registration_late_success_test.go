package runtime

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
)

type lateRegistrationControl struct {
	*bf402Control
	endAttempt func()
}

func (c *lateRegistrationControl) RegisterWork(ctx context.Context, in billingport.AccountWorkInput, cancel context.CancelCauseFunc) (func(), error) {
	c.endAttempt()
	return c.bf402Control.RegisterWork(ctx, in, cancel)
}

func TestFinancialRegistration_LateSuccessRefusedBeforeChildCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		// Hold child propagation after the attempt deadline becomes observable.
		openCtx := newManualTTFTScope(parent)
		control := &lateRegistrationControl{
			bf402Control: &bf402Control{},
			endAttempt: func() {
				<-parent.Done()
				close(openCtx.done)
			},
		}
		state := newBillingCallState("call-late-registration")
		state.freezeAttemptExposure(billingport.AttemptExposureHandle{
			StoreID: bf402Store, BillingCallID: "call-late-registration",
			ExposureID: bf402ExposureID, QuoteID: bf402QuoteID,
		})
		tx := &attemptTx{
			reqFacts: requestFacts{recvTurnFacts: recvTurnFacts{
				billingStoreID: bf402Store, billingAccountID: bf402Account,
				billingCallID: "call-late-registration", billingCallState: state,
				recvViews: execctx.Views{Scope: scope.PrincipalScopeView{PrincipalID: scope.Known("usr-bf402")}},
			}},
			bleg: b2bua.BLegRecord{BLegID: "b-late-registration"},
			cand: routing.AttemptCandidate{Primary: routing.Primary{Backend: bf402BackendID, Model: bf402ModelID}},
		}
		attempt, _, err := (&Executor{}).newFinancialAttemptWithTransport(openCtx, nil, tx, control)
		if attempt != nil {
			defer attempt.release()
		}
		require.ErrorIs(t, err, billing.ErrPreparedSendRefused)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, attempt, "an ended attempt must not escape to authorization or backend open")
		authorizes, dispositions, registers, unregisters := control.snapshot()
		require.Len(t, registers, 1)
		require.Equal(t, 1, unregisters, "late-acquired registration must be released before return")
		require.Empty(t, authorizes)
		require.Empty(t, dispositions, "registration cleanup is not unpaid-send evidence")
	})
}
