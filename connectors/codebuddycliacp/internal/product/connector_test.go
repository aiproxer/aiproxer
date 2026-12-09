package product

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
)

func newTestSpec() *codebuddySpec {
	return &codebuddySpec{
		cfg: Config{ConnectorConfig: acp.ConnectorConfig{
			Model:            "configured-model",
			DefaultWorkspace: "/tmp/ws",
		}},
		index:       acp.NewModelIndex(nil),
		prefixSlash: vendorPrefix + "/",
		exe:         "/usr/local/bin/codebuddy.exe",
	}
}

func TestBuildCommand_usesExactNativeModel(t *testing.T) {
	t.Parallel()
	spec := newTestSpec()
	cmd, cwd, env, err := spec.BuildCommand("deepseek-v4.1-flash", "/tmp/ws")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/usr/local/bin/codebuddy.exe", "--acp", "--model", "deepseek-v4.1-flash"}
	if strings.Join(cmd, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("cmd = %#v", cmd)
	}
	if cwd != "/tmp/ws" || env[len(env)-1] != "CODEBUDDY_CODE_DISABLE_BACKGROUND_TASKS=1" {
		t.Fatalf("cwd=%q or missing background-task disable flag", cwd)
	}
}

func TestBuildCommand_rejectsEmptyModel(t *testing.T) {
	t.Parallel()
	if _, _, _, err := newTestSpec().BuildCommand("", "/tmp/ws"); !errors.Is(err, ErrUnknownModel) {
		t.Fatalf("err = %v", err)
	}
}

func TestResolveModel_exactCanonicalAndNative(t *testing.T) {
	t.Parallel()
	spec := newTestSpec()
	spec.publishInventory([]modelinventory.Model{
		{CanonicalID: "codebuddy/deepseek-v4.1-flash", NativeID: "deepseek-v4.1-flash"},
		{CanonicalID: "codebuddy/openai/gpt-example", NativeID: "openai/gpt-example"},
	}, nil)

	for _, in := range []string{
		"codebuddy/deepseek-v4.1-flash",
		"codebuddy:deepseek-v4.1-flash",
		"deepseek-v4.1-flash",
	} {
		if got := spec.ResolveModel(in); got != "deepseek-v4.1-flash" {
			t.Fatalf("ResolveModel(%q) = %q", in, got)
		}
	}
	// Native ids may contain a provider namespace; they are preserved exactly.
	if got := spec.ResolveModel("codebuddy/openai/gpt-example"); got != "openai/gpt-example" {
		t.Fatalf("namespaced native id = %q", got)
	}
	if got := spec.ResolveModel("not-a-model"); got != "" {
		t.Fatalf("unknown model resolved to %q", got)
	}
}

func TestResolveModel_beforeDiscoverySendsOperatorIdentity(t *testing.T) {
	t.Parallel()
	spec := newTestSpec()
	if got := spec.ResolveModel("operator-model"); got != "operator-model" {
		t.Fatalf("pre-discovery identity = %q", got)
	}
	if got := spec.ResolveModel(""); got != "configured-model" {
		t.Fatalf("default = %q", got)
	}
}

func TestResolveExecutable_explicitInvalidIsActionable(t *testing.T) {
	t.Parallel()
	_, err := resolveExecutable(&acp.ExecutableCache{}, "/nonexistent/codebuddy")
	if err == nil || !strings.Contains(err.Error(), "configured executable") {
		t.Fatalf("err = %v", err)
	}
}

func TestResolveExecutable_envInvalidIsActionable(t *testing.T) {
	t.Setenv("CODEBUDDY_CLI_BIN", "/nonexistent/codebuddy")
	_, err := resolveExecutable(&acp.ExecutableCache{}, "")
	if err == nil || !strings.Contains(err.Error(), "CODEBUDDY_CLI_BIN") {
		t.Fatalf("err = %v", err)
	}
}

