package ledgerstore

import (
	"context"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/controlplane"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/infra/controlplane/observers"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	cp "github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
)

type excludingPolicy struct{}

func (excludingPolicy) ID() string                     { return "fixture-policy" }
func (excludingPolicy) Order() int                     { return 0 }
func (excludingPolicy) FailureMode() hooks.FailureMode { return hooks.FailClosed }
func (excludingPolicy) HandleAttempt(context.Context, *aipapi.Call, request.AttemptMeta, request.Services) (request.AttemptDecision, error) {
	return request.AttemptDecision{Kind: request.AttemptPolicyExcludeCandidate, ReasonCode: "candidate_excluded"}, nil
}

func (excludingPolicy) ReportDecision(_ context.Context, d policydecision.Context, result policydecision.AcceptedDecision) *policydecision.Record {
	return &policydecision.Record{
		TraceID: "trace", ALegID: "aleg", Stage: " " + d.Stage + " ",
		Provider: policydecision.ProviderRef{ID: "fixture-policy", Stage: d.Stage},
		Outcome:  result.Outcome, Effect: result.Effect, ReasonCode: result.ReasonCode,
	}
}

func TestCandidatePolicyExclusionsNormalizeWhitespaceStageAndHaveDistinctDurableSourceKeys(t *testing.T) {
	t.Parallel()
	store := newSQLiteStoreForTest(t, nil)
	status := controlplane.NewStatus(cp.CapabilityStatus{State: cp.CapabilityReady, RecordingPolicy: cp.RecordingBestEffort})
	recorder := controlplane.NewRecorderService(store, status, controlplane.RecorderConfig{Policy: cp.RecordingBestEffort})
	normalizer := controlplane.NewNormalizer(nil, cp.SourceRef{Name: "fixture", Version: "v1"}, controlplane.NewScopeFlattener())
	observer := observers.NewPolicyObserverAdapter(observers.PolicyObserverAdapterConfig{Normalizer: normalizer, Recorder: recorder})
	ctx := extensions.WithDecisionEvidence(t.Context(), &extensions.DecisionEvidence{Emitter: extensions.NewEvidenceEmitter(observer, nil, false)})
	prefix := strings.Repeat("candidate", 32)
	for _, key := range []string{prefix + "-a", prefix + "-b", prefix + "-a", ""} {
		res, err := extensions.RunCandidateAttemptTransformStage(ctx, nil, nil, []request.AttemptTransform{excludingPolicy{}}, &aipapi.Call{}, request.AttemptMeta{CandidateKey: key}, request.Services{})
		if err != nil || !res.Excluded() {
			t.Fatalf("candidate was not excluded: %v, %v", res, err)
		}
	}
	page, err := store.Events(ctx, cp.EventQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 3 {
		t.Fatalf("want two distinct candidate decisions and one unkeyed decision, got %d", len(page.Items))
	}
	const legacy = "policy:trace:candidate_attempt_transform:fixture-policy:aleg:_:0:candidate_excluded"
	keys := map[string]bool{}
	for _, ev := range page.Items {
		if ev.Policy() == nil || ev.Policy().Outcome != "skip" {
			t.Fatalf("unexpected decision: %+v", ev.Policy())
		}
		if strings.Contains(ev.SourceEventKey, prefix) {
			t.Fatalf("raw candidate key leaked into source key")
		}
		keys[ev.SourceEventKey] = true
	}
	if len(keys) != 3 || !keys[legacy] {
		t.Fatalf("unexpected source keys: %v", keys)
	}
}
