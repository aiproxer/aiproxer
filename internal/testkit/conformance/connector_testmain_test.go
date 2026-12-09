package conformance

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	os.Exit(RunWithConnectorBuildCleanup(m))
}
