package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func TestCandidateAdmission_ContinuationPinReportedBeforeGenerationControlRejection(t *testing.T) {
	t.Parallel()
	ex := TestExecutor()
	ex.ProtocolCompatibility = config.ProtocolReject
	cand := routing.AttemptCandidate{Key: "backend:model", Primary: routing.Primary{Backend: "backend", Model: "model"}}
	be := execbackend.Backend{Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming)}
	call := aipapi.Call{Options: aipapi.GenerationOptions{StopSequences: []string{"END"}}}
	ctx := routing.WithContinuationConstraint(context.Background(), &routing.ContinuationConstraint{
		Lineage: aipcont.Lineage{ProviderBound: true, ProviderID: "pinned-backend", Model: "model", CandidateKey: "pinned-backend:model"},
	})
	out := ex.evaluateCandidateAdmission(ctx, "trace", call, cand, be, capabilities.NewFailoverRequirementSet(call), false)
	if !errors.Is(out.admitRes.ProjectionError, routing.ErrContinuationCandidatePinned) {
		t.Fatalf("projection error = %v, want ErrContinuationCandidatePinned", out.admitRes.ProjectionError)
	}
}
