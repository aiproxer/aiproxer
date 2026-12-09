package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/prerequest"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcatalog"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/workspace"
)

type admissionFixture struct {
	id  string
	run func(context.Context, *aipapi.Call, prerequest.Meta) (prerequest.Decision, error)
}

func (f admissionFixture) ID() string                   { return f.id }
func (admissionFixture) Order() int                     { return 0 }
func (admissionFixture) FailureMode() hooks.FailureMode { return hooks.FailOpen }
func (f admissionFixture) Handle(ctx context.Context, call *aipapi.Call, meta prerequest.Meta, _ prerequest.Services) (prerequest.Decision, error) {
	return f.run(ctx, call, meta)
}

type catalogFixture struct{ admissionFixture }

func (f catalogFixture) Handle(ctx context.Context, call *aipapi.Call, m toolcatalog.CatalogMeta, _ toolcatalog.Services) error {
	_, err := f.run(ctx, call, prerequest.Meta{Annotations: m.Annotations, Principal: m.Principal, Session: m.Session, Workspace: m.Workspace})
	return err
}

type scopedFixture struct {
	mode        hooks.FailureMode
	unavailable *int
}

func (s scopedFixture) PrepareStage(context.Context) hooks.StagePreparation {
	return hooks.StagePreparation{FailureMode: s.mode, ReadOnly: s.mode == hooks.FailOpen}
}

func (s scopedFixture) StageUnavailable(context.Context, policydecision.Context, hooks.FailureMode) (*policydecision.Record, error) {
	(*s.unavailable)++
	return nil, nil
}

type scopedAdmissionFixture struct {
	admissionFixture
	scopedFixture
}

type explicitPreparationFixture struct {
	scopedAdmissionFixture
	preparation hooks.StagePreparation
}

func (f explicitPreparationFixture) PrepareStage(context.Context) hooks.StagePreparation {
	return f.preparation
}

func TestTurnStage_EffectsIndependentOfFailureMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		prep hooks.StagePreparation
		want string
	}{
		{"binding with fail-open", hooks.StagePreparation{FailureMode: hooks.FailOpen}, "changed"},
		{"read-only with fail-closed", hooks.StagePreparation{FailureMode: hooks.FailClosed, ReadOnly: true}, "original"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var unavailable int
			f := explicitPreparationFixture{scopedAdmissionFixture{admissionFixture{"fixture", func(_ context.Context, call *aipapi.Call, _ prerequest.Meta) (prerequest.Decision, error) {
				setRunnerTestText(call, "changed")
				return prerequest.Allow(), nil
			}}, scopedFixture{unavailable: &unavailable}}, tc.prep}
			call := runnerTestCall("original")
			if err := RunPreRequestStage(t.Context(), nil, nil, []prerequest.Handler{f}, call, prerequest.Meta{}, prerequest.Services{}); err != nil {
				t.Fatal(err)
			}
			if got := runnerTestText(call); got != tc.want || unavailable != 0 {
				t.Fatalf("call=%q want=%q unavailable=%d", got, tc.want, unavailable)
			}
		})
	}
}

type scopedCatalogFixture struct {
	catalogFixture
	scopedFixture
}

func runStageFixture(ctx context.Context, stage string, call *aipapi.Call, meta prerequest.Meta, first admissionFixture, scoped *scopedFixture, following admissionFixture) error {
	if stage == feature.StageIDPreRequest {
		var h prerequest.Handler = first
		if scoped != nil {
			h = scopedAdmissionFixture{first, *scoped}
		}
		return RunPreRequestStage(ctx, nil, nil, []prerequest.Handler{h, following}, call, meta, prerequest.Services{})
	}
	var f toolcatalog.Filter = catalogFixture{first}
	if scoped != nil {
		f = scopedCatalogFixture{catalogFixture{first}, *scoped}
	}
	m := toolcatalog.CatalogMeta{Annotations: meta.Annotations, Principal: meta.Principal, Session: meta.Session, Workspace: meta.Workspace}
	return RunToolCatalogFilterStage(ctx, nil, nil, []toolcatalog.Filter{f, catalogFixture{following}}, call, m, toolcatalog.Services{})
}

