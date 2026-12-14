// Package capacity holds the opt-in capacity experiment's plan schema, prefix-
// reuse config parsing, and report artifact types. It deliberately carries no
// build tag and imports only the standard library (plus yaml for config
// parsing), so tooling can validate a plan or read a report without compiling
// the productsmoke-tagged journeys that drive the proxy.
package capacity

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"
)

// CapacityPlanSchemaVersion is the only accepted run-plan schema.
const CapacityPlanSchemaVersion = 1

// Capacity workload modes. Cold sends independent bodies; session grows one
// history per concurrent session and resets it at a bounded size.
const (
	CapacityWorkloadCold    = "cold"
	CapacityWorkloadSession = "session"
)

// Capacity scenarios. Empty and closed-loop keep the shipped closed-loop
// finite-request behaviour. Paced holds every stream live at once: the
// upstream emits ChunkEvents sequenced delta events per stream at
// EventIntervalMs spacing, then the terminal events. HOLD is paced at
// 1000ms and DELTA at 20ms; they differ only in plan parameters.
const (
	CapacityScenarioClosedLoop = "closed-loop"
	CapacityScenarioPaced      = "paced"
)

// CapacityPlan describes one bounded end-to-end capacity run. It is test input,
// not product configuration. A plan is selected with AIP_CAPACITY_PLAN.
type CapacityPlan struct {
	SchemaVersion int `json:"schema_version"`
	// Name identifies the plan in the artifact directory.
	Name string `json:"name"`
	// Frontend is the proxy frontend under test: openai-legacy,
	// openai-responses, or openresponses.
	Frontend string `json:"frontend"`
	// Model is the canonical model id routed to the fake upstream.
	Model string `json:"model"`
	// MaxRequestBodyBytes is written to server.max_request_body_bytes and must
	// cover every shape.
	MaxRequestBodyBytes int64 `json:"max_request_body_bytes"`
	// Workload selects independent cold bodies or growing session histories.
	// Empty defaults to cold unless Session is present.
	Workload string `json:"workload,omitempty"`
	// Session configures growing multi-turn sessions for the session workload.
	Session *CapacitySession `json:"session,omitempty"`
	// Shapes are the synthetic request bodies generated from sampled workload
	// percentiles. They contain no captured content.
	Shapes []CapacityShape `json:"shapes"`
	// Mix assigns relative selection weights to shapes.
	Mix []CapacityMix `json:"mix"`
	// Output shapes the scripted upstream stream.
	Output CapacityOutput `json:"output"`
	// Scenario selects closed-loop finite requests (empty/closed-loop) or
	// paced concurrent live streams held for their whole event sequence.
	// Load selects closed-loop concurrency tiers and their timing. In paced
	// mode Load.Concurrency is simultaneously live streams; a stream's
	// actual held lifetime is the derived duration (TTFT plus one interval
	// per chunk event), and DurationSeconds only widens the phase timeout.
	Scenario string `json:"scenario,omitempty"`
	// Paced configures held-stream cadence for scenario paced. It is
	// incompatible with the session workload and with turns_per_worker.
	Paced *CapacityPaced `json:"paced,omitempty"`
	Load  CapacityLoad   `json:"load"`
	// Notes carries provenance such as the sampler source and sample count.
	Notes []string `json:"notes,omitempty"`
}

// CapacityShape is one request-body class. BodyBytes is the target size before
// JSON framing; the generated body reports its actual size in the results.
type CapacityShape struct {
	Name            string `json:"name"`
	BodyBytes       int64  `json:"body_bytes"`
	HistoryMessages int    `json:"history_messages"`
	SystemBytes     int64  `json:"system_bytes"`
	ToolResultBytes int64  `json:"tool_result_bytes"`
	ToolCount       int    `json:"tool_count"`
}

// CapacityMix weights one shape inside a closed-loop tier.
type CapacityMix struct {
	Shape  string `json:"shape"`
	Weight int    `json:"weight"`
}

