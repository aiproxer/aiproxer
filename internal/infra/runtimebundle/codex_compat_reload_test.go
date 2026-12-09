package runtimebundle_test

import (
	"bytes"
	"io"
	"testing"

	"github.com/aiproxer/aiproxer/internal/infra/runtimebundle"
	"github.com/aiproxer/aiproxer/internal/stdhttp"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

// TestCodexCompatDeploymentReloadRejectsCollision proves the deployment guard
// also runs on the reload path: a candidate that enables codex-client-compat
// alongside an enabled openai-chatgpt-plan instance named openai-codex is
// rejected as ResultInvalid/StageLoad, and the live generation stays active.
func TestCodexCompatDeploymentReloadRejectsCollision(t *testing.T) {
	t.Parallel()
	path := newDogfoodConfig(t, "")
	host, err := runtimebundle.BuildHost(t.Context(), runtimebundle.BuildHostInput{
		ConfigPath:      path,
		Mandatory:       aipsdk.StandardDistributionRequirements(),
		LogWriter:       io.Discard,
		HandlerComposer: stdhttp.ComposeStandardHTTP,
	})
	if err != nil {
		t.Fatalf("BuildHost: %v", err)
	}
	hostServeCleanup(t, host)
	active := host.ActiveGenerationID()

	// The candidate adds both colliding rows: the SIWC backend keeps the
	// reserved instance id and the feature is enabled without renaming it.
	collision := func(body []byte) []byte {
		return bytes.Replace(body, []byte("  features:\n"), []byte(
			"    - kind: openai-chatgpt-plan\n"+
				"      id: openai-codex\n"+
				"      enabled: true\n"+
				"      config: {}\n"+
				"  features:\n"+
				"    - id: codex-compat\n"+
				"      kind: codex-client-compat\n"+
				"      enabled: true\n"+
				"      config: {}\n"), 1)
	}
	writeDogfood(t, path, "", collision)

	res := reloadHost(t, host, "codex-compat-collision")
	if res.Category != sdkreload.ResultInvalid {
		t.Fatalf("collision candidate = %+v, want ResultInvalid", res)
	}
	if res.ReasonCategory != "load" {
		t.Fatalf("collision candidate reason = %q, want load", res.ReasonCategory)
	}
	if res.ActiveGeneration != active || host.ActiveGenerationID() != active {
		t.Fatalf("collision candidate replaced generation %d with %d", active, host.ActiveGenerationID())
	}
	if !host.Ready() || !host.CanAcquireActive() {
		t.Fatal("host must keep serving the last-good generation after the rejected candidate")
	}
}
