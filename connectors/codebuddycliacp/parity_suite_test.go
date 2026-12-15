package codebuddycliacp_test

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/connector-support/acp"
	"github.com/aiproxer/aiproxer/connectors/codebuddycliacp/internal/product"
	"github.com/aiproxer/aiproxer/connectors/codebuddycliacp/internal/service"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin/conformance"
)

func TestParity_KindAuthConfigSecurity(t *testing.T) {
	t.Parallel()
	d, err := service.New().Describe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fac := d.Factories[0]
	if fac.Kind != "codebuddycliacp" || fac.AccessScope != backendplugin.AccessScopeLocalOnly || fac.CredentialMode != backendplugin.CredentialModeNone {
		t.Fatalf("%+v", fac)
	}
	cfg, err := service.ParseConfigYAML([]byte("model: deepseek-v4.1-flash\nauto_accept: true\ndefault_workspace: /tmp/c\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AutoAccept || cfg.Model != "deepseek-v4.1-flash" {
		t.Fatalf("%+v", cfg)
	}
}

func TestParity_ExeCacheInstanceIsolation(t *testing.T) {
	t.Parallel()
	dir1, dir2 := t.TempDir(), t.TempDir()
	exe1, exe2 := filepath.Join(dir1, "codebuddy"), filepath.Join(dir2, "codebuddy")
	for _, p := range []string{exe1, exe2} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c1, c2 := &acp.ExecutableCache{}, &acp.ExecutableCache{}
	e1, err := product.New(product.Config{
		ConnectorConfig: acp.ConnectorConfig{Executable: exe1, Model: "deepseek-v4.1-flash", DefaultWorkspace: dir1},
		ExeCache:        c1,
	})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := product.New(product.Config{
		ConnectorConfig: acp.ConnectorConfig{Executable: exe2, Model: "deepseek-v4.1-flash", DefaultWorkspace: dir2},
		ExeCache:        c2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if e1.ExecutableCache() == e2.ExecutableCache() || e1.ResolvedExecutable() == e2.ResolvedExecutable() {
		t.Fatal("instance isolation failed")
	}
	c1.Reset()
	if _, ok := c2.CheckExecutable(exe2); !ok {
		t.Fatal("cache2 polluted")
	}
}

// codebuddySessionOptions is the minimal advertised option set: model,
// reasoning effort and a non-select control that the shared decoder must
// ignore.
func codebuddySessionOptions() []map[string]any {
	return []map[string]any{
		{
			"type": "select", "id": "model", "name": "Model", "currentValue": "deepseek-v4.1-flash",
			"options": []any{
				map[string]any{"value": "deepseek-v4.1-flash", "name": "DeepSeek V4.1 Flash"},
				map[string]any{"value": "default-model", "name": "Auto"},
			},
		},
		{
			"type": "select", "id": "thought_level", "name": "Deep Thinking", "currentValue": "max",
			"options": []any{
				map[string]any{"value": "low", "name": "Low"},
				map[string]any{"value": "max", "name": "Max"},
			},
		},
		{"type": "boolean", "id": "multitask", "currentValue": false},
	}
}

func codebuddyModels() []acp.ModelInfo {
	return []acp.ModelInfo{
		{ModelID: "deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", Meta: json.RawMessage(`{"supportsImages":true,"supportsReasoning":true}`)},
		{ModelID: "default-model", Name: "Auto", Meta: json.RawMessage(`{"supportsImages":true,"supportsReasoning":false}`)},
	}
}

func TestParity_ConformanceAndScriptedStream(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	fakeBin := filepath.Join(ws, "codebuddy.exe")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := &service.Service{Starter: &acp.ScriptedStarter{
		SessionModels:        codebuddyModels(),
		SessionCurrentModel:  "deepseek-v4.1-flash",
		SessionConfigOptions: codebuddySessionOptions(),
	}}
	yaml := []byte("executable: \"" + strings.ReplaceAll(fakeBin, `\`, `\\`) + "\"\nmodel: deepseek-v4.1-flash\ndefault_workspace: \"" + strings.ReplaceAll(ws, `\`, `\\`) + "\"\n")
	rep := conformance.RunWith(context.Background(), svc, conformance.Options{
		ConfigYAML: yaml, SampleModel: "deepseek-v4.1-flash",
		DisableUsageRequirement: true,
	})
	if !rep.Ok() {
		t.Fatalf("failures=%v", rep.Failures())
	}
	inst, err := svc.Configure(context.Background(), backendplugin.ConfigureRequest{
		FactoryKind: service.FactoryKind, InstanceID: "c1", ConfigYAML: yaml,
		Negotiation: backendplugin.Negotiation{Compatible: true},
		RuntimePolicy: backendplugin.RuntimePolicy{
			DisableTransportRetries: true,
			MaxRequestBytes:         backendplugin.DefaultMaxMessageBytes,
			MaxStreamFrameBytes:     backendplugin.DefaultMaxStreamFrameBytes,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	models, err := inst.ListModels(context.Background(), 8)
	if err != nil {
		t.Fatalf("inventory err=%v", err)
	}
	// Enumeration is authoritative: exactly the ACP-advertised models, no
	// static union, with the exact native ids preserved.
	if len(models.Models) != 2 {
		t.Fatalf("inventory len=%d, want 2 enumerated models: %+v", len(models.Models), models.Models)
	}
	seen := map[string]backendplugin.ModelDescriptor{}
	for _, m := range models.Models {
		seen[m.CanonicalModelID] = m
	}
	deepseek, ok := seen["codebuddy/deepseek-v4.1-flash"]
	if !ok || deepseek.NativeModelID != "deepseek-v4.1-flash" {
		t.Fatalf("inventory missing exact model: %+v", models.Models)
	}
	if !deepseek.IsDefault || !deepseek.Capabilities.Streaming || deepseek.Capabilities.Vision || !deepseek.Capabilities.Reasoning {
		t.Fatalf("deepseek caps = %+v", deepseek.Capabilities)
	}
	auto, ok := seen["codebuddy/default-model"]
	if !ok || auto.NativeModelID != "default-model" {
		t.Fatalf("inventory missing Auto: %+v", models.Models)
	}
	if auto.Capabilities.Vision || auto.Capabilities.Reasoning {
		t.Fatalf("Auto must not advertise vision or reasoning: %+v", auto.Capabilities)
	}
	if models.InventorySource != "codebuddycliacp" {
		t.Fatalf("InventorySource = %q", models.InventorySource)
	}
	if models.FetchedUnixMS <= 0 {
		t.Fatalf("FetchedUnixMS = %d, want positive", models.FetchedUnixMS)
	}

	// A bounded response must not clear or shrink the connector allowlist.
	bounded, err := inst.ListModels(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(bounded.Models) != 1 {
		t.Fatalf("bounded len=%d", len(bounded.Models))
	}
	profile, err := inst.Resolve(t.Context(), &auto.CanonicalModelID)
	if err != nil || profile.Capabilities.Vision || profile.Capabilities.Reasoning {
		t.Fatalf("bounded inventory lost Auto's capabilities: profile=%+v err=%v", profile, err)
	}
	full, err := inst.ListModels(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Models) != 2 {
		t.Fatalf("allowlist truncated by an earlier bounded response: %+v", full.Models)
	}

	agent := acp.NewScriptedStdioAgent()
	svc.Starter = &acp.ScriptedStarter{
		Agent:                agent,
		SessionModels:        codebuddyModels(),
		SessionCurrentModel:  "deepseek-v4.1-flash",
		SessionConfigOptions: codebuddySessionOptions(),
	}
	inst2, err := svc.Configure(context.Background(), backendplugin.ConfigureRequest{
		FactoryKind: service.FactoryKind, InstanceID: "c2", ConfigYAML: yaml,
		Negotiation: backendplugin.Negotiation{Compatible: true},
		RuntimePolicy: backendplugin.RuntimePolicy{
			DisableTransportRetries: true,
			MaxRequestBytes:         backendplugin.DefaultMaxMessageBytes,
			MaxStreamFrameBytes:     backendplugin.DefaultMaxStreamFrameBytes,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst2.Close(context.Background()) })
	text := "hi"
	inv := backendplugin.Invocation{
		RequestID: "r", AttemptID: "a", ALegID: "a", BLegID: "b",
		CanonicalModelID: "deepseek-v4.1-flash",
		Items: []backendplugin.InvocationItem{{
			Kind: "message", ID: "msg-0", Status: "completed", Role: backendplugin.RoleUser,
			Content: []backendplugin.InvocationContentPart{{Kind: backendplugin.PartKindText, Text: &text}},
		}},
		Options: backendplugin.GenerationOptions{ResponseSchemaJSON: backendplugin.RawJSONAbsentValue()},
	}
	ms := &memStream{ctx: context.Background(), inbox: []backendplugin.ClientFrame{{
		Kind: backendplugin.ClientFrameStart, InstanceID: "c2", Invocation: &inv,
	}}}
	if err := inst2.Execute(ms); err != nil {
		t.Fatal(err)
	}
	var sawText, sawFinished bool
	for _, fr := range ms.outbox {
		if fr.Kind != backendplugin.ServerFrameEvent || fr.Event == nil {
			continue
		}
		if fr.Event.Kind == backendplugin.EventUsageDelta {
			t.Fatal("CodeBuddy reported unverified per-turn usage")
		}
		if fr.Event.Kind == backendplugin.EventTextDelta {
			sawText = true
		}
		if fr.Event.Kind == backendplugin.EventResponseFinished {
			sawFinished = true
			if fr.Event.FinishReason == nil || *fr.Event.FinishReason != "stop" {
				t.Fatalf("finish reason = %v", fr.Event.FinishReason)
			}
		}
	}
	if !sawText || !sawFinished || !agent.PromptSeen.Load() {
		t.Fatalf("sawText=%v sawFinished=%v prompt=%v", sawText, sawFinished, agent.PromptSeen.Load())
	}
}

type memStream struct {
	ctx    context.Context
	inbox  []backendplugin.ClientFrame
	outbox []backendplugin.ServerFrame
	ri     int
}

func (m *memStream) Context() context.Context { return m.ctx }
func (m *memStream) Recv() (backendplugin.ClientFrame, error) {
	if m.ri >= len(m.inbox) {
		return backendplugin.ClientFrame{}, io.EOF
	}
	f := m.inbox[m.ri]
	m.ri++
	return f, nil
}

func (m *memStream) Send(frame backendplugin.ServerFrame) error {
	m.outbox = append(m.outbox, frame)
	return nil
}