// CapacitySession drives one growing history per concurrent worker. Delta
// bytes are content bytes before JSON framing; the measured request bytes are
// always the actual marshaled body. Shares split each sampled delta across the
// assistant text, tool-call arguments, tool result, and user text, and must sum
// to 100. Delta sampling is deterministic per session id and turn, so proxy and
// direct-control runs issue the same sequence.
type CapacitySession struct {
	StartShape       string `json:"start_shape"`
	MaxBodyBytes     int64  `json:"max_body_bytes"`
	DeltaBytesMin    int64  `json:"delta_bytes_min"`
	DeltaBytesMedian int64  `json:"delta_bytes_median"`
	DeltaBytesMax    int64  `json:"delta_bytes_max"`
	AssistantShare   int    `json:"assistant_share"`
	ToolCallShare    int    `json:"tool_call_share"`
	ToolResultShare  int    `json:"tool_result_share"`
	UserShare        int    `json:"user_share"`
}

// CapacityPaced configures concurrent live streams. EventIntervalMs is the
// scripted spacing between delta events on one stream (1000 for 1 Hz HOLD,
// 20 for 50 Hz DELTA). DeltaTextBytes is the exact text length of every
// sequenced delta event; the upstream embeds the zero-based sequence
// number and a fixed-width sender timestamp in the text (replacing
// padding bytes, so the size is unchanged) so the client can verify
// order and content and measure emission-to-observation latency
// incrementally without retaining the stream. The minimum is 32 bytes:
// the 29-byte sequence/timestamp prefix plus padding.
type CapacityPaced struct {
	EventIntervalMs int `json:"event_interval_ms"`
	DeltaTextBytes  int `json:"delta_text_bytes"`
}

// CapacityOutput is the scripted upstream answer. TTFTms and BetweenEventsMs
// model provider latency; the report subtracts them from client observations.
type CapacityOutput struct {
	Tokens          int `json:"tokens"`
	ChunkEvents     int `json:"chunk_events"`
	TTFTms          int `json:"ttft_ms"`
	BetweenEventsMs int `json:"between_events_ms"`
}

// CapacityLoad selects one or more closed-loop concurrency tiers.
type CapacityLoad struct {
	Concurrency           []int `json:"concurrency"`
	WarmupSeconds         int   `json:"warmup_seconds"`
	DurationSeconds       int   `json:"duration_seconds"`
	DrainSeconds          int   `json:"drain_seconds"`
	RequestTimeoutSeconds int   `json:"request_timeout_seconds"`
	// TurnsPerWorker opts into fixed work instead of timed issuance. In this
	// mode DurationSeconds is the issuance deadline and warmup must be zero.
	TurnsPerWorker int `json:"turns_per_worker,omitempty"`
}

// LoadCapacityPlan reads, normalizes, and validates one JSON run plan.
func LoadCapacityPlan(path string) (*CapacityPlan, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read capacity plan %q: %w", path, err)
	}
	var plan CapacityPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, fmt.Errorf("decode capacity plan %q: %w", path, err)
	}
	plan.Normalize()
	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("validate capacity plan %q: %w", path, err)
	}
	return &plan, nil
}

