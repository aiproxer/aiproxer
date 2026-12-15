package product

import (
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/connector-support/acp/acptest"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func newScriptedCountingEngine(t *testing.T) (*Engine, *acptest.CountingStarter) {
	t.Helper()
	starter := &acptest.CountingStarter{Inner: &acp.ScriptedStarter{
		SessionConfigOptions: []map[string]any{
			{"type": "select", "id": "model", "currentValue": "default-model", "options": []any{map[string]any{"value": "default-model"}}},
			{"type": "select", "id": "thought_level", "currentValue": "max", "options": []any{map[string]any{"value": "max"}}},
		},
	}}
	engine := NewWithStarter(Config{ConnectorConfig: acp.ConnectorConfig{Model: "default-model", DefaultWorkspace: t.TempDir()}}, starter)
	t.Cleanup(func() { _ = engine.Close() })
	return engine, starter
}

func TestEngine_BoundsSuccessfulTurnsAndReusesSession(t *testing.T) {
	t.Parallel()
	engine, starter := newScriptedCountingEngine(t)
	acptest.AssertPoolBounds(t, engine, starter)
}

// TestEngine_ReusesAuthoritativeOnlySession pins CodeBuddy's pool key: a
// repeated turn carrying only an authoritative session ID reuses one
// process, and a distinct authoritative ID gets its own. Keying by the
// client session ID instead would collapse both authoritative-only
// sessions onto the shared default and start only one process.
func TestEngine_ReusesAuthoritativeOnlySession(t *testing.T) {
	t.Parallel()
	engine, starter := newScriptedCountingEngine(t)
	turn := func(authoritativeID string) {
		t.Helper()
		call := &aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, ID: "msg-0", Status: aipapi.ItemStatusCompleted, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}}
		call.Session.AuthoritativeSessionID = authoritativeID
		acptest.RunTurn(t, engine, call)
	}
	turn("authoritative-a")
	turn("authoritative-a")
	if got := starter.Starts(); got != 1 {
		t.Fatalf("repeated authoritative-only session started %d processes, want 1", got)
	}
	turn("authoritative-b")
	if got := starter.Starts(); got != 2 {
		t.Fatalf("distinct authoritative-only session started %d processes total, want 2", got)
	}
}

func TestEngine_RejectsImagesWithoutStartingProcess(t *testing.T) {
	t.Parallel()
	starter := &acptest.CountingStarter{}
	engine := NewWithStarter(Config{ConnectorConfig: acp.ConnectorConfig{Model: "default-model", DefaultWorkspace: t.TempDir()}}, starter)
	t.Cleanup(func() { _ = engine.Close() })
	for _, call := range []*aipapi.Call{
		{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartImageRef}}}}},
	} {
		stream, err := engine.Open(t.Context(), call)
		if stream != nil {
			_ = stream.Close()
		}
		if !errors.Is(err, aipapi.ErrCapabilityReject) {
			t.Fatalf("wanted capability rejection, got %v", err)
		}
	}
	if starter.Starts() != 0 {
		t.Fatal("image request started a process")
	}
}
