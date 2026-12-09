package productsmoke

import "time"

// The capacity artifact types live outside the productsmoke-tagged tests so the
// comparison tool can read summary.json with the same schema the experiment
// writes. They are measurement evidence, not product configuration.

// CapacityPercentiles is a latency distribution in milliseconds.
type CapacityPercentiles struct {
	Count int     `json:"count"`
	P50   float64 `json:"p50_ms"`
	P75   float64 `json:"p75_ms"`
	P90   float64 `json:"p90_ms"`
	P95   float64 `json:"p95_ms"`
	P99   float64 `json:"p99_ms"`
	Max   float64 `json:"max_ms"`
}

// CapacityWorkloadDimensions identifies a synthetic request by its measured dimensions.
type CapacityWorkloadDimensions struct {
	Shape        string `json:"shape"`
	RequestBytes int64  `json:"request_bytes"`
	Turn         int    `json:"turn"`
}

// CapacityWorkloadCount records the frequency of a request's measured dimensions.
type CapacityWorkloadCount struct {
	CapacityWorkloadDimensions
	Count int `json:"count"`
}

// CapacityTierResult is one measured or explicitly unmeasured concurrency tier.
type CapacityTierResult struct {
	Concurrency           int                      `json:"concurrency"`
	Workload              string                   `json:"workload,omitempty"`
	WarmupSeconds         int                      `json:"warmup_seconds"`
	DurationSeconds       int                      `json:"duration_seconds"`
	TurnsPerWorker        int                      `json:"turns_per_worker,omitempty"`
	DrainSeconds          int                      `json:"drain_seconds"`
	StartedAt             time.Time                `json:"started_at"`
	EndedAt               time.Time                `json:"ended_at"`
	Requests              int                      `json:"requests"`
	Completed             int                      `json:"completed"`
	Errors                int                      `json:"errors"`
	Drained               int                      `json:"drained"`
	StatusCounts          map[int]int              `json:"status_counts"`
	ShapeCounts           map[string]int           `json:"shape_counts"`
	ErrorClasses          map[string]int           `json:"error_classes,omitempty"`
	ErrorExamples         []string                 `json:"error_examples,omitempty"`
	RequestBytes          int64                    `json:"request_bytes"`
	CompletedRequestBytes int64                    `json:"completed_request_bytes"`
	CompletedWorkload     []CapacityWorkloadCount  `json:"completed_workload,omitempty"`
	ResponseBytes         int64                    `json:"response_bytes"`
	RequestRate           float64                  `json:"requests_per_second"`
	PayloadRate           float64                  `json:"request_bytes_per_second"`
	ResponseRate          float64                  `json:"response_bytes_per_second"`
	AchievedConcurrency   int64                    `json:"achieved_concurrency"`
	TTFT                  CapacityPercentiles      `json:"ttft"`
	Total                 CapacityPercentiles      `json:"total"`
	ProxyTTFT             CapacityPercentiles      `json:"proxy_ttft"`
	ProxyTotal            CapacityPercentiles      `json:"proxy_total"`
	Upstream              CapacityUpstreamSnapshot `json:"upstream"`
	Control               *CapacityControl         `json:"control,omitempty"`
	Session               *CapacitySessionSummary  `json:"session,omitempty"`
	KPI                   CapacityKPI              `json:"kpi"`
	Resources             []CapacityResourceSample `json:"resources,omitempty"`
	ResourceSummary       CapacityResourceSummary  `json:"resource_summary"`
	Notes                 []string                 `json:"notes,omitempty"`
}

// FixedWorkComplete checks that every planned turn reached terminal success
// in both phases and belongs to the matched control cohort. A timed-out or
// truncated run must not become a smaller, apparently equivalent cohort.
func (r CapacityTierResult) FixedWorkComplete(turnsPerWorker int) bool {
	if turnsPerWorker <= 0 || r.TurnsPerWorker != turnsPerWorker || r.Control == nil {
		return false
	}
	expected := r.Concurrency * turnsPerWorker
	return expected > 0 && r.Requests == expected && r.Completed == expected &&
		r.Errors == 0 && r.Drained == 0 && r.Upstream.Requests == int64(expected) && r.Upstream.IntegrityOK() && r.Upstream.Active == 0 && r.Upstream.Cancelled == 0 &&
		r.Control.Requests == expected && r.Control.Completed == expected && r.Control.Errors == 0 &&
		r.Control.Upstream.Requests == int64(expected) && r.Control.Upstream.IntegrityOK() && r.Control.Upstream.Active == 0 && r.Control.Upstream.Cancelled == 0 &&
		r.KPI.ProxyAddedTTFTPairs == expected && r.EndedAt.After(r.StartedAt)
}

// CapacityResourceSample is one /proc resource observation of the proxy.
type CapacityResourceSample struct {
	At         time.Time `json:"at"`
	RSSBytes   uint64    `json:"rss_bytes"`
	FDs        int       `json:"fds"`
	Threads    int       `json:"threads"`
	CPUSeconds float64   `json:"cpu_seconds"`
}

