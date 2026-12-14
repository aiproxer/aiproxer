package repair

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
)

func TestResolveRepairTool_ExactLastMatchWinsAndClones(t *testing.T) {
	t.Parallel()
	first := json.RawMessage(`{"type":"string"}`)
	last := json.RawMessage(`{"type":"object"}`)
	catalog := []aipapi.ToolDef{
		{Name: "run", Parameters: first},
		{Name: "other", Parameters: json.RawMessage(`{}`)},
		{Name: "run", Parameters: last},
	}
	tool, toolName, nameChanged, failReason := resolveRepairTool(Input{Catalog: catalog}, "run")
	if failReason != "" || nameChanged || toolName != "run" {
		t.Fatalf("toolName=%q nameChanged=%v failReason=%q", toolName, nameChanged, failReason)
	}
	if string(tool.Parameters) != `{"type":"object"}` {
		t.Fatalf("resolved last duplicate Parameters=%q", tool.Parameters)
	}
	last[2] = 'X'
	if string(tool.Parameters) != `{"type":"object"}` {
		t.Fatalf("resolved Parameters aliased caller bytes: %q", tool.Parameters)
	}
}

func TestResolveRepairTool_UniqueNormalizedAndDetached(t *testing.T) {
	t.Parallel()
	params := json.RawMessage(`{"type":"object"}`)
	catalog := []aipapi.ToolDef{
		{Name: "get_weather", Parameters: params},
		{Name: "other_tool", Parameters: json.RawMessage(`{"type":"string"}`)},
	}
	tool, toolName, nameChanged, failReason := resolveRepairTool(Input{Catalog: catalog}, "Get-Weather")
	if failReason != "" || !nameChanged || toolName != "get_weather" {
		t.Fatalf("toolName=%q nameChanged=%v failReason=%q", toolName, nameChanged, failReason)
	}
	if string(tool.Parameters) != `{"type":"object"}` {
		t.Fatalf("normalized match Parameters=%q", tool.Parameters)
	}
	params[2] = 'X'
	if string(tool.Parameters) != `{"type":"object"}` {
		t.Fatalf("normalized match aliased caller bytes: %q", tool.Parameters)
	}
}

func TestResolveRepairTool_AmbiguousNormalizedAndExactPrecedence(t *testing.T) {
	t.Parallel()
	catalog := []aipapi.ToolDef{
		{Name: "get_weather", Parameters: json.RawMessage(`{}`)},
		{Name: "Get-Weather", Parameters: json.RawMessage(`{}`)},
	}
	if _, _, _, failReason := resolveRepairTool(Input{Catalog: catalog}, "getweather"); failReason != toolcall.ReasonAmbiguousToolName {
		t.Fatalf("failReason=%q want %q", failReason, toolcall.ReasonAmbiguousToolName)
	}
	tool, _, nameChanged, failReason := resolveRepairTool(Input{Catalog: catalog}, "get_weather")
	if failReason != "" || nameChanged || tool.Name != "get_weather" {
		t.Fatalf("exact must win over ambiguity: name=%q nameChanged=%v failReason=%q", tool.Name, nameChanged, failReason)
	}
	tool, _, nameChanged, failReason = resolveRepairTool(Input{Catalog: catalog}, "Get-Weather")
	if failReason != "" || nameChanged || tool.Name != "Get-Weather" {
		t.Fatalf("second exact must win over ambiguity: name=%q nameChanged=%v failReason=%q", tool.Name, nameChanged, failReason)
	}
}

