package repair_test

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/plugins/features/toolcallrepair/repair"
	"github.com/aiproxer/aiproxer/internal/plugins/features/toolcallrepair/repair/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

var orderedParseSink any

func reportInputBytes(b *testing.B, n int) {
	b.Helper()
	b.SetBytes(int64(n))
	b.ReportMetric(float64(n), "input_bytes/op")
}

func benchParseAlone(b *testing.B, name string, payload []byte, wantErr bool) {
	b.Helper()
	b.Run(name, func(b *testing.B) {
		reportInputBytes(b, len(payload))
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			v, err := repair.ExportParseOrderedJSON(payload)
			if wantErr {
				if err == nil {
					b.Fatal("expected parse error")
				}
				continue
			}
			if err != nil {
				b.Fatal(err)
			}
			orderedParseSink = v
		}
	})
}

// benchPreflightPlusParse measures the production fused walk
// (preflightParseArgsJSON), which replaced the separate preflight and
// parseOrderedJSON passes. wantErr covers payloads either pass rejected.
func benchPreflightPlusParse(b *testing.B, name string, payload []byte, wantErr bool) {
	b.Helper()
	b.Run(name, func(b *testing.B) {
		reportInputBytes(b, len(payload))
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			v, err := repair.ExportPreflightParseOrderedJSON(context.Background(), payload, repair.DefaultMaxArgsBytes)
			if wantErr {
				if err == nil {
					b.Fatal("expected fused preflight+parse error")
				}
				continue
			}
			if err != nil {
				b.Fatal(err)
			}
			orderedParseSink = v
		}
	})
}

type orderedBenchCase struct {
	name    string
	payload []byte
	wantErr bool
}

func orderedBenchCases() []orderedBenchCase {
	argsDepth := jsonshape.ToolArgumentsLimits().MaxDepth
	return []orderedBenchCase{
		{"depth1", nestedArrayJSON(1), false},
		{"depth16", nestedArrayJSON(16), false},
		{"depth32", nestedArrayJSON(32), false},
		{"depth64", nestedArrayJSON(argsDepth), false},
		{"wide_object_1024", wideObjectJSON(jsonshape.ToolArgumentsLimits().MaxObjectKeys), false},
		{"wide_array_4096", wideArrayJSON(jsonshape.ToolArgumentsLimits().MaxArrayElems), false},
		{"mixed_64KiB", mixedArgsNear64KiB(), false},
		{"duplicate_key", []byte(`{"a":1,"a":2}`), true},
		{"truncated", []byte(`{"a":1`), true},
	}
}

func BenchmarkOrderedParse(b *testing.B) {
	for _, tc := range orderedBenchCases() {
		benchParseAlone(b, tc.name, tc.payload, tc.wantErr)
	}
}

func BenchmarkOrderedPreflightPlusParse(b *testing.B) {
	for _, tc := range orderedBenchCases() {
		benchPreflightPlusParse(b, tc.name, tc.payload, tc.wantErr)
	}
}

func BenchmarkEngineRepair_parserContribution(b *testing.B) {
	schema := []byte(`{"type":"object","properties":{"items":{"type":"array"}},"additionalProperties":true}`)
	catalog := []aipapi.ToolDef{{Name: "bulk", Parameters: schema}}
	engine := repair.NewEngine()
	payload := mixedArgsNear64KiB()
	in := repair.Input{ToolName: "bulk", ArgsJSON: payload, Catalog: catalog}
	if _, err := engine.Repair(in); err != nil {
		b.Fatal(err)
	}
	reportInputBytes(b, len(payload))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, err := engine.Repair(in)
		if err != nil {
			b.Fatal(err)
		}
		benchmarkOutcome = out
	}
}

// BenchmarkEngineRepair_repairPath measures the production repair path at
// parser scale: args fail validation (missing required count), the engine
// takes the ordered walk, inserts the default, marshals, re-decodes and
// re-validates the candidate. BenchmarkEngineRepair covers the same repairs
// only on tiny args; this bench prices the ordered-materialization trade-off.
func BenchmarkEngineRepair_repairPath(b *testing.B) {
	schema := []byte(`{"type":"object","properties":{"items":{"type":"array"},"count":{"type":"integer","default":3}},"required":["count"],"additionalProperties":true}`)
	catalog := []aipapi.ToolDef{{Name: "bulk", Parameters: schema}}
	engine := repair.NewEngine()
	payload := mixedArgsNear64KiB()
	in := repair.Input{ToolName: "bulk", ArgsJSON: payload, Catalog: catalog}
	if out, err := engine.Repair(in); err != nil || out.Kind != repair.OutcomeRewrite {
		b.Fatalf("warmup: out=%+v err=%v want rewrite via default fill", out, err)
	}
	reportInputBytes(b, len(payload))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, err := engine.Repair(in)
		if err != nil {
			b.Fatal(err)
		}
		benchmarkOutcome = out
	}
}
