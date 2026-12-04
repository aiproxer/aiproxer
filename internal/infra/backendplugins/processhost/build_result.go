package processhost

import (
	"sync"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/safety"
)

// BuildResult is a composition-owned backend construction outcome.
// Lifecycle cleanup is not part of the core-consumed Backend value.
type BuildResult struct {
	Backend execbackend.Backend
	cleanup func() error
	once    sync.Once
	err     error
}

// NewBuildResult pairs a core Backend with an idempotent cleanup.
func NewBuildResult(be execbackend.Backend, cleanup func() error) *BuildResult {
	return &BuildResult{Backend: be, cleanup: cleanup}
}

// Cleanup closes process/instance resources exactly once.
func (b *BuildResult) Cleanup() error {
	if b == nil {
		return nil
	}
	b.once.Do(func() {
		if b.cleanup != nil {
			// Containment runs inside the once: a panicking cleanup must not
			// unwind the caller, and it must not leave the cached result at nil
			// so that a later call reports success for work that never finished.
			b.err = safety.Call(safety.BoundaryWorker, "cleanup_build_result", b.cleanup)
		}
	})
	return b.err
}
