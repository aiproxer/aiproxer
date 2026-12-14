package diagnostics_test

// 2601-10 stage 10A RED pin (test-only): catalog default major
// (requirement 2.4). Red at HEAD (DefaultHostProtocolMajor = 1); flips
// green in 10D when the default becomes 2.

import (
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/backendplugins/diagnostics"
)

func TestWireBreak_DefaultHostProtocolMajorIs2(t *testing.T) {
	t.Parallel()
	if diagnostics.DefaultHostProtocolMajor != 2 {
		t.Fatalf("RED 10A/10D: DefaultHostProtocolMajor = %d at HEAD, want 2", diagnostics.DefaultHostProtocolMajor)
	}
}
