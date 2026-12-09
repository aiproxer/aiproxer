package openresponses

import (
	"os"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/conformance"
)

func TestMain(m *testing.M) {
	os.Exit(conformance.RunWithConnectorBuildCleanup(m))
}