// Normalize fills documented defaults without changing an explicit value.
func (p *CapacityPlan) Normalize() {
	if p.SchemaVersion == 0 {
		p.SchemaVersion = CapacityPlanSchemaVersion
	}
	p.Frontend = strings.ToLower(strings.TrimSpace(p.Frontend))
	if p.Frontend == "" {
		p.Frontend = "openai-legacy"
	}
	if strings.TrimSpace(p.Name) == "" {
		p.Name = "capacity"
	}
	if strings.TrimSpace(p.Model) == "" {
		p.Model = "bench-model"
	}
	if p.MaxRequestBodyBytes <= 0 {
		p.MaxRequestBodyBytes = 32 << 20
	}
	p.Workload = strings.ToLower(strings.TrimSpace(p.Workload))
	if p.Workload == "" {
		p.Workload = CapacityWorkloadCold
		if p.Session != nil {
			p.Workload = CapacityWorkloadSession
		}
	}
	p.Scenario = strings.ToLower(strings.TrimSpace(p.Scenario))
	if p.IsPaced() && p.Paced == nil {
		p.Paced = &CapacityPaced{}
	}
	if p.Session != nil {
		s := p.Session
		if strings.TrimSpace(s.StartShape) == "" && len(p.Shapes) > 0 {
			s.StartShape = p.Shapes[0].Name
		}
		if s.MaxBodyBytes <= 0 {
			s.MaxBodyBytes = p.MaxRequestBodyBytes
		}
		if s.DeltaBytesMin <= 0 {
			s.DeltaBytesMin = 4096
		}
		if s.DeltaBytesMedian <= 0 {
			s.DeltaBytesMedian = 8192
		}
		if s.DeltaBytesMax <= 0 {
			s.DeltaBytesMax = 12288
		}
		if s.AssistantShare == 0 && s.ToolCallShare == 0 && s.ToolResultShare == 0 && s.UserShare == 0 {
			s.AssistantShare = 20
			s.ToolCallShare = 5
			s.ToolResultShare = 55
			s.UserShare = 20
		}
	}
	if len(p.Load.Concurrency) == 0 {
		p.Load.Concurrency = []int{1, 8, 32}
	}
	slices.Sort(p.Load.Concurrency)
	p.Load.Concurrency = slices.Compact(p.Load.Concurrency)
	if p.Load.WarmupSeconds < 0 {
		p.Load.WarmupSeconds = 0
	}
	if p.Load.WarmupSeconds == 0 && p.Load.TurnsPerWorker == 0 && !p.IsPaced() {
		p.Load.WarmupSeconds = 2
	}
	if p.Load.DurationSeconds <= 0 {
		p.Load.DurationSeconds = 10
	}
	if p.Load.DrainSeconds <= 0 {
		p.Load.DrainSeconds = 5
	}
	if p.Output.Tokens <= 0 {
		p.Output.Tokens = 512
	}
	if p.Output.ChunkEvents <= 0 {
		p.Output.ChunkEvents = max(4, p.Output.Tokens/8)
	}
	if p.Output.TTFTms <= 0 {
		p.Output.TTFTms = 300
	}
	if p.Output.BetweenEventsMs <= 0 {
		p.Output.BetweenEventsMs = 20
	}
	if p.Paced != nil {
		if p.Paced.EventIntervalMs == 0 {
			p.Paced.EventIntervalMs = p.Output.BetweenEventsMs
		}
		if p.Paced.DeltaTextBytes == 0 {
			p.Paced.DeltaTextBytes = 40
		}
	}
	for i := range p.Shapes {
		if p.Shapes[i].SystemBytes <= 0 {
			p.Shapes[i].SystemBytes = 4096
		}
		if p.Shapes[i].ToolCount <= 0 {
			p.Shapes[i].ToolCount = 8
		}
	}
	if len(p.Mix) == 0 {
		for _, shape := range p.Shapes {
			p.Mix = append(p.Mix, CapacityMix{Shape: shape.Name, Weight: 1})
		}
	}
}

