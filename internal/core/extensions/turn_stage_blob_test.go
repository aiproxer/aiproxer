package extensions

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/prerequest"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
)

func TestTurnStageBlobAdmissionParity(t *testing.T) {
	const text = "fixture content"
	for _, mode := range []hooks.FailureMode{hooks.FailOpen, hooks.FailClosed} {
		for _, budget := range []time.Duration{0, time.Second} {
			for _, withdrawn := range []bool{false, true} {
				blob, withdraw := blobfixture.New(t, text)
				if withdrawn {
					withdraw()
				}
				call := runnerTestCall("")
				call.Messages[0].Parts[0].TextBlob = blob
				unavailable, invoked := 0, 0
				fixture := scopedAdmissionFixture{
					admissionFixture: admissionFixture{id: "fixture", run: func(_ context.Context, target *aipapi.Call, _ prerequest.Meta) (prerequest.Decision, error) {
						invoked++
						if part := target.Messages[0].Parts[0]; part.Text != text || part.TextBlob != nil {
							t.Errorf("admission received incomplete callback view: %+v", part)
						}
						return prerequest.Allow(), nil
					}},
					scopedFixture: scopedFixture{mode: mode, unavailable: &unavailable},
				}
				ctx := WithDecisionEvidence(t.Context(), &DecisionEvidence{TimeoutBudget: StaticTimeoutBudgetSource{Budget: budget}})
				err := RunPreRequestStage(ctx, nil, nil, []prerequest.Handler{fixture}, call, prerequest.Meta{}, prerequest.Services{})
				if withdrawn {
					if err == nil || !strings.Contains(err.Error(), "materialize canonical input") || invoked != 0 || unavailable != 0 {
						t.Errorf("withdrawn input was treated as a provider decision: err=%v invoked=%d unavailable=%d", err, invoked, unavailable)
					}
				} else if err != nil || invoked != 1 || unavailable != 0 {
					t.Errorf("valid input: err=%v invoked=%d unavailable=%d", err, invoked, unavailable)
				}
				if part := call.Messages[0].Parts[0]; part.Text != "" || part.TextBlob != blob {
					t.Errorf("original inline/blob representation was not preserved: %+v", part)
				}
			}
		}
	}
}

type blobPreOpenCheck func(context.Context, aipapi.Call, request.PreOpenMeta) (string, error)

func (f blobPreOpenCheck) ValidatePreOpen(ctx context.Context, call aipapi.Call, meta request.PreOpenMeta) (string, error) {
	return f(ctx, call, meta)
}

func TestPreOpenValidatorBlobParity(t *testing.T) {
	const text = "fixture content"
	for _, run := range []func(context.Context, *slog.Logger, StageMetrics, request.AttemptTransform, request.PreOpenValidator, aipapi.Call, request.PreOpenMeta) error{RunPreAccountingValidator, RunPreOpenValidator} {
		for _, withdrawn := range []bool{false, true} {
			blob, withdraw := blobfixture.New(t, text)
			if withdrawn {
				withdraw()
			}
			call := runnerTestCall("")
			call.Messages[0].Parts[0].TextBlob = blob
			unavailable, invoked := 0, 0
			// Binding posture ensures both pre-accounting and final invocations evaluate.
			tr := preOpenEvidenceFixture{attemptStageFixture: attemptStageFixture{admissionFixture{id: "fixture"}}, scopedFixture: scopedFixture{mode: hooks.FailClosed, unavailable: &unavailable}}
			check := blobPreOpenCheck(func(_ context.Context, target aipapi.Call, _ request.PreOpenMeta) (string, error) {
				invoked++
				if part := target.Messages[0].Parts[0]; part.Text != text || part.TextBlob != nil {
					t.Errorf("validator received incomplete callback view: %+v", part)
				}
				return "checked", nil
			})
			err := run(t.Context(), nil, nil, tr, check, *call, request.PreOpenMeta{})
			if withdrawn {
				if err == nil || !strings.Contains(err.Error(), "materialize canonical input") || invoked != 0 || unavailable != 0 {
					t.Errorf("withdrawn input was treated as a provider decision: err=%v invoked=%d unavailable=%d", err, invoked, unavailable)
				}
			} else if err != nil || invoked != 1 || unavailable != 0 {
				t.Errorf("valid input: err=%v invoked=%d unavailable=%d", err, invoked, unavailable)
			}
			if part := call.Messages[0].Parts[0]; part.Text != "" || part.TextBlob != blob {
				t.Errorf("original representation changed: %+v", part)
			}
		}
	}
}