func TestPermission_rejectSelectsOfferedOnceOption(t *testing.T) {
	t.Parallel()
	params := json.RawMessage(`{"options":[
		{"kind":"allow_always","optionId":"allow_always"},
		{"kind":"allow_once","optionId":"allow"},
		{"kind":"reject_once","optionId":"reject"}
	]}`)
	got, _ := json.Marshal(respondToPermissionRequest(params, false))
	if string(got) != `{"outcome":{"optionId":"reject","outcome":"selected"}}` {
		t.Fatalf("selection = %s", got)
	}
}

func TestPermission_rejectCancelsWithoutOnceOption(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`{"options":[{"kind":"allow_always","optionId":"allow_always"}]}`,
		`{"options":[{"kind":"reject_once","optionId":""}]}`,
		`{"options":[{"kind":"reject_once","optionId":"x"},{"kind":"reject_once","optionId":"x"}]}`,
		`{"options":[{"kind":"reject_once","optionId":"x"},{"kind":"reject_once","optionId":"y"}]}`,
		`not-json`,
	} {
		got, _ := json.Marshal(respondToPermissionRequest(json.RawMessage(raw), false))
		if string(got) != `{"outcome":{"outcome":"cancelled"}}` {
			t.Fatalf("%s => %s", raw, got)
		}
	}
}

func TestPermission_autoAcceptSelectsAllowOnceOnly(t *testing.T) {
	t.Parallel()
	h := &codebuddyServerRequestHandler{autoAccept: true}
	params := json.RawMessage(`{"options":[
		{"kind":"allow_always","optionId":"allow_always"},
		{"kind":"allow_once","optionId":"allow"}
	]}`)
	got, err := h.HandleServerRequest(context.Background(), "session/request_permission", nil, params)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got)
	if string(raw) != `{"outcome":{"optionId":"allow","outcome":"selected"}}` {
		t.Fatalf("selection = %s", raw)
	}
}

func TestPermission_unknownMethodIsNotHandled(t *testing.T) {
	t.Parallel()
	h := &codebuddyServerRequestHandler{}
	if _, err := h.HandleServerRequest(context.Background(), "_codebuddy.ai/command", nil, nil); err == nil {
		t.Fatal("unknown method must return an error for -32601")
	}
}

func TestTerminalResultError_cleanRefusalAndSuccessUseDefault(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"refusal", "end_turn", "cancelled"} {
		if err := newTestSpec().TerminalResultError(map[string]any{"stopReason": reason}); err != nil {
			t.Fatalf("%s produced %v", reason, err)
		}
	}
}

func TestSessionOptions_matchAdvertisedIDs(t *testing.T) {
	t.Parallel()
	spec := newTestSpec()
	if spec.EffortConfigID() != "thought_level" {
		t.Fatalf("effort id = %q", spec.EffortConfigID())
	}
	got := spec.InitialSessionOptions("deepseek-v4.1-flash")
	if len(got) != 1 || got["model"] != "deepseek-v4.1-flash" {
		t.Fatalf("initial options = %#v", got)
	}
}

func TestPolicies_strictTerminalAndUsage(t *testing.T) {
	t.Parallel()
	spec := newTestSpec()
	if !spec.RequireTerminalPromptResponse() {
		t.Fatal("strict terminal policy must be on")
	}
	if !spec.SuppressContextOccupancyUsage() {
		t.Fatal("context occupancy must not be billable usage")
	}
	if opts := spec.TransportOptions(); !opts.RefuseOutOfTurnRequests {
		t.Fatalf("transport options = %+v", opts)
	}
	if got := spec.RuntimeIdentity(&aipapi.Call{}); !strings.HasPrefix(got, "request:") {
		t.Fatalf("unidentified call runtime = %q", got)
	}
	call := &aipapi.Call{}
	call.Session.AuthoritativeSessionID = "conv-1"
	if got := spec.RuntimeIdentity(call); got != "session:conv-1" {
		t.Fatalf("authoritative runtime = %q", got)
	}
}
