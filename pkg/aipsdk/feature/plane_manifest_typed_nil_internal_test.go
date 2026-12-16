package feature

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
)

type typedNilAttemptTransform struct{}

func (*typedNilAttemptTransform) ID() string { return "typed-nil" }
func (*typedNilAttemptTransform) Order() int { return 0 }
func (*typedNilAttemptTransform) FailureMode() sdkhooks.FailureMode {
	return sdkhooks.FailClosed
}

func (*typedNilAttemptTransform) HandleAttempt(context.Context, *aipapi.Call, request.AttemptMeta, request.Services) (request.AttemptDecision, error) {
	return request.AttemptDecision{}, nil
}

func TestRequireNonNilAttemptTransforms_TypedNilEntryRejected(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("typed-nil attempt transform entry was accepted")
		}
	}()
	requireNonNilAttemptTransforms([]request.AttemptTransform{(*typedNilAttemptTransform)(nil)})
}
