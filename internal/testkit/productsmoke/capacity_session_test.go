//go:build productsmoke

package productsmoke

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/capacity"
)

func sessionTestPlan(frontend string) *capacity.CapacityPlan {
	plan := &capacity.CapacityPlan{
		SchemaVersion:       capacity.CapacityPlanSchemaVersion,
		Name:                "session-unit",
		Workload:            capacity.CapacityWorkloadSession,
		Frontend:            frontend,
		Model:               "capacity-model",
		MaxRequestBodyBytes: 64 << 10,
		Shapes: []capacity.CapacityShape{{
			Name:            "base",
			BodyBytes:       4096,
			HistoryMessages: 4,
			SystemBytes:     512,
			ToolResultBytes: 0,
			ToolCount:       2,
		}},
		Mix: []capacity.CapacityMix{{Shape: "base", Weight: 1}},
		Session: &capacity.CapacitySession{
			StartShape:       "base",
			MaxBodyBytes:     8192,
			DeltaBytesMin:    512,
			DeltaBytesMedian: 1024,
			DeltaBytesMax:    2048,
			AssistantShare:   20,
			ToolCallShare:    5,
			ToolResultShare:  55,
			UserShare:        20,
		},
		Output: capacity.CapacityOutput{Tokens: 64, ChunkEvents: 4, TTFTms: 10, BetweenEventsMs: 1},
		Load:   capacity.CapacityLoad{Concurrency: []int{1}, WarmupSeconds: 1, DurationSeconds: 1, DrainSeconds: 1},
	}
	plan.Normalize()
	return plan
}

func TestReferencePlanBodies(t *testing.T) {
	root := filepath.Join("..", "..", "..", "testdata", "capacity")
	for _, name := range []string{"cold-agent-mix-v1.json", "session-agent-v1.json"} {
		t.Run(name, func(t *testing.T) {
			plan, err := capacity.LoadCapacityPlan(filepath.Join(root, name))
			if err != nil {
				t.Fatal(err)
			}
			for _, shape := range plan.Shapes {
				raw, err := buildCapacityBody(plan, shape)
				if err != nil {
					t.Fatalf("shape %s: %v", shape.Name, err)
				}
				if int64(len(raw)) > plan.MaxRequestBodyBytes {
					t.Fatalf("shape %s body %d exceeds plan max %d", shape.Name, len(raw), plan.MaxRequestBodyBytes)
				}
				if ratio := float64(len(raw)) / float64(shape.BodyBytes); ratio < 0.80 || ratio > 1.20 {
					t.Fatalf("shape %s body %.2fx target", shape.Name, ratio)
				}
			}
			shape, ok := plan.SessionStartShape()
			if !ok {
				return
			}
			session := newCapacitySession(plan, shape, 0, 0)
			for turn := range 4 {
				raw, meta, err := session.next()
				if err != nil {
					t.Fatalf("turn %d: %v", turn, err)
				}
				if int64(len(raw)) > plan.Session.MaxBodyBytes {
					t.Fatalf("turn %d body %d exceeds session cap", turn, len(raw))
				}
				if meta.SessionID == "" {
					t.Fatalf("turn %d has no session id", turn)
				}
			}
		})
	}
}

func TestCapacitySessionDeltaDeterministic(t *testing.T) {
	t.Parallel()
	first := capacitySessionDeltaBytes("capacity-worker-00-g000", 7, 4096, 8192, 12288)
	second := capacitySessionDeltaBytes("capacity-worker-00-g000", 7, 4096, 8192, 12288)
	if first != second {
		t.Fatalf("delta sampling is not deterministic: %d vs %d", first, second)
	}
	var values []int64
	for turn := range 4000 {
		value := capacitySessionDeltaBytes("capacity-worker-01-g000", turn, 4096, 8192, 12288)
		if value < 4096 || value > 12288 {
			t.Fatalf("turn %d delta %d outside 4096..12288", turn, value)
		}
		values = append(values, value)
	}
	slices.Sort(values)
	if p50 := values[len(values)/2]; p50 < 7000 || p50 > 9400 {
		t.Fatalf("delta p50 = %d, want near the 8192 median", p50)
	}
}

func TestCapacitySessionGrowsResetsAndKeepsCoherentCalls(t *testing.T) {
	for _, frontend := range []string{"openai-legacy", "openai-responses"} {
		t.Run(frontend, func(t *testing.T) {
			plan := sessionTestPlan(frontend)
			session := newCapacitySession(plan, plan.Shapes[0], 0, 0)
			var previous []byte
			var previousSession string
			sawGrowth := false
			sawReset := false
			for turn := range 30 {
				body, meta, err := session.next()
				if err != nil {
					t.Fatal(err)
				}
				if int64(len(body)) > plan.Session.MaxBodyBytes {
					t.Fatalf("turn %d body %d exceeds cap %d", turn, len(body), plan.Session.MaxBodyBytes)
				}
				if !json.Valid(body) {
					t.Fatalf("turn %d body is not valid JSON", turn)
				}
				if turn == 0 {
					if meta.Turn != 0 || meta.CommonPrefixBytes != 0 || meta.Reset {
						t.Fatalf("first turn meta = %+v", meta)
					}
				}
				if previous != nil && meta.SessionID == previousSession {
					want := capacityCommonPrefix(previous, body)
					if meta.CommonPrefixBytes != want {
						t.Fatalf("turn %d prefix = %d, want exact common prefix %d", turn, meta.CommonPrefixBytes, want)
					}
					if meta.CommonPrefixBytes > 0 {
						sawGrowth = true
					}
				}
				if meta.Reset {
					sawReset = true
					if meta.SessionID == previousSession {
						t.Fatalf("reset kept session id %q", meta.SessionID)
					}
				}
				assertCapacityCoherentToolCycle(t, frontend, body)
				previous = body
				previousSession = meta.SessionID
			}
			if !sawGrowth || !sawReset {
				t.Fatalf("growth=%t reset=%t; expected both within 30 turns", sawGrowth, sawReset)
			}
		})
	}
}