func TestTurnStage_OnlyParentCancellationStopsScopedObserve(t *testing.T) {
	for _, stage := range []string{feature.StageIDPreRequest, feature.StageIDToolCatalog} {
		for _, kind := range []string{"provider-local", "parent", "legacy"} {
			t.Run(stage+"/"+kind, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var unavailable, next int
				scoped := &scopedFixture{hooks.FailOpen, &unavailable}
				if kind == "legacy" {
					scoped = nil
				}
				first := admissionFixture{"a-fault", func(_ context.Context, _ *aipapi.Call, _ prerequest.Meta) (prerequest.Decision, error) {
					if kind == "parent" {
						cancel()
					}
					return prerequest.Decision{}, fmt.Errorf("provider stopped: %w", context.Canceled)
				}}
				following := admissionFixture{"z-following", func(context.Context, *aipapi.Call, prerequest.Meta) (prerequest.Decision, error) {
					next++
					return prerequest.Allow(), nil
				}}
				got := runStageFixture(ctx, stage, runnerTestCall("original"), prerequest.Meta{}, first, scoped, following)
				if kind == "provider-local" {
					if got != nil || unavailable != 1 || next != 1 {
						t.Errorf("local cancellation must pass with one unavailable: err=%v unavailable=%d next=%d", got, unavailable, next)
					}
				} else if !errors.Is(got, context.Canceled) || unavailable != 0 || next != 0 {
					t.Errorf("cancellation must stop without unavailable: err=%v unavailable=%d next=%d", got, unavailable, next)
				}
			})
		}
	}
}

type deadlineReceiveBarrier struct {
	context.Context
	at      time.Time
	release <-chan struct{}
}

func (c deadlineReceiveBarrier) Err() error {
	if !time.Now().Before(c.at) {
		<-c.release
	}
	return c.Context.Err()
}

func TestTurnStage_RejectsLateSuccessWithResultAndDeadlineReady(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		t.Run(fmt.Sprintf("scoped=%t", scoped), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const budget = time.Second
				release := make(chan struct{})
				parent := deadlineReceiveBarrier{t.Context(), time.Now().Add(budget), release}
				call := runnerTestCall("original")
				ev := &DecisionEvidence{TimeoutBudget: StaticTimeoutBudgetSource{Budget: budget}}
				completed := make(chan struct{})
				got := make(chan boundedProviderResult[string], 1)
				stage := turnStage{ctx: parent, mode: hooks.FailClosed}
				if scoped {
					stage.participant = scopedFixture{mode: hooks.FailClosed}
				}
				go func() {
					r, err := runTurnStageCall(stage, nil, ev, feature.StageIDToolCatalog, "fixture", nil, call, func(child context.Context, target *aipapi.Call) (string, error) {
						<-child.Done()
						time.Sleep(time.Nanosecond)
						setRunnerTestText(target, "late")
						close(completed)
						return "late decision", nil
					})
					if err != nil {
						r.Err = err
					}
					got <- r
				}()
				<-completed
				// The parent Err barrier stalls the receiver; Wait lets the worker
				// finish sending while the deadline notification is already ready.
				synctest.Wait()
				close(release)
				r := <-got
				if scoped {
					if !r.TimedOut || r.ParentCanceled || r.Value != "" || runnerTestText(call) != "original" {
						t.Errorf("late scoped success escaped deadline: timeout=%t canceled=%t value=%q call=%q", r.TimedOut, r.ParentCanceled, r.Value, runnerTestText(call))
					}
				} else if r.TimedOut || r.Err != nil || r.Value != "late decision" || runnerTestText(call) != "late" {
					t.Errorf("legacy ready-result preference changed: %+v, call=%q", r, runnerTestText(call))
				}
			})
		})
	}
}

type stageRecordFunc func(policydecision.Record)

func (f stageRecordFunc) OnPolicyDecision(_ context.Context, r policydecision.Record) error {
	f(r)
	return nil
}

