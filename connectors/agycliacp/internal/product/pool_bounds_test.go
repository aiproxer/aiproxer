package product

import (
	"testing"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/connector-support/acp/acptest"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
)

// TestEngine_BoundsLiveProcessesAcrossSessions pins the bounded subprocess
// pool every CLI connector inherits from acp.BoundedPoolConfig: distinct
// session churn must never accumulate more than 4 live agent processes,
// while a repeated session reuses its process.
func TestEngine_BoundsLiveProcessesAcrossSessions(t *testing.T) {
	t.Parallel()
	models := []modelinventory.Model{{
		CanonicalID: "agy/google/gemini-3.5-flash", NativeID: "google/gemini-3.5-flash", DisplayName: "google/gemini-3.5-flash",
	}}
	starter := &acptest.CountingStarter{}
	engine := NewWithStarter(Config{
		ConnectorConfig: acp.ConnectorConfig{DefaultWorkspace: t.TempDir()},
		Inventory:       modelinventory.StaticProvider{Source: modelinventory.SourceStaticBuiltin, Models: models},
	}, starter)
	t.Cleanup(func() { _ = engine.Close() })
	tracking, ok := engine.Inventory.(interface{ AcceptInventory([]modelinventory.Model) })
	if !ok {
		t.Fatal("engine inventory does not accept inventory")
	}
	tracking.AcceptInventory(models)
	acptest.AssertPoolBounds(t, engine, starter)
}