func TestCapacityColdPickReplaysPerWorkerSequence(t *testing.T) {
	t.Parallel()
	mix := []string{"a", "b", "c", "d"}
	first := &capacityClient{mix: mix}
	second := &capacityClient{mix: mix}
	for worker := range 4 {
		for seq := range 20 {
			if got, want := first.pick(worker, seq), second.pick(worker, seq); got != want {
				t.Fatalf("worker %d seq %d = %q vs %q", worker, seq, got, want)
			}
		}
	}
}

func TestCapacitySessionControlReplay(t *testing.T) {
	plan := sessionTestPlan("openai-legacy")
	proxy := newCapacitySession(plan, plan.Shapes[0], 3, 1)
	control := newCapacitySession(plan, plan.Shapes[0], 3, 1)
	for turn := range 12 {
		proxyBody, proxyMeta, err := proxy.next()
		if err != nil {
			t.Fatal(err)
		}
		controlBody, controlMeta, err := control.next()
		if err != nil {
			t.Fatal(err)
		}
		if string(proxyBody) != string(controlBody) {
			t.Fatalf("turn %d body differs between proxy and control replay", turn)
		}
		if proxyMeta != controlMeta {
			t.Fatalf("turn %d meta differs: %+v vs %+v", turn, proxyMeta, controlMeta)
		}
	}
}

func TestBuildCapacitySessionBaseMatchesShape(t *testing.T) {
	for _, frontend := range []string{"openai-legacy", "openai-responses", "openresponses"} {
		t.Run(frontend, func(t *testing.T) {
			plan := sessionTestPlan(frontend)
			raw, _, items, _, err := buildCapacitySessionBase(plan, plan.Shapes[0])
			if err != nil {
				t.Fatal(err)
			}
			if ratio := float64(len(raw)) / float64(plan.Shapes[0].BodyBytes); ratio < 0.95 || ratio > 1.05 {
				t.Fatalf("base body = %d (%.2fx), want near %d", len(raw), ratio, plan.Shapes[0].BodyBytes)
			}
			if len(items) == 0 {
				t.Fatal("session base has no appendable items")
			}
			if !json.Valid(raw) {
				t.Fatal("session base is not valid JSON")
			}
		})
	}
}

func TestCapacityCommonPrefix(t *testing.T) {
	t.Parallel()
	if got := capacityCommonPrefix([]byte("abcdef"), []byte("abcxyz")); got != 3 {
		t.Fatalf("prefix = %d, want 3", got)
	}
	if got := capacityCommonPrefix([]byte("short"), []byte("short-long")); got != 5 {
		t.Fatalf("prefix = %d, want 5", got)
	}
	if got := capacityCommonPrefix(nil, []byte("x")); got != 0 {
		t.Fatalf("prefix = %d, want 0", got)
	}
}

func assertCapacityCoherentToolCycle(t *testing.T, frontend string, body []byte) {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if frontend == "openai-legacy" {
		messages, _ := decoded["messages"].([]any)
		if len(messages) == 0 {
			t.Fatal("chat body has no messages")
		}
		last, _ := messages[len(messages)-1].(map[string]any)
		if last["role"] != "user" {
			t.Fatalf("last chat message role = %v, want user", last["role"])
		}
		for i, raw := range messages {
			message, _ := raw.(map[string]any)
			calls, _ := message["tool_calls"].([]any)
			for _, rawCall := range calls {
				call, _ := rawCall.(map[string]any)
				id, _ := call["id"].(string)
				if id == "" {
					t.Fatal("tool call has no id")
				}
				if i+1 >= len(messages) {
					t.Fatalf("tool call %q has no following result", id)
				}
				result, _ := messages[i+1].(map[string]any)
				if result["role"] != "tool" || result["tool_call_id"] != id {
					t.Fatalf("tool call %q result = %+v", id, result)
				}
			}
		}
		return
	}
	input, _ := decoded["input"].([]any)
	if len(input) == 0 {
		t.Fatal("responses body has no input")
	}
	last, _ := input[len(input)-1].(map[string]any)
	if last["role"] != "user" {
		t.Fatalf("last responses item role = %v, want user", last["role"])
	}
	for i, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] != "function_call" {
			continue
		}
		id, _ := item["call_id"].(string)
		if id == "" {
			t.Fatal("function_call has no call_id")
		}
		if i+1 >= len(input) {
			t.Fatalf("function_call %q has no output", id)
		}
		output, _ := input[i+1].(map[string]any)
		if output["type"] != "function_call_output" || output["call_id"] != id {
			t.Fatalf("function_call %q output = %+v", id, output)
		}
	}
}
