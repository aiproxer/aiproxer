package productsmoke

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func minimalCapacityPlan() CapacityPlan {
	return CapacityPlan{
		SchemaVersion:       CapacityPlanSchemaVersion,
		Name:                "unit",
		Frontend:            "openai-legacy",
		Model:               "capacity-model",
		MaxRequestBodyBytes: 1 << 20,
		Shapes: []CapacityShape{{
			Name:            "typical",
			BodyBytes:       256 << 10,
			HistoryMessages: 8,
			SystemBytes:     4096,
			ToolResultBytes: 4096,
			ToolCount:       4,
		}},
		Mix: []CapacityMix{{Shape: "typical", Weight: 1}},
		Output: CapacityOutput{
			Tokens:          128,
			ChunkEvents:     8,
			TTFTms:          100,
			BetweenEventsMs: 10,
		},
		Load: CapacityLoad{
			Concurrency:     []int{1, 8},
			WarmupSeconds:   1,
			DurationSeconds: 2,
			DrainSeconds:    1,
		},
	}
}

func TestCapacityPlanNormalizeValidate(t *testing.T) {
	plan := minimalCapacityPlan()
	plan.Normalize()
	if err := plan.Validate(); err != nil {
		t.Fatalf("valid plan rejected: %v", err)
	}
	if plan.Output.ChunkEvents == 0 {
		t.Fatal("chunk events default was not applied")
	}
}

func TestCapacityPlanEqualTurns(t *testing.T) {
	plan := minimalCapacityPlan()
	plan.Load.WarmupSeconds = 0
	plan.Normalize()
	if plan.Load.WarmupSeconds != 2 || plan.Load.TurnsPerWorker != 0 {
		t.Fatalf("changed timed defaults: %+v", plan.Load)
	}
	plan.Load.TurnsPerWorker = 30
	plan.Load.WarmupSeconds = 0
	plan.Normalize()
	if err := plan.Validate(); err != nil || plan.Load.WarmupSeconds != 0 {
		t.Fatalf("fixed plan rejected or timed warmup introduced: %+v, %v", plan.Load, err)
	}
	plan.Load.WarmupSeconds = 1
	if err := plan.Validate(); err == nil {
		t.Fatal("speed-dependent warmup accepted for fixed work")
	}
	plan.Load.WarmupSeconds = 0
	plan.Load.TurnsPerWorker = -1
	if err := plan.Validate(); err == nil {
		t.Fatal("negative turns accepted")
	}
}

func TestCapacityPlanRejectsOversizedShape(t *testing.T) {
	plan := minimalCapacityPlan()
	plan.Shapes[0].BodyBytes = 2 << 20
	plan.Normalize()
	if err := plan.Validate(); err == nil || !strings.Contains(err.Error(), "exceeds max_request_body_bytes") {
		t.Fatalf("oversized shape error = %v", err)
	}
}

func TestCapacityPlanRejectsUnknownMix(t *testing.T) {
	plan := minimalCapacityPlan()
	plan.Mix = []CapacityMix{{Shape: "missing", Weight: 1}}
	plan.Normalize()
	if err := plan.Validate(); err == nil || !strings.Contains(err.Error(), "unknown shape") {
		t.Fatalf("unknown mix error = %v", err)
	}
}

func TestCapacityPlanFrontendPaths(t *testing.T) {
	cases := []struct {
		frontend string
		path     string
		kind     string
		upstream string
	}{
		{"openai-legacy", "/v1/chat/completions", "custom-openai-legacy-compatible", "/v1/chat/completions"},
		{"openai-responses", "/v1/responses", "custom-openai-responses-compatible", "/v1/responses"},
		{"openresponses", "/openresponses/v1/responses", "custom-openai-responses-compatible", "/v1/responses"},
	}
	for _, tc := range cases {
		plan := minimalCapacityPlan()
		plan.Frontend = tc.frontend
		plan.Normalize()
		if err := plan.Validate(); err != nil {
			t.Fatalf("%s: %v", tc.frontend, err)
		}
		if got, _ := plan.FrontendPath(); got != tc.path {
			t.Errorf("%s frontend path = %q, want %q", tc.frontend, got, tc.path)
		}
		if got, _ := plan.BackendKind(); got != tc.kind {
			t.Errorf("%s backend kind = %q, want %q", tc.frontend, got, tc.kind)
		}
		if got, _ := plan.UpstreamPath(); got != tc.upstream {
			t.Errorf("%s upstream path = %q, want %q", tc.frontend, got, tc.upstream)
		}
	}
}

func TestCapacityPlanSessionDefaults(t *testing.T) {
	plan := minimalCapacityPlan()
	plan.Workload = CapacityWorkloadSession
	plan.Session = &CapacitySession{StartShape: "typical"}
	plan.Normalize()
	if err := plan.Validate(); err != nil {
		t.Fatalf("session plan rejected: %v", err)
	}
	if !plan.IsSession() {
		t.Fatal("session workload was not recognized")
	}
	if plan.Session.MaxBodyBytes != plan.MaxRequestBodyBytes {
		t.Fatalf("session max body = %d, want plan max %d", plan.Session.MaxBodyBytes, plan.MaxRequestBodyBytes)
	}
	if plan.Session.DeltaBytesMedian != 8192 || plan.Session.ToolResultShare != 55 {
		t.Fatalf("session defaults = %+v", plan.Session)
	}
}