// CapacityResourceSummary summarizes one tier's resource samples.
type CapacityResourceSummary struct {
	Samples     int     `json:"samples"`
	RSSStart    uint64  `json:"rss_start_bytes,omitempty"`
	RSSEnd      uint64  `json:"rss_end_bytes,omitempty"`
	RSSMax      uint64  `json:"rss_max_bytes,omitempty"`
	FDStart     int     `json:"fd_start,omitempty"`
	FDEnd       int     `json:"fd_end,omitempty"`
	FDMax       int     `json:"fd_max,omitempty"`
	ThreadsMax  int     `json:"threads_max,omitempty"`
	CPUSeconds  float64 `json:"cpu_seconds,omitempty"`
	CPUPercent  float64 `json:"cpu_percent,omitempty"`
	Unavailable string  `json:"unavailable,omitempty"`
}

// CapacityUpstreamSnapshot is the loopback provider's tier-scoped counters.
type CapacityUpstreamSnapshot struct {
	Requests    int64 `json:"requests"`
	Bytes       int64 `json:"bytes"`
	Cancelled   int64 `json:"cancelled"`
	WriteErrors int64 `json:"write_errors"`
	BadRequests int64 `json:"bad_requests"`
	Active      int64 `json:"active"`
	MaxActive   int64 `json:"max_active"`
}

func (s CapacityUpstreamSnapshot) IntegrityOK() bool {
	return s.BadRequests == 0 && s.WriteErrors == 0
}

// CapacityControl records the direct-to-fake control phase that shares request
// bodies, streaming protocol, concurrency, and session sequencing with the
// proxy phase.
type CapacityControl struct {
	Requests  int                      `json:"requests"`
	Completed int                      `json:"completed"`
	Errors    int                      `json:"errors"`
	TTFT      CapacityPercentiles      `json:"ttft"`
	Upstream  CapacityUpstreamSnapshot `json:"upstream"`
}

// CapacitySessionSummary describes measured history growth.
type CapacitySessionSummary struct {
	Starts                  int     `json:"starts"`
	Resets                  int     `json:"resets"`
	ResumedTurns            int     `json:"resumed_turns"`
	Turns                   int     `json:"turns"`
	MaxTurn                 int     `json:"max_turn"`
	CommonPrefixSamples     int     `json:"common_prefix_samples"`
	CommonPrefixBytesP50    float64 `json:"common_prefix_bytes_p50"`
	CommonPrefixBytesP99    float64 `json:"common_prefix_bytes_p99"`
	CommonPrefixFractionP50 float64 `json:"common_prefix_fraction_p50"`
}

// CapacityKPI is the comparable end-to-end measurement block. Pointer fields
// distinguish a missing metric from a real zero. CPU percentages use one core
// as 100%, and latency values are milliseconds from paired proxy-minus-control
// observations, never a quantile subtraction or a scripted-delay estimate.
type CapacityKPI struct {
	Requests                 int                     `json:"requests"`
	Completed                int                     `json:"completed"`
	AchievedConcurrency      int64                   `json:"achieved_concurrency"`
	CPUmsPerRequest          *float64                `json:"cpu_ms_per_request,omitempty"`
	CPUmsPerTurn             *float64                `json:"cpu_ms_per_turn,omitempty"`
	RequestMiBPerCPUSecond   *float64                `json:"request_mib_per_cpu_second,omitempty"`
	ProxyAddedTTFTP50        *float64                `json:"proxy_added_ttft_p50,omitempty"`
	ProxyAddedTTFTP99        *float64                `json:"proxy_added_ttft_p99,omitempty"`
	ProxyAddedTTFTPairs      int                     `json:"proxy_added_ttft_pairs"`
	PairedTTFTWorkload       []CapacityWorkloadCount `json:"paired_ttft_workload,omitempty"`
	AllocBytesDelta          *int64                  `json:"alloc_bytes_delta,omitempty"`
	AllocBytesPerRequestByte *float64                `json:"alloc_bytes_per_request_byte,omitempty"`
	GCCPUSecondsDelta        *float64                `json:"gc_cpu_seconds_delta,omitempty"`
	GCCPUFraction            *float64                `json:"gc_cpu_fraction,omitempty"`
	GCs                      *int                    `json:"gcs,omitempty"`
	Notes                    []string                `json:"notes,omitempty"`
}

// CapacityReport is the top-level summary.json document.
type CapacityReport struct {
	Name      string               `json:"name"`
	Plan      *CapacityPlan        `json:"plan"`
	StartedAt time.Time            `json:"started_at"`
	EndedAt   time.Time            `json:"ended_at"`
	Host      CapacityHost         `json:"host"`
	Binary    CapacityBinary       `json:"binary"`
	Config    CapacityConfig       `json:"config"`
	Tiers     []CapacityTierResult `json:"tiers"`
	Notes     []string             `json:"notes,omitempty"`
}

// CapacityHost identifies the machine and Go runtime used for a run.
type CapacityHost struct {
	GOOS       string  `json:"goos"`
	GOARCH     string  `json:"goarch"`
	NumCPU     int     `json:"num_cpu"`
	GOMAXPROCS int     `json:"gomaxprocs"`
	GoVersion  string  `json:"go_version"`
	Hostname   string  `json:"hostname,omitempty"`
	Load1      float64 `json:"load1,omitempty"`
	Load5      float64 `json:"load5,omitempty"`
	Load15     float64 `json:"load15,omitempty"`
}

// CapacityBinary records the proxy binary identity.
type CapacityBinary struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// CapacityConfig records the rendered proxy configuration identity.
type CapacityConfig struct {
	SHA256          string               `json:"sha256"`
	Bytes           int64                `json:"bytes"`
	NonTargetSHA256 string               `json:"non_target_sha256"`
	PrefixReuse     *CapacityPrefixReuse `json:"prefix_reuse"`
}
