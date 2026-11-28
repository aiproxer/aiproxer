package auxreq_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/auxreq"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/submission"
)

type queuedSubmissionObservation struct {
	authority    submission.Authority
	hasAuthority bool
	hasScope     bool
	scope        scope.PrincipalScopeView
	callID       string
	canceled     bool
}

// A queued job is detached from the submitting context. Its child funding
// attribution must survive that handoff without reusing the parent's call.
func TestBackgroundScheduler_QueuedAuxiliaryRetainsBF405Submission(t *testing.T) {
	for _, bound := range []bool{false, true} {
		name := "direct"
		if bound {
			name = "generation_bound"
		}
		t.Run(name, func(t *testing.T) {
			firstStarted := make(chan struct{})
			releaseFirst := make(chan struct{})
			released := false
			defer func() {
				if !released {
					close(releaseFirst)
				}
			}()
			observed := make(chan queuedSubmissionObservation, 1)
			var calls atomic.Int32
			runner := backgroundRunner(func(ctx context.Context, call *aipapi.Call) (aipapi.EventStream, error) {
				if calls.Add(1) == 1 {
					close(firstStarted)
					select {
					case <-releaseFirst:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return finishedStream(), nil
				}
				authority, hasAuthority := submission.AuthorityFromContext(ctx)
				principal, hasScope := scope.ScopeFromContext(ctx)
				observed <- queuedSubmissionObservation{
					authority: authority, hasAuthority: hasAuthority,
					scope: principal, hasScope: hasScope,
					callID: call.ID, canceled: ctx.Err() != nil,
				}
				return finishedStream(), nil
			})
			scheduler := newBackground(context.Background(), t, func() auxreq.ExecutorRunner { return runner },
				auxreq.SchedulerConfig{Workers: 1, QueueCapacity: 1})
			var client auxiliary.BackgroundClient = scheduler
			if bound {
				client = scheduler.BindRunner(runner)
			}
			_, err := client.SubmitCollect(context.Background(), backgroundRequest(),
				auxiliary.SubmitOptions{CoalesceKey: "blocker"})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-firstStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("blocking worker did not start")
			}

			parent := submission.Authority{
				SubmissionID: "submission-parent", BillingCallID: "billing-call-parent",
				Kind: submission.KindToolContinuation, Source: submission.SourceAuthenticatedContinuation,
				Scope: submission.Scope{
					TenantID: "tenant-parent", PrincipalID: "principal-parent",
					SessionID: "session-parent", ALegID: "a-leg-parent",
					StoreID: "store-parent", CallID: "call-parent",
				},
			}
			submitCtx, cancel := context.WithCancel(context.Background())
			submitCtx = submission.WithAuthority(submitCtx, parent)
			submitCtx = scope.WithScope(submitCtx, scope.PrincipalScopeView{
				SubjectKind: scope.SubjectHuman, TenantID: scope.Known("tenant-parent"),
				PrincipalID: scope.Known("principal-parent"), Origin: scope.OriginClient,
			})
			req := backgroundRequest()
			req.Call.ID = "call-parent"
			id, err := client.SubmitCollect(submitCtx, req,
				auxiliary.SubmitOptions{CoalesceKey: "queued-child"})
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			close(releaseFirst)
			released = true
			awaitCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			if _, err := client.Await(awaitCtx, id); err != nil {
				t.Fatal(err)
			}
			got := <-observed
			if !got.hasAuthority || got.authority.SubmissionID != parent.SubmissionID ||
				got.authority.Kind != submission.KindFollowUp ||
				got.authority.Source != submission.SourceHarnessAdapter {
				t.Fatalf("queued child submission = %+v (present=%t)", got.authority, got.hasAuthority)
			}
			if got.authority.BillingCallID != "" || got.authority.Scope != (submission.Scope{
				TenantID: parent.Scope.TenantID, PrincipalID: parent.Scope.PrincipalID,
			}) {
				t.Fatalf("queued child borrowed parent billing or invocation scope: %+v", got.authority)
			}
			if got.callID == parent.Scope.CallID || got.canceled || !got.hasScope ||
				got.scope.Origin != scope.OriginInternal ||
				got.scope.TenantID.String() != parent.Scope.TenantID ||
				got.scope.PrincipalID.String() != parent.Scope.PrincipalID {
				t.Fatalf("queued execution did not retain isolated child attribution: %+v", got)
			}
		})
	}
}

func TestBackgroundScheduler_QueuedAuxiliaryDoesNotInventSubmission(t *testing.T) {
	cases := []struct {
		name string
		ctx  context.Context
	}{
		{name: "absent", ctx: context.Background()},
		{name: "local_command", ctx: submission.WithAuthority(context.Background(), submission.Authority{
			Kind: submission.KindLocalCommand, Source: submission.SourceLocalCommand,
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			observed := make(chan bool, 1)
			runner := backgroundRunner(func(ctx context.Context, _ *aipapi.Call) (aipapi.EventStream, error) {
				_, present := submission.AuthorityFromContext(ctx)
				observed <- present
				return finishedStream(), nil
			})
			scheduler := newBackground(context.Background(), t, func() auxreq.ExecutorRunner { return runner },
				auxreq.SchedulerConfig{})
			id, err := scheduler.SubmitCollect(tc.ctx, backgroundRequest(), auxiliary.SubmitOptions{CoalesceKey: tc.name})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := scheduler.Await(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			if <-observed {
				t.Fatal("unattributed auxiliary job gained submission authority")
			}
		})
	}
}