func TestResolveRepairTool_EdgeCasesAndLargeCatalog(t *testing.T) {
	t.Parallel()
	if _, _, _, failReason := resolveRepairTool(Input{}, "run"); failReason != toolcall.ReasonUnrepairable {
		t.Fatalf("empty catalog failReason=%q", failReason)
	}
	emptyNorm := []aipapi.ToolDef{{Name: "keep", Parameters: json.RawMessage(`{}`)}}
	if _, _, _, failReason := resolveRepairTool(Input{Catalog: emptyNorm}, "---"); failReason != toolcall.ReasonUnrepairable {
		t.Fatalf("empty normalized name failReason=%q", failReason)
	}

	large := make([]aipapi.ToolDef, 0, 64)
	for i := range 64 {
		large = append(large, aipapi.ToolDef{Name: "tool_" + string(rune('a'+i%26)) + string(rune('0'+i/26)), Parameters: json.RawMessage(`{"type":"object"}`)})
	}
	large = append(large, aipapi.ToolDef{Name: "Find-Item", Parameters: json.RawMessage(`{"type":"object"}`)})
	large = append(large, aipapi.ToolDef{Name: "other_extra", Parameters: json.RawMessage(`{}`)})
	if tool, toolName, nameChanged, failReason := resolveRepairTool(Input{Catalog: large}, "find_item"); failReason != "" || !nameChanged || toolName != "Find-Item" || tool.Name != "Find-Item" {
		t.Fatalf("large catalog normalized: name=%q changed=%v reason=%q", tool.Name, nameChanged, failReason)
	}
	if tool, _, nameChanged, failReason := resolveRepairTool(Input{Catalog: large}, "Find-Item"); failReason != "" || nameChanged || tool.Name != "Find-Item" {
		t.Fatalf("large catalog exact: name=%q changed=%v reason=%q", tool.Name, nameChanged, failReason)
	}

	fast := aipapi.ToolDef{Name: "run", Parameters: json.RawMessage(`{"type":"object"}`)}
	tool, toolName, nameChanged, failReason := resolveRepairTool(Input{Tool: fast, Catalog: []aipapi.ToolDef{{Name: "other"}}}, "run")
	if failReason != "" || nameChanged || toolName != "run" || string(tool.Parameters) != `{"type":"object"}` {
		t.Fatalf("resolved Tool fast path: name=%q changed=%v reason=%q params=%q", toolName, nameChanged, failReason, tool.Parameters)
	}
	fast.Parameters[2] = 'X'
	if string(tool.Parameters) != `{"type":"object"}` {
		t.Fatalf("resolved Tool Parameters aliased caller bytes: %q", tool.Parameters)
	}

	nilParams := []aipapi.ToolDef{{Name: "nil_params", Parameters: nil}, {Name: "empty_params", Parameters: json.RawMessage{}}}
	tool, _, _, _ = resolveRepairTool(Input{Catalog: nilParams}, "nil_params")
	if tool.Parameters != nil {
		t.Fatalf("nil Parameters=%v", tool.Parameters)
	}
	tool, _, _, _ = resolveRepairTool(Input{Catalog: nilParams}, "empty_params")
	if tool.Parameters == nil || len(tool.Parameters) != 0 {
		t.Fatalf("empty Parameters=%v", tool.Parameters)
	}
}

// TestEngineRepair_CatalogResolutionSemantics pins the observable resolution
// outcomes through Engine.Repair: duplicate exact names resolve to the last
// entry, and an exact hit wins even when the normalized name is ambiguous.
func TestEngineRepair_CatalogResolutionSemantics(t *testing.T) {
	t.Parallel()
	valid := json.RawMessage(`{"type":"object","properties":{"location":{"type":"string"}},"additionalProperties":false}`)
	broken := json.RawMessage(`{"type":`)
	args := []byte(`{"location":"NYC"}`)

	t.Run("duplicate_exact_last_wins_valid", func(t *testing.T) {
		t.Parallel()
		out, err := NewEngine().Repair(Input{
			ToolName: "run",
			ArgsJSON: args,
			Catalog: []aipapi.ToolDef{
				{Name: "run", Parameters: broken},
				{Name: "run", Parameters: valid},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if out.Kind != OutcomePass {
			t.Fatalf("kind=%v reason=%q want pass via last duplicate", out.Kind, out.ReasonCode)
		}
	})

	t.Run("duplicate_exact_last_wins_broken", func(t *testing.T) {
		t.Parallel()
		out, err := NewEngine().Repair(Input{
			ToolName: "run",
			ArgsJSON: args,
			Catalog: []aipapi.ToolDef{
				{Name: "run", Parameters: valid},
				{Name: "run", Parameters: broken},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if out.Kind != OutcomeUnrepairable || out.ReasonCode != toolcall.ReasonSchemaInvalid {
			t.Fatalf("kind=%v reason=%q want unrepairable/schema_invalid via last duplicate", out.Kind, out.ReasonCode)
		}
	})

	t.Run("exact_wins_over_normalized_ambiguity", func(t *testing.T) {
		t.Parallel()
		out, err := NewEngine().Repair(Input{
			ToolName: "get_weather",
			ArgsJSON: args,
			Catalog: []aipapi.ToolDef{
				{Name: "get_weather", Parameters: valid},
				{Name: "GetWeather", Parameters: broken},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if out.Kind != OutcomePass {
			t.Fatalf("kind=%v reason=%q want pass via exact match", out.Kind, out.ReasonCode)
		}
	})
}
