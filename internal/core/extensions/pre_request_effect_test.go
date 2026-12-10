package extensions

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/prerequest"
)

func TestPreRequestEffect_WholeAdmissionAcceptsBeforeCommit(t *testing.T) {
	for _, outcome := range []string{"allow", "deny", "invalid", "cancel"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			effects := 0
			first := admissionFixture{"a", func(context.Context, *aipapi.Call, prerequest.Meta) (prerequest.Decision, error) {
				d := prerequest.Allow()
				d.AcceptedEffect = func(context.Context) error { effects++; return nil }
				return d, nil
			}}
			next := admissionFixture{"b", func(_ context.Context, call *aipapi.Call, _ prerequest.Meta) (prerequest.Decision, error) {
				if effects != 0 {
					t.Error("effect ran before entire chain")
				}
				switch outcome {
				case "deny":
					return prerequest.Deny("no"), nil
				case "invalid":
					call.Messages = nil
					call.Items = nil
				case "cancel":
					cancel()
				}
				return prerequest.Allow(), nil
			}}
			err := RunPreRequestStage(ctx, nil, nil, []prerequest.Handler{first, next}, runnerTestCall("ok"), prerequest.Meta{}, prerequest.Services{})
			if outcome == "allow" {
				if err != nil || effects != 1 {
					t.Fatalf("err=%v effects=%d", err, effects)
				}
			} else if err == nil || effects != 0 {
				t.Fatalf("err=%v effects=%d", err, effects)
			}
		})
	}
}

func TestPreRequestEffect_FailureUsesPreparedPosture(t *testing.T) {
	for _, mode := range []hooks.FailureMode{hooks.FailOpen, hooks.FailClosed} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			unavailable := 0
			f := scopedAdmissionFixture{admissionFixture{"effect", func(context.Context, *aipapi.Call, prerequest.Meta) (prerequest.Decision, error) {
				d := prerequest.Allow()
				d.AcceptedEffect = func(context.Context) error { return errors.New("closed handle") }
				return d, nil
			}}, scopedFixture{mode, &unavailable}}
			err := RunPreRequestStage(t.Context(), nil, nil, []prerequest.Handler{f}, runnerTestCall("ok"), prerequest.Meta{}, prerequest.Services{})
			if (err != nil) != (mode == hooks.FailClosed) || unavailable != 1 {
				t.Fatalf("err=%v unavailable=%d", err, unavailable)
			}
		})
	}
}

func TestPreRequestEffect_PublicationFollowsCommitAndKeepsEvidence(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			var order []string
			unavailable := 0
			f := scopedAdmissionFixture{admissionFixture{"effect", func(context.Context, *aipapi.Call, prerequest.Meta) (prerequest.Decision, error) {
				d := prerequest.Allow()
				d.Evidence = &prerequest.Evidence{ReasonCode: "bounded_reason", Annotations: map[string]string{"pin": "bounded"}}
				d.AcceptedEffect = func(context.Context) error {
					order = append(order, "commit")
					if fail {
						return errors.New("failed")
					}
					return nil
				}
				return d, nil
			}}, scopedFixture{hooks.FailOpen, &unavailable}}
			observer := stageRecordFunc(func(r policydecision.Record) {
				order = append(order, "publish")
				if r.Annotations["pin"] != "bounded" {
					t.Error("lost accepted evidence")
				}
			})
			ctx := WithDecisionEvidence(t.Context(), &DecisionEvidence{Emitter: NewEvidenceEmitter(observer, nil, false)})
			err := RunPreRequestStage(ctx, nil, nil, []prerequest.Handler{f}, runnerTestCall("ok"), prerequest.Meta{}, prerequest.Services{})
			want := []string{"commit", "publish"}
			if fail {
				want = []string{"commit"}
			}
			if err != nil || !reflect.DeepEqual(order, want) {
				t.Fatalf("err=%v order=%v want=%v", err, order, want)
			}
		})
	}
}

func TestPreRequestEffect_IndependentEvidenceDoesNotDependOnCommit(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			unavailable, evidence, effects := 0, 0, 0
			f := scopedAdmissionFixture{admissionFixture{"effect", func(context.Context, *aipapi.Call, prerequest.Meta) (prerequest.Decision, error) {
				return prerequest.Decision{
					Evidence:                    &prerequest.Evidence{ReasonCode: "independent"},
					EvidenceIndependentOfEffect: true,
					AcceptedEffect: func(context.Context) error {
						effects++
						if fail {
							return errors.New("failed")
						}
						return nil
					},
				}, nil
			}}, scopedFixture{hooks.FailOpen, &unavailable}}
			observer := stageRecordFunc(func(r policydecision.Record) {
				if r.ReasonCode != "independent" {
					t.Errorf("unexpected evidence: %+v", r)
				}
				evidence++
			})
			ctx := WithDecisionEvidence(t.Context(), &DecisionEvidence{Emitter: NewEvidenceEmitter(observer, nil, false)})
			err := RunPreRequestStage(ctx, nil, nil, []prerequest.Handler{f}, runnerTestCall("ok"), prerequest.Meta{}, prerequest.Services{})
			if err != nil || evidence != 1 || effects != 1 || (unavailable == 1) != fail {
				t.Fatalf("err=%v evidence=%d effects=%d unavailable=%d", err, evidence, effects, unavailable)
			}
		})
	}
}

func TestPreRequestEffect_FailedDeniedAndDiscardedResultsDoNotCommit(t *testing.T) {
	for _, kind := range []string{"failed", "denied", "discarded"} {
		t.Run(kind, func(t *testing.T) {
			committed, unavailable := 0, 0
			first := admissionFixture{"a", func(context.Context, *aipapi.Call, prerequest.Meta) (prerequest.Decision, error) {
				d := prerequest.Allow()
				d.AcceptedEffect = func(context.Context) error { committed++; return nil }
				if kind == "failed" {
					return d, errors.New("failure")
				}
				d.Deny = true
				d.DenyMessage = "no"
				return d, nil
			}}
			var h prerequest.Handler = first
			if kind == "discarded" {
				h = scopedAdmissionFixture{first, scopedFixture{hooks.FailOpen, &unavailable}}
			}
			err := RunPreRequestStage(t.Context(), nil, nil, []prerequest.Handler{h}, runnerTestCall("ok"), prerequest.Meta{}, prerequest.Services{})
			if (err != nil) != (kind == "denied") || committed != 0 {
				t.Fatalf("err=%v committed=%d", err, committed)
			}
		})
	}
}