// Validate rejects plans that cannot produce a meaningful measurement.
func (p *CapacityPlan) Validate() error {
	if p.SchemaVersion != CapacityPlanSchemaVersion {
		return fmt.Errorf("schema_version %d, want %d", p.SchemaVersion, CapacityPlanSchemaVersion)
	}
	if _, err := p.FrontendPath(); err != nil {
		return err
	}
	if p.Scenario != "" && p.Scenario != CapacityScenarioClosedLoop && p.Scenario != CapacityScenarioPaced {
		return fmt.Errorf("scenario %q must be %q or %q", p.Scenario, CapacityScenarioClosedLoop, CapacityScenarioPaced)
	}
	if p.Paced != nil && !p.IsPaced() {
		return fmt.Errorf("paced configuration requires scenario %q", CapacityScenarioPaced)
	}
	if err := p.validatePaced(); err != nil {
		return err
	}
	if p.MaxRequestBodyBytes < 1<<10 {
		return fmt.Errorf("max_request_body_bytes %d is too small", p.MaxRequestBodyBytes)
	}
	if p.Workload != CapacityWorkloadCold && p.Workload != CapacityWorkloadSession {
		return fmt.Errorf("workload %q must be %q or %q", p.Workload, CapacityWorkloadCold, CapacityWorkloadSession)
	}
	if len(p.Shapes) == 0 {
		return fmt.Errorf("shapes are required")
	}
	seen := make(map[string]bool, len(p.Shapes))
	for i, shape := range p.Shapes {
		name := strings.TrimSpace(shape.Name)
		if name == "" {
			return fmt.Errorf("shapes[%d].name is required", i)
		}
		if seen[name] {
			return fmt.Errorf("duplicate shape %q", name)
		}
		seen[name] = true
		if shape.BodyBytes <= 0 {
			return fmt.Errorf("shape %q body_bytes must be positive", name)
		}
		if shape.BodyBytes > p.MaxRequestBodyBytes {
			return fmt.Errorf("shape %q body_bytes %d exceeds max_request_body_bytes %d", name, shape.BodyBytes, p.MaxRequestBodyBytes)
		}
		if shape.HistoryMessages < 0 || shape.SystemBytes < 0 || shape.ToolResultBytes < 0 || shape.ToolCount < 0 {
			return fmt.Errorf("shape %q has a negative dimension", name)
		}
		if shape.SystemBytes+shape.ToolResultBytes > shape.BodyBytes {
			return fmt.Errorf("shape %q system and tool bytes exceed body_bytes", name)
		}
	}
	totalWeight := 0
	for i, mix := range p.Mix {
		if !seen[mix.Shape] {
			return fmt.Errorf("mix[%d] references unknown shape %q", i, mix.Shape)
		}
		if mix.Weight <= 0 {
			return fmt.Errorf("mix[%d] weight must be positive", i)
		}
		totalWeight += mix.Weight
	}
	if totalWeight == 0 {
		return fmt.Errorf("mix is empty")
	}
	if p.Workload == CapacityWorkloadSession {
		if err := p.validateSession(); err != nil {
			return err
		}
	} else if p.Session != nil {
		return fmt.Errorf("session configuration requires workload %q", CapacityWorkloadSession)
	}
	if totalWeight > 100000 {
		return fmt.Errorf("mix total weight %d is too large", totalWeight)
	}
	if p.Output.Tokens <= 0 || p.Output.ChunkEvents <= 0 {
		return fmt.Errorf("output tokens and chunk_events must be positive")
	}
	if p.Output.TTFTms < 0 || p.Output.BetweenEventsMs < 0 {
		return fmt.Errorf("output delays cannot be negative")
	}
	if len(p.Load.Concurrency) == 0 {
		return fmt.Errorf("load.concurrency is required")
	}
	for _, c := range p.Load.Concurrency {
		if c < 1 || c > 10000 {
			return fmt.Errorf("load.concurrency %d outside 1..10000", c)
		}
		if p.Load.TurnsPerWorker > math.MaxInt/c {
			return fmt.Errorf("load.turns_per_worker is too large for concurrency %d", c)
		}
	}
	if p.Load.WarmupSeconds < 0 || p.Load.DurationSeconds < 1 || p.Load.DrainSeconds < 0 {
		return fmt.Errorf("load durations are invalid")
	}
	if p.Load.RequestTimeoutSeconds < 0 {
		return fmt.Errorf("request_timeout_seconds cannot be negative")
	}
	if p.Load.TurnsPerWorker < 0 {
		return fmt.Errorf("load.turns_per_worker cannot be negative")
	}
	if p.Load.TurnsPerWorker > 0 {
		if p.Load.WarmupSeconds != 0 {
			return fmt.Errorf("load.warmup_seconds must be zero for fixed work")
		}
		const maxSeconds = math.MaxInt64 / int64(time.Second)
		if int64(p.Load.DurationSeconds) > maxSeconds-int64(p.Load.DrainSeconds) || int64(p.Load.RequestTimeoutSeconds) > maxSeconds {
			return fmt.Errorf("fixed-work timeout exceeds supported duration")
		}
	}
	return nil
}