func TestCapacityPlanSessionRejectsIncoherentShapes(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*CapacityPlan)
		want   string
	}{
		{"missing start shape", func(p *CapacityPlan) { p.Session.StartShape = "missing" }, "does not reference a shape"},
		{"no tools", func(p *CapacityPlan) { p.Shapes[0].ToolCount = 0 }, "at least one tool"},
		{"shares", func(p *CapacityPlan) { p.Session.AssistantShare = 0 }, "sum to 100"},
		{"cap below base", func(p *CapacityPlan) { p.Session.MaxBodyBytes = p.Shapes[0].BodyBytes }, "must exceed"},
		{"max delta does not fit", func(p *CapacityPlan) {
			p.Session.MaxBodyBytes = p.Shapes[0].BodyBytes + p.Session.DeltaBytesMax + 1000
		}, "does not fit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := minimalCapacityPlan()
			plan.Workload = CapacityWorkloadSession
			plan.Session = &CapacitySession{StartShape: "typical"}
			plan.Normalize()
			tc.mutate(&plan)
			if err := plan.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestReferenceCapacityPlans(t *testing.T) {
	root := filepath.Join("..", "..", "..", "testdata", "capacity")
	cold, err := LoadCapacityPlan(filepath.Join(root, "cold-agent-mix-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cold.Name != "cold-agent-mix-v1" || cold.IsSession() || len(cold.Shapes) != 5 {
		t.Fatalf("cold plan = name %q session=%t shapes=%d", cold.Name, cold.IsSession(), len(cold.Shapes))
	}
	weights := map[string]int{}
	for _, mix := range cold.Mix {
		weights[mix.Shape] = mix.Weight
	}
	if weights["agent-typical"] != 55 || weights["agent-max"] != 1 {
		t.Fatalf("cold mix weights = %+v", weights)
	}
	session, err := LoadCapacityPlan(filepath.Join(root, "session-agent-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if session.Name != "session-agent-v1" || !session.IsSession() || session.Session.StartShape != "agent-typical" {
		t.Fatalf("session plan = %+v", session)
	}
	if session.Session.DeltaBytesMedian < 4096 || session.Session.DeltaBytesMedian > 12288 {
		t.Fatalf("session delta median = %d, want 4-12 KiB", session.Session.DeltaBytesMedian)
	}

	responses, err := LoadCapacityPlan(filepath.Join(root, "session-responses-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if responses.Name != "session-responses-v1" || responses.Frontend != "openai-responses" || !responses.IsSession() {
		t.Fatalf("responses plan = name=%q frontend=%q session=%t", responses.Name, responses.Frontend, responses.IsSession())
	}
	// The Responses plan is a declared mirror: every comparison dimension
	// must match the Legacy session plan except name and frontend.
	legacyMirror, responsesMirror := *session, *responses
	legacyMirror.Name, responsesMirror.Name = "", ""
	legacyMirror.Frontend, responsesMirror.Frontend = "", ""
	legacyMirror.Notes, responsesMirror.Notes = nil, nil
	if !reflect.DeepEqual(legacyMirror, responsesMirror) {
		t.Fatalf("responses plan diverges from legacy session mirror:\nlegacy=%+v\nresponses=%+v", legacyMirror, responsesMirror)
	}
}

func TestCapacityPlanExpandedMix(t *testing.T) {
	plan := minimalCapacityPlan()
	plan.Shapes = append(plan.Shapes, CapacityShape{Name: "large", BodyBytes: 512 << 10})
	plan.Mix = []CapacityMix{{Shape: "typical", Weight: 2}, {Shape: "large", Weight: 1}}
	plan.Normalize()
	if err := plan.Validate(); err != nil {
		t.Fatal(err)
	}
	got := plan.ExpandedMix()
	counts := map[string]int{}
	for _, name := range got {
		counts[name]++
	}
	if len(got) != 3 || counts["typical"] != 2 || counts["large"] != 1 {
		t.Fatalf("expanded mix = %v, want two typical and one large", got)
	}
}

func TestReferencePacedPlans(t *testing.T) {
	root := filepath.Join("..", "..", "..", "testdata", "capacity")
	cases := []struct {
		file        string
		name        string
		intervalMs  int
		chunkEvents int
		maxStream   int
		derivedSecs int64
	}{
		{"hold-1hz-v1.json", "hold-1hz-v1", 1000, 600, 10000, 600},
		{"delta-50hz-v1.json", "delta-50hz-v1", 20, 1500, 1000, 30},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			plan, err := LoadCapacityPlan(filepath.Join(root, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if plan.Name != tc.name || !plan.IsPaced() || plan.IsSession() {
				t.Fatalf("plan = name=%q paced=%t session=%t", plan.Name, plan.IsPaced(), plan.IsSession())
			}
			if int(plan.PacedInterval()/time.Millisecond) != tc.intervalMs || plan.PacedDeltaTextBytes() != 40 {
				t.Fatalf("interval=%s delta=%d, want %dms/40", plan.PacedInterval(), plan.PacedDeltaTextBytes(), tc.intervalMs)
			}
			if plan.Output.ChunkEvents != tc.chunkEvents {
				t.Fatalf("chunk_events=%d, want %d", plan.Output.ChunkEvents, tc.chunkEvents)
			}
			maxConcurrency := 0
			for _, c := range plan.Load.Concurrency {
				maxConcurrency = max(maxConcurrency, c)
			}
			if maxConcurrency != tc.maxStream {
				t.Fatalf("max tier=%d, want %d (#2555 tier)", maxConcurrency, tc.maxStream)
			}
			if got := plan.PacedStreamDuration().Seconds(); got < float64(tc.derivedSecs) || got > float64(tc.derivedSecs)+2 {
				t.Fatalf("derived stream duration=%s, want ~%ds", plan.PacedStreamDuration(), tc.derivedSecs)
			}
			if plan.Load.WarmupSeconds != 0 || plan.Load.TurnsPerWorker != 0 {
				t.Fatalf("paced load = %+v, want zero warmup/fixed work", plan.Load)
			}
		})
	}
}
