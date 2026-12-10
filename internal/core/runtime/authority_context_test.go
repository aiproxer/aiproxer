package runtime

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
)

func TestAuthorityAdmission_LiveContextTerminationIsNotUnavailable(t *testing.T) {
	for _, stage := range []string{"request", "attempt_direct", "attempt_coordinated", "preview_direct", "preview_coordinated"} {
		for _, deadline := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/deadline=%t", stage, deadline), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					svc := &recordingAuthorityService{}
					ex, backend, _ := newAuthorityRuntimeTestExecutor(t, svc)
					if stage == "request" || stage == "attempt_coordinated" || stage == "preview_coordinated" {
						ex.RequestCoordinator, ex.AttemptCoordinator = BuildAuthorityCoordinators(svc, nil)
					}
					ctx, cancel := context.WithCancel(t.Context())
					if deadline {
						cancel()
						ctx, cancel = context.WithTimeout(t.Context(), time.Second)
					}
					defer cancel()
					svc.admitFn = func(usagelimit.AdmissionInput) (usagelimit.AdmissionResult, error) {
						if !deadline {
							cancel()
						}
						<-ctx.Done()
						return usagelimit.AdmissionResult{}, fmt.Errorf("private authority diagnostic: %w", ctx.Err())
					}
					call := limitTestCall(aipapi.DeliveryModeStreaming)
					var err error
					switch stage {
					case "request":
						_, err = ex.admitRequestAuthorityOnce(ctx, call.ID, "a", "trace", scope.PrincipalScopeView{})
					case "attempt_direct", "attempt_coordinated":
						_, err = ex.admitAttemptAuthority(ctx, "trace", "a", b2bua.BLegRecord{BLegID: "b", Seq: 1}, *call, authorityCandidate(), accountingpreflight.Decision{}, false)
					default:
						_, ran, previewErr := ex.previewAndApplyAttemptClamps(ctx, call, authorityCandidate(), "a", "b")
						require.True(t, ran)
						err = previewErr
					}
					require.ErrorIs(t, err, ctx.Err())
					var unavailable *authoritycoord.UnavailableError
					require.NotErrorAs(t, err, &unavailable)
					require.False(t, aipapi.IsPolicyFailure(err), "live context termination became policy failure: %v", err)
					require.EqualValues(t, 1, svc.admitCalls.Load())
					require.Zero(t, backend.openCalls.Load())
				})
			})
		}
	}
}