func (p *CapacityPlan) validateSession() error {
	s := p.Session
	if s == nil {
		return fmt.Errorf("workload %q requires a session block", CapacityWorkloadSession)
	}
	shape, ok := p.SessionStartShape()
	if !ok {
		return fmt.Errorf("session.start_shape %q does not reference a shape", s.StartShape)
	}
	if shape.ToolCount < 1 {
		return fmt.Errorf("session start shape %q needs at least one tool for a coherent tool call/result", shape.Name)
	}
	if s.MaxBodyBytes > p.MaxRequestBodyBytes {
		return fmt.Errorf("session.max_body_bytes %d exceeds max_request_body_bytes %d", s.MaxBodyBytes, p.MaxRequestBodyBytes)
	}
	if s.MaxBodyBytes <= shape.BodyBytes {
		return fmt.Errorf("session.max_body_bytes %d must exceed start shape %q body_bytes %d", s.MaxBodyBytes, shape.Name, shape.BodyBytes)
	}
	if s.DeltaBytesMin <= 0 || s.DeltaBytesMedian < s.DeltaBytesMin || s.DeltaBytesMax < s.DeltaBytesMedian {
		return fmt.Errorf("session delta bytes must satisfy 0 < min <= median <= max")
	}
	// Leave room for JSON framing around the largest sampled delta; otherwise a
	// reset could never produce a body below the cap.
	if shape.BodyBytes+s.DeltaBytesMax+1024 > s.MaxBodyBytes {
		return fmt.Errorf("session.max_body_bytes %d does not fit start body %d plus delta_bytes_max %d and framing", s.MaxBodyBytes, shape.BodyBytes, s.DeltaBytesMax)
	}
	totalShare := s.AssistantShare + s.ToolCallShare + s.ToolResultShare + s.UserShare
	if s.AssistantShare <= 0 || s.ToolCallShare <= 0 || s.ToolResultShare <= 0 || s.UserShare <= 0 || totalShare != 100 {
		return fmt.Errorf("session delta shares must each be positive and sum to 100, got %d", totalShare)
	}
	return nil
}

// IsSession reports whether the plan grows session histories.
func (p *CapacityPlan) IsSession() bool { return p.Workload == CapacityWorkloadSession }

// IsPaced reports whether the plan holds concurrent live streams.
func (p *CapacityPlan) IsPaced() bool { return p.Scenario == CapacityScenarioPaced }

// PacedInterval returns the scripted per-stream event spacing. In paced
// mode the paced block is authoritative; BetweenEventsMs is only its
// normalization default.
func (p *CapacityPlan) PacedInterval() time.Duration {
	if p.Paced != nil && p.Paced.EventIntervalMs > 0 {
		return time.Duration(p.Paced.EventIntervalMs) * time.Millisecond
	}
	return time.Duration(p.Output.BetweenEventsMs) * time.Millisecond
}

// PacedDeltaTextBytes returns the exact sequenced delta text length.
func (p *CapacityPlan) PacedDeltaTextBytes() int {
	if p.Paced != nil && p.Paced.DeltaTextBytes > 0 {
		return p.Paced.DeltaTextBytes
	}
	return 40
}

// PacedStreamDuration is the scripted lifetime of one held stream:
// TTFT plus one interval after every chunk event, matching the upstream
// emit-then-wait cadence.
func (p *CapacityPlan) PacedStreamDuration() time.Duration {
	return time.Duration(p.Output.TTFTms)*time.Millisecond + time.Duration(p.Output.ChunkEvents)*p.PacedInterval()
}