func TestTurnStage_ObserveSnapshotCannotAffectFollowingHandler(t *testing.T) {
	for _, stage := range []string{feature.StageIDPreRequest, feature.StageIDToolCatalog} {
		for _, result := range []string{"success", "failure", "timeout"} {
			t.Run(stage+"/"+result, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const seed = "original"
					kv := func() map[string]string { return map[string]string{"seed": seed} }
					meta := prerequest.Meta{
						Annotations: kv(),
						Principal:   execview.PrincipalView{Roles: []string{seed}, Claims: kv()},
						Session:     session.SessionView{Labels: kv()},
						Workspace:   workspace.WorkspaceView{Markers: []string{seed}, Labels: kv()},
					}
					if stage == feature.StageIDPreRequest {
						meta.Scope = scope.PrincipalScopeView{Roles: []string{seed}, SafeClaims: kv(), PolicyLabels: kv()}
					}
					fields := func(m prerequest.Meta) []string {
						values := []string{m.Annotations["seed"], m.Annotations["returned"], m.Principal.Roles[0], m.Principal.Claims["seed"], m.Session.Labels["seed"], m.Workspace.Markers[0], m.Workspace.Labels["seed"]}
						if stage == feature.StageIDPreRequest {
							values = append(values, m.Scope.Roles[0], m.Scope.SafeClaims["seed"], m.Scope.PolicyLabels["seed"])
						}
						return values
					}
					assertUnchanged := func(m prerequest.Meta) {
						t.Helper()
						for i, got := range fields(m) {
							want := seed
							if i == 1 {
								want = ""
							}
							if got != want {
								t.Errorf("metadata field %d = %q; want %q", i, got, want)
							}
						}
					}
					assertOriginalCall := func(call *aipapi.Call) {
						t.Helper()
						if got := runnerTestText(call); got != seed {
							t.Errorf("observe mutated live call: %q", got)
						}
						if call.Extensions == nil || len(call.Extensions) != 0 {
							t.Errorf("observe changed live extensions: %v", call.Extensions)
						}
					}
					release, done := make(chan struct{}), make(chan struct{})
					first := admissionFixture{"a-observe", func(_ context.Context, call *aipapi.Call, m prerequest.Meta) (prerequest.Decision, error) {
						if result == "timeout" {
							defer close(done)
							<-release
						}
						m.Annotations["seed"], m.Principal.Roles[0], m.Principal.Claims["seed"] = "mutated", "mutated", "mutated"
						m.Session.Labels["seed"], m.Workspace.Markers[0], m.Workspace.Labels["seed"] = "mutated", "mutated", "mutated"
						if stage == feature.StageIDPreRequest {
							m.Scope.Roles[0], m.Scope.SafeClaims["seed"], m.Scope.PolicyLabels["seed"] = "mutated", "mutated", "mutated"
						}
						setRunnerTestText(call, "mutated")
						call.Extensions["observer-write"] = json.RawMessage("true")
						if result == "failure" {
							return prerequest.Decision{}, errors.New("check failed")
						}
						return prerequest.Decision{Annotations: map[string]string{"returned": "observe"}}, nil
					}}
					var unavailable, next int
					var records []policydecision.Record
					observer := stageRecordFunc(func(r policydecision.Record) { records = append(records, r) })
					ev := &DecisionEvidence{Emitter: NewEvidenceEmitter(observer, nil, false)}
					if result == "timeout" {
						ev.TimeoutBudget = StaticTimeoutBudgetSource{Budget: time.Second}
					}
					ctx := WithDecisionEvidence(t.Context(), ev)
					following := admissionFixture{"z-following", func(_ context.Context, call *aipapi.Call, m prerequest.Meta) (prerequest.Decision, error) {
						next++
						if result == "timeout" {
							close(release)
							<-done
						}
						assertUnchanged(m)
						assertOriginalCall(call)
						return prerequest.Allow(), nil
					}}
					call := runnerTestCall(seed)
					call.Extensions = make(map[string]json.RawMessage)
					if err := runStageFixture(ctx, stage, call, meta, first, &scopedFixture{hooks.FailOpen, &unavailable}, following); err != nil {
						t.Fatal(err)
					}
					assertOriginalCall(call)
					wantUnavailable := 1
					if result == "success" {
						wantUnavailable = 0
					}
					if next != 1 || unavailable != wantUnavailable {
						t.Errorf("following=%d unavailable=%d (want %d)", next, unavailable, wantUnavailable)
					}
					assertUnchanged(meta)
					if stage == feature.StageIDPreRequest && result == "success" {
						if len(records) != 2 || records[0].Effect != policydecision.EffectNone {
							t.Errorf("observe annotations must not project an annotation effect: %+v", records)
						}
					}
				})
			})
		}
	}
}

type attemptStageFixture struct {
	admissionFixture
}

func (f attemptStageFixture) HandleAttempt(ctx context.Context, call *aipapi.Call, _ request.AttemptMeta, _ request.Services) (request.AttemptDecision, error) {
	_, err := f.run(ctx, call, prerequest.Meta{})
	return request.AttemptDecision{Kind: request.AttemptContinue}, err
}

type scopedAttemptFixture struct {
	attemptStageFixture
	scopedFixture
}

