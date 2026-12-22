package runtime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/stretchr/testify/require"
)

func TestExecute_CorrectiveReplacementLimitDenial(t *testing.T) {
	details := aipapi.LimitDenialDetails{Class: aipapi.LimitClassCaller, Reason: aipapi.LimitReasonQuota, Disclosure: aipapi.LimitDisclosureScoped, PublicLimitID: "replacement-limit"}
	refusal, err := aipapi.NewLimitDenialError(details)
	require.NoError(t, err)
	for _, tc := range []struct {
		name        string
		providerErr error
	}{
		{name: "validated denial"},
		{name: "unavailable not a denial", providerErr: refusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var realAttempts []authority.AttemptAdmission
			svc := &recordingAuthorityService{
				requestAdmitResult: testReserveRequestDecision("request-h"),
				admitFn: func(in authority.AttemptAdmission) (authority.Decision, error) {
					realAttempts = append(realAttempts, in)
					if len(realAttempts) == 1 {
						return testReserveInputDecision("attempt-h", 3), nil
					}
					return testDenyDecision(&details), tc.providerErr
				},
			}
			ex, backend, _ := newAuthorityRuntimeTestExecutor(t, svc)
			installTestAttemptAuthority(ex, svc)
			attachPhase6Coordinators(ex)
			ex.EmptyVisibleTurnRetry = EmptyVisibleTurnRetryPolicy{Enabled: true}
			ex.MaxAttempts = 3
			logs := &bytes.Buffer{}
			ex.Log = slog.New(slog.NewJSONHandler(logs, nil))
			capture := &abortJoinCapture{}
			wireAbortBilling(ex, capture)
			backend.openFn = func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				frames := emptyVisibleTurnRetryReplacementB1()
				frames[2].Accounting = aipapi.UsageAccountingMetadata{
					Plane: aipapi.UsagePlaneProviderBillable, Source: aipapi.UsageSourceProviderReported,
					Authority: aipapi.UsageAuthorityAuthoritative, DedupeKey: "correction-usage",
				}
				return aipapi.NewFixedEventStream(frames), nil
			}
			call := limitTestCall(aipapi.DeliveryModeStreaming)
			stream, err := ex.Execute(t.Context(), call)
			require.NoError(t, err)
			require.NotNil(t, stream)
			defer func() { require.NoError(t, stream.Close()) }()
			_, err = stream.Recv(t.Context())
			require.Error(t, err, "a discarded empty attempt must not emit a frame")
			var upstream *aipapi.UpstreamFailureError
			require.ErrorAs(t, err, &upstream)
			require.Equal(t, aipapi.PhasePreOutput, upstream.Phase)
			require.True(t, upstream.Recoverable)
			if tc.providerErr == nil {
				requireLimitDenial(t, err, details)
			} else {
				_, isLimit := errors.AsType[*aipapi.LimitDenialError](err)
				require.False(t, isLimit, "an unavailable replacement is not a limit refusal")
			}
			_, err = stream.Recv(t.Context())
			require.ErrorIs(t, err, io.EOF)
			require.EqualValues(t, 1, backend.openCalls.Load())
			require.Len(t, realAttempts, 2)
			require.Equal(t, realAttempts[0].ALegID, realAttempts[1].ALegID)
			require.NotEqual(t, realAttempts[0].BLegID, realAttempts[1].BLegID)
			require.EqualValues(t, 3, svc.admitCalls.Load(), "one logical request plus two attempt admits")
			require.EqualValues(t, 1, svc.settleCalls.Load())
			require.Equal(t, "attempt-h", testSettlementReservationID(svc.lastSettle()))
			require.Equal(t, "swallowed", svc.lastSettle().Kind)
			require.EqualValues(t, 1, svc.releaseCalls.Load())
			require.Equal(t, "request-h", testRequestReleaseReservationID(svc.lastRequestRelease()))
			assertEmptyVisibleTurnRetryDecisions(t, logs, emptyVisibleTurnRetryLoopDecision{outcome: "failed"})
			attempts, err := ex.Store.LoadAttempts(t.Context(), realAttempts[0].ALegID)
			require.NoError(t, err)
			require.Len(t, attempts, 1)
			require.Equal(t, aipapi.AttemptSwallowedFailure, attempts[0].Outcome)
			calls, legs := capture.snapshot()
			require.Len(t, calls, 1)
			require.Equal(t, usageevidence.TurnOutcomeFailed, calls[0].Outcome)
			_, err = usageevidence.JoinCompleteCall(calls[0], legs)
			require.NoError(t, err)
			require.Len(t, legs, 2)
			for _, leg := range legs {
				if leg.BLegID == realAttempts[0].BLegID {
					require.Equal(t, usageevidence.LegOutcomeSwallowed, leg.Outcome)
					require.Equal(t, usageevidence.SurfacedNo, leg.Surfaced)
					require.True(t, leg.Evidence.OutputTokens.Present)
					require.EqualValues(t, 5, leg.Evidence.OutputTokens.Value)
				} else {
					require.Equal(t, realAttempts[1].BLegID, leg.BLegID)
					require.Equal(t, usageevidence.LegOutcomeNeverStarted, leg.Outcome)
				}
			}
		})
	}
}