func (p *CapacityPlan) validatePaced() error {
	if !p.IsPaced() {
		return nil
	}
	if p.Paced == nil {
		return fmt.Errorf("scenario %q requires a paced block", CapacityScenarioPaced)
	}
	if p.Paced.EventIntervalMs < 1 || p.Paced.EventIntervalMs > 60000 {
		return fmt.Errorf("paced.event_interval_ms %d outside 1..60000", p.Paced.EventIntervalMs)
	}
	if p.Paced.DeltaTextBytes < 32 || p.Paced.DeltaTextBytes > 8192 {
		return fmt.Errorf("paced.delta_text_bytes %d outside 32..8192", p.Paced.DeltaTextBytes)
	}
	if p.Workload == CapacityWorkloadSession || p.Session != nil {
		return fmt.Errorf("paced scenario requires the cold workload")
	}
	if p.Load.TurnsPerWorker > 0 {
		return fmt.Errorf("paced scenario does not support turns_per_worker")
	}
	if p.Load.WarmupSeconds != 0 {
		return fmt.Errorf("paced scenario requires warmup_seconds zero; held streams have no closed-loop warmup")
	}
	if p.Output.ChunkEvents < 1 || p.Output.ChunkEvents > 100000 {
		return fmt.Errorf("paced chunk_events %d outside 1..100000", p.Output.ChunkEvents)
	}
	return nil
}

// SessionStartShape returns the base shape each session starts from.
func (p *CapacityPlan) SessionStartShape() (CapacityShape, bool) {
	if p.Session == nil {
		return CapacityShape{}, false
	}
	for _, shape := range p.Shapes {
		if shape.Name == p.Session.StartShape {
			return shape, true
		}
	}
	return CapacityShape{}, false
}

// FrontendPath returns the proxy HTTP path the capacity client calls.
func (p *CapacityPlan) FrontendPath() (string, error) {
	switch p.Frontend {
	case "openai-legacy":
		return "/v1/chat/completions", nil
	case "openai-responses":
		return "/v1/responses", nil
	case "openresponses":
		return "/openresponses/v1/responses", nil
	default:
		return "", fmt.Errorf("unsupported frontend %q (want openai-legacy, openai-responses, or openresponses)", p.Frontend)
	}
}

// BackendKind returns the standard distribution backend kind paired with the
// frontend. Every supported pair uses the canonical OpenAI-compatible wire.
func (p *CapacityPlan) BackendKind() (string, error) {
	switch p.Frontend {
	case "openai-legacy":
		return "custom-openai-legacy-compatible", nil
	case "openai-responses", "openresponses":
		return "custom-openai-responses-compatible", nil
	default:
		return "", fmt.Errorf("unsupported frontend %q", p.Frontend)
	}
}

// UpstreamPath returns the fake upstream path the proxy's backend adapter calls.
func (p *CapacityPlan) UpstreamPath() (string, error) {
	switch p.Frontend {
	case "openai-legacy":
		return "/v1/chat/completions", nil
	case "openai-responses", "openresponses":
		return "/v1/responses", nil
	default:
		return "", fmt.Errorf("unsupported frontend %q", p.Frontend)
	}
}

// ExpandedMix returns shape names repeated by weight. The capacity client
// advances a single atomic cursor through this slice.
func (p *CapacityPlan) ExpandedMix() []string {
	total := 0
	for _, mix := range p.Mix {
		total += mix.Weight
	}
	out := make([]string, 0, total)
	for _, mix := range p.Mix {
		for range mix.Weight {
			out = append(out, mix.Shape)
		}
	}
	// Spread weighted blocks so a short tier does not consume only the first
	// shape in the deterministic mix order.
	for i := range out {
		j := (i*37 + 11) % len(out)
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// MinimalCapacityPlan returns the smallest valid plan used by unit tests and
// the tagged capacity journeys.
func MinimalCapacityPlan() CapacityPlan {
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
