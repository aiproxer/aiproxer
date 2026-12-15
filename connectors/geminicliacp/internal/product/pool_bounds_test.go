package product

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/connector-support/acp/acptest"
)

// TestEngine_BoundsLiveProcessesAcrossSessions pins the bounded subprocess
// pool every CLI connector inherits from acp.BoundedPoolConfig: distinct
// session churn must never accumulate more than 4 live agent processes,
// while a repeated session reuses its process.
func TestEngine_BoundsLiveProcessesAcrossSessions(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	exe := filepath.Join(ws, "gemini")
	if err := os.WriteFile(exe, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	starter := &acptest.CountingStarter{}
	engine := NewWithStarter(Config{ConnectorConfig: acp.ConnectorConfig{Executable: exe, DefaultWorkspace: ws}}, starter)
	t.Cleanup(func() { _ = engine.Close() })
	acptest.AssertPoolBounds(t, engine, starter)
}
