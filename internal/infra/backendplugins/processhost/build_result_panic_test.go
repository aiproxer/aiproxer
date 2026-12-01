package processhost

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/safety"
)

// A panicking build cleanup is an owned failure, not a process end: it must not
// escape the caller through the once, and a repeated call must report the same
// failure instead of success.
func TestBuildResultCleanup_PanicIsContainedAndRetained(t *testing.T) {
	t.Parallel()

	calls := 0
	br := NewBuildResult(execbackend.Backend{}, func() error {
		calls++
		panic("build cleanup panic")
	})

	var pe *safety.PanicError
	if err := br.Cleanup(); !errors.As(err, &pe) {
		t.Fatalf("first cleanup = %v, want a typed safety.PanicError", err)
	}
	if calls != 1 {
		t.Fatalf("cleanup runs = %d, want 1", calls)
	}

	var again *safety.PanicError
	if err := br.Cleanup(); !errors.As(err, &again) {
		t.Fatalf("second cleanup = %v, want the retained panic failure", err)
	}
	if calls != 1 {
		t.Fatalf("cleanup runs after repeat = %d, want 1", calls)
	}
	if again.Boundary() != safety.BoundaryWorker {
		t.Fatalf("boundary = %q, want %q", again.Boundary(), safety.BoundaryWorker)
	}
}