func TestAttemptStage_ScopedObserveFailurePreservesOriginalCall(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(fmt.Sprintf("timeout=%t", timeout), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				call := runnerTestCall("original")
				call.Tools = []aipapi.ToolDef{}
				call.Extensions = map[string]json.RawMessage{}
				call.Instructions = []aipapi.Message{}
				want := aipapi.CloneCall(*call)
				var unavailable, next int
				first := scopedAttemptFixture{attemptStageFixture{admissionFixture{"a-fault", func(c context.Context, target *aipapi.Call, _ prerequest.Meta) (prerequest.Decision, error) {
					setRunnerTestText(target, "changed")
					if timeout {
						<-c.Done()
					}
					return prerequest.Decision{}, errors.New("fixture failure")
				}}}, scopedFixture{hooks.FailOpen, &unavailable}}
				following := attemptStageFixture{admissionFixture{"z-following", func(_ context.Context, target *aipapi.Call, _ prerequest.Meta) (prerequest.Decision, error) {
					next++
					if !reflect.DeepEqual(*target, want) {
						t.Errorf("following stage received changed call: %#v", *target)
					}
					return prerequest.Allow(), nil
				}}}
				// Only the faulty provider is bounded so a legacy following stage receives the live call.
				if timeout {
					ctx = WithDecisionEvidence(ctx, &DecisionEvidence{TimeoutBudget: attemptFailureBudget{}})
				}
				res, err := RunCandidateAttemptTransformStage(ctx, nil, nil, []request.AttemptTransform{first, following}, call, request.AttemptMeta{}, request.Services{})
				if err != nil || res.Excluded() || unavailable != 1 || next != 1 || !reflect.DeepEqual(*call, want) {
					t.Fatalf("original call not preserved: result=%+v err=%v unavailable=%d next=%d call=%#v", res, err, unavailable, next, *call)
				}
			})
		})
	}
}

type attemptFailureBudget struct{}

func (attemptFailureBudget) TimeoutFor(_, id string) time.Duration {
	if id == "a-fault" {
		return time.Millisecond
	}
	return 0
}

type preOpenEvidenceFixture struct {
	attemptStageFixture
	scopedFixture
	validate func(context.Context) error
}

func (f preOpenEvidenceFixture) ValidatePreOpen(ctx context.Context, _ aipapi.Call, _ request.PreOpenMeta) (string, error) {
	return "checked", f.validate(ctx)
}

func (f preOpenEvidenceFixture) StageUnavailable(_ context.Context, d policydecision.Context, _ hooks.FailureMode) (*policydecision.Record, error) {
	return &policydecision.Record{Stage: d.Stage, Provider: policydecision.ProviderRef{ID: d.ProviderID, Stage: d.Stage}, BLegID: d.BLegID, Outcome: policydecision.OutcomeError, Effect: policydecision.EffectNone}, nil
}

func (f preOpenEvidenceFixture) ReportDecision(_ context.Context, d policydecision.Context, result policydecision.AcceptedDecision) *policydecision.Record {
	return &policydecision.Record{Stage: d.Stage, Provider: policydecision.ProviderRef{ID: d.ProviderID, Stage: d.Stage}, BLegID: d.BLegID, Outcome: result.Outcome, Effect: result.Effect}
}

func TestPreOpenEvidenceRetainsAllocatedBLeg(t *testing.T) {
	for _, result := range []string{"success", "failure", "timeout"} {
		t.Run(result, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var records []policydecision.Record
				ev := &DecisionEvidence{Emitter: NewEvidenceEmitter(stageRecordFunc(func(r policydecision.Record) { records = append(records, r) }), nil, false)}
				if result == "timeout" {
					ev.TimeoutBudget = StaticTimeoutBudgetSource{Budget: time.Millisecond}
				}
				ctx := WithDecisionEvidence(execctx.WithViews(t.Context(), execctx.Views{Attempt: execview.AttemptView{BLegID: "parent-leg"}}), ev)
				fixture := preOpenEvidenceFixture{
					attemptStageFixture: attemptStageFixture{admissionFixture{id: "validator"}},
					scopedFixture:       scopedFixture{mode: hooks.FailOpen},
					validate: func(ctx context.Context) error {
						if result == "success" {
							return nil
						}
						if result == "timeout" {
							<-ctx.Done()
						}
						return errors.New("validation unavailable")
					},
				}
				for _, leg := range []string{"candidate-a", "candidate-b"} {
					if err := RunPreOpenValidator(ctx, nil, nil, fixture, fixture, aipapi.Call{}, request.PreOpenMeta{AttemptMeta: request.AttemptMeta{BLegID: leg}}); err != nil {
						t.Fatal(err)
					}
				}
				if len(records) != 2 || records[0].BLegID != "candidate-a" || records[1].BLegID != "candidate-b" {
					t.Fatalf("lost attempt attribution: %+v", records)
				}
				want := policydecision.OutcomeError
				if result == "success" {
					want = policydecision.OutcomeAllow
				}
				for _, r := range records {
					if r.Outcome != want {
						t.Errorf("outcome = %s, want %s", r.Outcome, want)
					}
				}
				if views, _ := execctx.FromContext(ctx); views.Attempt.BLegID != "parent-leg" {
					t.Fatalf("attempt evidence changed parent views: %+v", views.Attempt)
				}
			})
		})
	}
}
