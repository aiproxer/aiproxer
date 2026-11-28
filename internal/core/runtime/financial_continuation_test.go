package runtime

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/auxreq"
	"github.com/aiproxer/aiproxer/internal/core/billingport"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/interleavedstate"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	controlplane "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/submission"
)

// bf405ParentCallID is the trusted parent continuation's BillingCallID. The
// auxiliary child must never inherit it: a separately billed child obtains its
// own call identity and therefore its own root admission.
const bf405ParentCallID = usageevidence.BillingCallID("bc_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")

// bf405TrustedAccount is the account the trusted identity resolver supplies.
// The fake admission echoes the trusted input, so a fixture echo cannot satisfy
// the assertions.
const bf405TrustedAccount = "acct-bf405-trusted"

// bf405CountingAdmission records every operational admission and returns the
// admitted root handle for exactly the call the runtime named. It is a neutral
// double: it evaluates no money, so the money outcome is asserted only where a
// real store exists.
type bf405CountingAdmission struct {
	calls      int
	callIDs    []string
	accountIDs []string
}

func (a *bf405CountingAdmission) Admit(_ context.Context, in BillingExposureAdmissionInput) (billingport.CallExposure, error) {
	a.calls++
	a.callIDs = append(a.callIDs, in.CallID)
	a.accountIDs = append(a.accountIDs, in.AccountID)
	return billingport.CallExposure{
		AccountID:   in.AccountID,
		CallID:      in.CallID,
		Fingerprint: "exposure:v1:" + in.CallID,
		AttemptExposure: billingport.AttemptExposureHandle{
			StoreID: bf402Store, BillingCallID: in.CallID,
			ExposureID: "exposure:v1:" + in.CallID, QuoteID: bf402Store + ":" + in.CallID,
		},
		Status: billingport.ExposureOpen,
	}, nil
}

// bf405ParentAuthority is the trusted continuation authority a frontend
// supplies for the parent request. It names the parent billing call and the
// trusted customer scope; it carries no A-leg/session/call metadata, so it is
// valid for the parent's own runtime-owned scope binding.
func bf405ParentAuthority() submission.Authority {
	return submission.Authority{
		SubmissionID:  "sub-bf405",
		BillingCallID: bf405ParentCallID.String(),
		Kind:          submission.KindToolContinuation,
		Source:        submission.SourceAuthenticatedContinuation,
		Scope: submission.Scope{
			TenantID: "tenant-bf405",
		},
	}
}

// bf405ChildCall is the auxiliary child's canonical call. It deliberately
// carries forged lineage metadata naming the parent call and a foreign account:
// none of it is trusted identity.
func bf405ChildCall() *aipapi.Call {
	call := canonicalPanicCall("child-request-bf405", bf402BackendID+":"+bf402ModelID)
	call.Extensions = map[string]json.RawMessage{
		"aip.aux.lineage.v1": json.RawMessage(`{"role":"compaction_continuity_extractor","parent_trace_id":"trace-parent","parent_a_leg_id":"parent-aleg","parent_b_leg_id":"parent-bleg","account_id":"acct-forged"}`),
	}
	return call
}

// TestFinancialSafetyBF405_ContinuationRuntime proves the real same-turn
// thinker/executor continuation presents the thinker's frozen billing identity
// and root exposure to the attempt owner. It is a regression guard for the
// carriage BF402P established: the continuation never mints a new root.
func TestFinancialSafetyBF405_ContinuationRuntime(t *testing.T) {
	t.Run("continuation_runtime", func(t *testing.T) {
		control := &bf402Control{}
		auth := &recordingAuthorityService{
			admitResult: usagelimit.AdmissionResult{
				Allowed: true, Reserved: true, ReservationID: "reservation-bf405",
				PolicyRecord: policydecision.Record{ReasonCode: "reserved"},
			},
			status: controlplane.AccountingAuthorityStatus{State: controlplane.AccountingAuthorityReady},
		}
		ex, from := setupInterleavedAuthorityContinuation(t, auth, "hidden")
		ex.AttemptControl = control

		callID, err := usageevidence.NewBillingCallID()
		require.NoError(t, err)
		state := newBillingCallState(callID)
		handle := billingport.AttemptExposureHandle{
			StoreID: bf402Store, BillingCallID: callID.String(),
			ExposureID: "exposure:v1:bf405-continuation", QuoteID: bf402Store + ":" + callID.String(),
		}
		state.freezeAttemptExposure(handle)

		opens := &atomic.Int32{}
		ex.Backends = map[string]execbackend.Backend{
			"backend-1": {
				Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
				TransportCaps: aipapi.NewBackendTransportCaps(aipapi.OperationTransportSupport{
					Operation: aipapi.OperationOpenAIChatCompletions,
					Modes:     []aipapi.TransportMode{aipapi.TransportModeStreaming},
				}),
				EnforcesMaxOutputTokens:       true,
				PreparedSendAccountingVersion: execbackend.PreparedSendAccountingVersionV1,
				Open: func(ctx context.Context, _ aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					opens.Add(1)
					facts := bf402PreparedFacts(bf402Digest("bf405-continuation-send"), bf402FinalEstimate)
					facts.Backend = cand.Primary.Backend
					facts.Model = cand.Primary.Model
					if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
						return nil, err
					}
					return bf402SuccessStream(), nil
				},
			},
		}

		from = withTestRecvFacts(from, func(f recvTurnFacts) recvTurnFacts {
			f.billingCallID = callID
			f.billingAccountID = bf402Account
			f.billingStoreID = bf402Store
			f.billingIdentityStamped = true
			f.billingCallState = state
			f.recvViews = execctx.Views{Scope: scope.PrincipalScopeView{PrincipalID: scope.Known("usr-bf405")}}
			f.recvViewsOK = true
			return f
		})
		bindTestRuntimeOwners(from, ex)

		continuation, err := ex.openInterleavedExecutorContinuation(context.Background(), from, interleavedstate.State{})
		require.NoError(t, err)
		require.NotNil(t, continuation)
		require.NoError(t, drainBF402Stream(t.Context(), continuation))

		authorizes, _, registers, unregisters := control.snapshot()
		require.Len(t, authorizes, 1, "the continuation authorizes exactly one send")
		require.Len(t, registers, 1)
		require.Equal(t, 1, unregisters)
		got := authorizes[0]
		require.Equal(t, callID.String(), got.Subject.BillingCallID, "the continuation keeps the thinker's call funding")
		require.Equal(t, bf402Account, got.AccountID)
		require.Equal(t, bf402Store, got.Subject.StoreID)
		require.Equal(t, handle.ExposureID, got.RootExposure.ExposureID, "the continuation reuses the thinker's admitted root")
		require.Equal(t, handle.QuoteID, got.RootExposure.QuoteID)
		require.Equal(t, handle.ExposureID, got.ExpectedRootAdmission)
		require.NotEqual(t, "thinker-bleg", got.Subject.BLegID, "the continuation opens its own B-leg")
		require.Equal(t, int64(1), got.SendOrdinal)
		require.Equal(t, callID, continuation.facts.billingCallID)
		require.Same(t, state, continuation.facts.billingCallState)
		require.EqualValues(t, 1, opens.Load())
	})
}

