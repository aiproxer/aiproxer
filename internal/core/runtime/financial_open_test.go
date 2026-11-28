package runtime

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/largebody"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
)

// These assertions cover the runtime's evidence handoff, not settlement amounts.
// An invoked Open is potentially payable even when it returns no usable stream.
func TestFinancialSafetyBF103(t *testing.T) {
	for _, wire := range []bool{false, true} {
		path := "canonical"
		if wire {
			path = "wire"
		}
		t.Run(path, func(t *testing.T) {
			for _, scenario := range []string{"accepted_error", "accepted_timeout", "preopen", "paid_loser"} {
				// AttemptGuard is a canonical preflight port; an already accepted
				// wire assessment does not execute it.
				if wire && scenario == "preopen" {
					continue
				}
				t.Run(scenario, func(t *testing.T) {
					rig := newBindPanicRig(t)
					var accepted atomic.Int32
					acceptedLoser := make(chan struct{})
					boom := errors.New("accepted request lost its response")
					open := func(ctx context.Context) (aipapi.ManagedEventStream, error) {
						accepted.Add(1)
						if scenario == "paid_loser" {
							close(acceptedLoser)
						}
						if scenario == "accepted_timeout" || scenario == "paid_loser" {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return nil, boom
					}
					backend := func(fn func(context.Context) (aipapi.ManagedEventStream, error)) execbackend.Backend {
						return execbackend.Backend{
							Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
							Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
								return fn(ctx)
							},
							OpenWire: func(ctx context.Context, _ largebody.WireOpenRequest) (aipapi.ManagedEventStream, error) {
								return fn(ctx)
							},
						}
					}
					be := backend(open)
					if scenario == "accepted_timeout" {
						be.FinalizeBilling = func(context.Context, execbackend.BillingFinalizationInput) (aipapi.Event, error) {
							return phase5EvidenceEvent("bf103-authoritative", aipapi.UsageSourceProviderReported, aipapi.UsageAuthorityAuthoritative, 7, 3, 11), nil
						}
					}
					rig.ex.Backends = map[string]execbackend.Backend{"loser": be}
					selector := "loser:m"
					if scenario == "preopen" {
						rig.ex.AttemptGuard = &refusingGuard{}
					}
					if scenario == "accepted_timeout" {
						rig.ex.Now = ttftRemainingClock(200 * time.Millisecond)
						selector = "{ttft_timeout=1}loser:m"
					}
					if scenario == "paid_loser" {
						selector = "loser:m!winner:m"
						rig.ex.Backends["winner"] = backend(func(ctx context.Context) (aipapi.ManagedEventStream, error) {
							select {
							case <-acceptedLoser:
								return makeStreamWithEvents(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "winner"}, aipapi.Event{Kind: aipapi.EventResponseFinished}), nil
							case <-ctx.Done():
								return nil, ctx.Err()
							}
						})
					}
					ctx, cancel := context.WithTimeout(execview.WithPrincipal(context.Background(), execview.PrincipalView{ID: "usr-bf103"}), 5*time.Second)
					defer cancel()
					var stream aipapi.EventStream
					var err error
					if wire {
						src := newTestSource(`{"model":"gpt-4o","messages":[{"role":"user","content":"probe"}]}`)
						acc := makeTestAcceptedAssessment(t, "gen-1", "openai-chat", src, false, "loser:m", "winner:m")
						acc.WireRequest.CandidateModel = selector
						var result largebody.ExecutionResult
						result, err = rig.ex.ExecuteLargeBody(ctx, acc, src)
						stream = result.Stream
					} else {
						stream, err = rig.ex.Execute(ctx, canonicalPanicCall("call-bf103", selector))
					}
					if scenario == "paid_loser" {
						require.NoError(t, err)
						t.Cleanup(func() { _ = stream.Close() })
						for {
							_, recvErr := stream.Recv(ctx)
							if recvErr != nil {
								require.ErrorIs(t, recvErr, io.EOF)
								break
							}
						}
					} else {
						require.Error(t, err)
					}
					wantAccepted := int32(1)
					wantOutcome := usageevidence.LegOutcomeFailed
					if scenario == "preopen" {
						wantAccepted = 0
						wantOutcome = usageevidence.LegOutcomeNeverStarted
					}
					require.Equal(t, wantAccepted, accepted.Load())
					rig.sink.mu.Lock()
					legs := append([]usageevidence.CallLegUsageRecord(nil), rig.sink.legs...)
					rig.sink.mu.Unlock()
					var found []usageevidence.CallLegUsageRecord
					for _, leg := range legs {
						if leg.BackendID == "loser" {
							found = append(found, leg)
						}
					}
					require.Len(t, found, 1, "one terminal handoff for the refused/accepted leg")
					if scenario == "paid_loser" {
						require.Contains(t, []usageevidence.LegOutcome{usageevidence.LegOutcomeFailed, usageevidence.LegOutcomeCanceled}, found[0].Outcome)
					} else {
						require.Equal(t, wantOutcome, found[0].Outcome)
					}
					if scenario == "accepted_timeout" {
						require.True(t, found[0].Evidence.Cost.Present)
						require.Equal(t, int64(11), found[0].Evidence.Cost.NanoUnits)
					}
				})
			}
		})
	}
}
