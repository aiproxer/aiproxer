package product

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
)

func TestLoadModels_publishesExactInventory(t *testing.T) {
	t.Parallel()
	spec := newTestSpec()
	spec.cfg.Model = ""
	provider := newSessionModelsProvider(spec, &acp.ScriptedStarter{
		SessionModels: []acp.ModelInfo{
			{ModelID: "deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", Meta: json.RawMessage(`{"supportsImages":true,"supportsReasoning":true}`)},
			{ModelID: "default-model", Name: "Auto", Meta: json.RawMessage(`{"supportsImages":true,"supportsReasoning":false}`)},
		},
		SessionCurrentModel: "deepseek-v4.1-flash",
	}, t.TempDir())

	snap, err := provider.LoadModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Source != modelinventory.SourceRemote || snap.LoadedAt.IsZero() {
		t.Fatalf("snapshot = %+v", snap)
	}
	if len(snap.Models) != 2 {
		t.Fatalf("models = %+v", snap.Models)
	}
	first := snap.Models[0]
	if first.CanonicalID != "codebuddy/deepseek-v4.1-flash" || first.NativeID != "deepseek-v4.1-flash" || first.DisplayName != "DeepSeek V4.1 Flash" {
		t.Fatalf("model = %+v", first)
	}
	if got := spec.ResolveModel(""); got != first.NativeID {
		t.Fatalf("resolved default = %q, want %q", got, first.NativeID)
	}
	if !first.IsDefault || snap.Models[1].IsDefault {
		t.Fatalf("default flags = %v/%v", first.IsDefault, snap.Models[1].IsDefault)
	}
	if !spec.index.IsKnownNative("deepseek-v4.1-flash") || !spec.index.IsKnownNative("default-model") {
		t.Fatal("inventory was not published to the connector allowlist")
	}
	if !provider.SupportsReasoning("deepseek-v4.1-flash") || provider.SupportsReasoning("default-model") {
		t.Fatal("inventory did not preserve per-model reasoning support")
	}
}

// TestLoadModels_emptyDiscoveryPreservesPriorInventory proves a failed refresh
// never replaces a valid inventory with an empty success.
func TestLoadModels_emptyDiscoveryPreservesPriorInventory(t *testing.T) {
	t.Parallel()
	spec := newTestSpec()
	spec.publishInventory([]modelinventory.Model{
		{CanonicalID: "codebuddy/previous-model", NativeID: "previous-model"},
	}, nil)
	provider := newSessionModelsProvider(spec, &acp.ScriptedStarter{}, t.TempDir())

	_, err := provider.LoadModels(context.Background())
	var op *modelinventory.OperationalError
	if !errors.As(err, &op) || op.Code != modelinventory.ErrorCodeEmpty {
		t.Fatalf("err = %v", err)
	}
	if !spec.index.IsKnownNative("previous-model") {
		t.Fatal("empty refresh cleared the previous inventory")
	}
	if spec.ResolveModel("previous-model") != "previous-model" {
		t.Fatal("previous inventory no longer resolves")
	}
}

func TestLoadModels_cancelledBeforeDiscovery(t *testing.T) {
	t.Parallel()
	provider := newSessionModelsProvider(newTestSpec(), nil, t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := provider.LoadModels(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