// TestFinancialSafetyBF405_Auxiliary proves the real auxiliary client gives a
// separately billed child its own trusted call identity. The served parent
// request keeps the trusted submission but starts its own billing call, and the
// child never inherits the parent continuation's BillingCallID or root handle;
// forged request metadata cannot name the charged account or call.
func TestFinancialSafetyBF405_Auxiliary(t *testing.T) {
	t.Run("auxiliary", func(t *testing.T) {
		control := &bf402Control{}
		rig := newBF402Rig(t, control)
		admission := &bf405CountingAdmission{}
		rig.ex.BillingExposureAdmission = admission
		rig.ex.BillingIdentity.WireAccountID = func(context.Context, scope.PrincipalScopeView) string {
			return bf405TrustedAccount
		}
		rig.backend(1, func(ctx context.Context, _ aipapi.Call, candidate routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			rig.opens.Add(1)
			facts := bf402PreparedFacts(bf402Digest("bf405-"+candidate.Primary.Backend), bf402FinalEstimate)
			facts.Model = candidate.Primary.Model
			if _, err := billing.BeforePreparedSend(ctx, facts); err != nil {
				rig.recordHelper(err)
				return nil, err
			}
			rig.sends.Add(1)
			return bf402SuccessStream(), nil
		})

		parentCtx := submission.WithAuthority(bf402PrincipalContext(), bf405ParentAuthority())
		require.NoError(t, rig.execute(parentCtx))

		parentAuthorizes, _, _, _ := control.snapshot()
		require.Len(t, parentAuthorizes, 1, "the parent attempt authorizes exactly one send")
		parentCallID := parentAuthorizes[0].Subject.BillingCallID
		require.NotEmpty(t, parentCallID)
		require.NotEqual(t, bf405ParentCallID.String(), parentCallID,
			"a served tool continuation starts its own billing call; the trusted claim is lineage for the parent invocation it continues")
		parentBLeg := parentAuthorizes[0].Subject.BLegID

		client := auxreq.NewClient(func() auxreq.ExecutorRunner { return rig.ex })
		stream, err := client.Stream(parentCtx, auxiliary.Request{
			Call: bf405ChildCall(),
			Role: "compaction_continuity_extractor",
		})
		require.NoError(t, err, "a separately billed auxiliary child runs under the trusted account")
		require.NoError(t, drainBF402Stream(t.Context(), stream))

		authorizes, _, registers, unregisters := control.snapshot()
		require.Len(t, authorizes, 2, "the auxiliary child authorizes its own send")
		require.Len(t, registers, 2, "the child registers its own account work")
		require.Equal(t, 2, unregisters, "each request-scoped registration is released once")

		child := authorizes[1]
		require.NotEqual(t, parentCallID, child.Subject.BillingCallID,
			"a lineage change must not make the child borrow the parent call funding")
		require.NotEqual(t, parentBLeg, child.Subject.BLegID, "the child opens its own B-leg")
		require.NotEmpty(t, child.Subject.BillingCallID)
		require.Equal(t, bf405TrustedAccount, parentAuthorizes[0].AccountID, "the parent is billed to the resolver's trusted account")
		require.Equal(t, bf405TrustedAccount, child.AccountID, "the child is billed to the resolver's trusted account")
		require.Equal(t, bf402Store, child.Subject.StoreID, "the child uses the trusted store lineage")
		require.Equal(t, child.Subject.BillingCallID, child.RootExposure.BillingCallID,
			"the child presents its own admitted root, never the parent's")
		require.NotEqual(t, bf405ParentCallID.String(), child.RootExposure.BillingCallID)

		require.Equal(t, 2, admission.calls)
		require.Equal(t, []string{bf405TrustedAccount, bf405TrustedAccount}, admission.accountIDs,
			"both admissions receive the trusted account input, not a fixture echo")
		require.Len(t, admission.callIDs, 2, "the child obtains its own root admission")
		require.Equal(t, parentCallID, admission.callIDs[0])
		require.Equal(t, child.Subject.BillingCallID, admission.callIDs[1],
			"the second admission names the child's own call, not the parent's or forged metadata")

		require.EqualValues(t, 2, rig.sends.Load(), "each funded request sends once")
	})
}
