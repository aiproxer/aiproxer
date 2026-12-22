package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
)

type blockingAuthorityService struct {
	settleCalls          atomic.Int64
	releaseCalls         atomic.Int64
	releaseSucceeds      atomic.Bool
	releaseHadLiveBudget atomic.Bool
	lastErr              atomic.Value
}

func (s *blockingAuthorityService) Admit(context.Context, authority.AttemptAdmission) (authority.Decision, error) {
	return testAllowDecision(), nil
}

func (s *blockingAuthorityService) wait(ctx context.Context) error {
	<-ctx.Done()
	err := ctx.Err()
	s.lastErr.Store(err)
	return err
}

func (s *blockingAuthorityService) Settle(ctx context.Context, _ authority.AttemptSettlement) (authority.Settlement, error) {
	s.settleCalls.Add(1)
	return authority.Settlement{}, s.wait(ctx)
}

func (s *blockingAuthorityService) Release(ctx context.Context, _ authority.AttemptRelease) error {
	s.releaseCalls.Add(1)
	if s.releaseSucceeds.Load() {
		deadline, ok := ctx.Deadline()
		s.releaseHadLiveBudget.Store(ctx.Err() == nil && ok && time.Until(deadline) > 0)
		return nil
	}
	return s.wait(ctx)
}

func boundedAuthorityLifecycle(t *testing.T, svc *blockingAuthorityService) authorityLifecycle {
	t.Helper()
	ex := &Executor{}
	installTestAttemptAuthority(ex, svc)
	state := testAuthorityStateForDecision(testReserveInputDecision("reservation", 1))
	state.cleanupTimeout = 500 * time.Millisecond
	return testAuthorityLifecycle(ex, state, routing.AttemptCandidate{})
}

func assertBoundedAuthorityCall(t *testing.T, call func()) {
	t.Helper()
	started := time.Now()
	call()
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("authority cleanup elapsed %v, want bounded", elapsed)
	}
}

func TestAuthorityLifecycleDetachedOperationsAreBounded(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(context.Background())
	cancel()

	t.Run("fallback release gets a fresh deadline", func(t *testing.T) {
		t.Parallel()
		svc := &blockingAuthorityService{}
		svc.releaseSucceeds.Store(true)
		lifecycle := boundedAuthorityLifecycle(t, svc)
		assertBoundedAuthorityCall(t, func() { lifecycle.Settle(parent, authorityCompletionCancellation, aipapi.Event{}, true) })
		if svc.settleCalls.Load() != 1 || svc.releaseCalls.Load() != 1 {
			t.Fatalf("calls settle=%d release=%d, want one each", svc.settleCalls.Load(), svc.releaseCalls.Load())
		}
		if err, _ := svc.lastErr.Load().(error); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("context error = %v, want deadline exceeded", err)
		}
		if !svc.releaseHadLiveBudget.Load() || !lifecycle.Settled() {
			t.Fatal("fallback release must receive a fresh live budget and settle the lifecycle")
		}
	})

	t.Run("release", func(t *testing.T) {
		t.Parallel()
		svc := &blockingAuthorityService{}
		lifecycle := boundedAuthorityLifecycle(t, svc)
		assertBoundedAuthorityCall(t, func() { lifecycle.Release(parent) })
		if svc.releaseCalls.Load() != 1 {
			t.Fatalf("release calls = %d", svc.releaseCalls.Load())
		}
	})
}
