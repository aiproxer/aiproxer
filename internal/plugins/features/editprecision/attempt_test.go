package editprecision

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
)

// logRecorder collects the feature's structured, content-free records.
type logRecorder struct {
	mu  sync.Mutex
	buf strings.Builder
}

func newLogRecorder() *logRecorder { return &logRecorder{} }

func (r *logRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}

func (r *logRecorder) logger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(r, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// records returns every emitted record, decoded from its JSON form.
func (r *logRecorder) records(t *testing.T) []map[string]any {
	t.Helper()
	r.mu.Lock()
	raw := r.buf.String()
	r.mu.Unlock()
	if raw == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("record %q is not JSON: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

// onlyRecord returns the single record of one evaluation and fails otherwise.
func onlyRecord(t *testing.T, r *logRecorder) map[string]any {
	t.Helper()
	records := r.records(t)
	if len(records) != 1 {
		t.Fatalf("records=%d, want exactly one outcome per evaluated candidate: %+v", len(records), records)
	}
	return records[0]
}

// checkOutcome fails unless the single record carries the expected outcome.
func checkOutcome(t *testing.T, r *logRecorder, want Outcome) map[string]any {
	t.Helper()
	rec := onlyRecord(t, r)
	if got := rec["outcome"]; got != string(want) {
		t.Fatalf("outcome=%v, want %q (record %+v)", got, want, rec)
	}
	if got := rec["feature_id"]; got != ID {
		t.Fatalf("feature_id=%v, want %q", got, ID)
	}
	return rec
}

// triggeredCall builds a message-authority call whose newest feedback carries a
// high-confidence edit failure.
func triggeredCall(temperature *float64) aipapi.Call {
	return aipapi.Call{
		Messages: []aipapi.Message{toolCallMessage("c1", "edit"), toolMessage("c1", "edit", failureText)},
		Options:  aipapi.GenerationOptions{Temperature: temperature},
	}
}

// quietCall builds a message-authority call with no edit-failure feedback.
func quietCall(temperature *float64) aipapi.Call {
	return aipapi.Call{
		Messages: []aipapi.Message{toolCallMessage("c1", "edit"), toolMessage("c1", "edit", quietText)},
		Options:  aipapi.GenerationOptions{Temperature: temperature},
	}
}

func attemptMeta(backendID, model string) request.AttemptMeta {
	return request.AttemptMeta{
		TraceID:      "trace-1",
		ALegID:       "aleg-1",
		CandidateKey: "candidate-1",
		BackendID:    backendID,
		Model:        model,
	}
}

// supportedConfig returns a configuration with one operator rule.
func supportedConfig(rule ModelRule) Config {
	cfg := DefaultConfig()
	cfg.Rules = []ModelRule{rule}
	return cfg
}

func mustTransform(t *testing.T, cfg Config) (*AttemptTransform, *logRecorder) {
	t.Helper()
	rec := newLogRecorder()
	transform, err := NewAttemptTransform(cfg, rec.logger())
	if err != nil {
		t.Fatalf("NewAttemptTransform: %v", err)
	}
	return transform, rec
}

// handle runs one evaluation and fails when the transform stops the candidate.
func handle(t *testing.T, transform *AttemptTransform, call *aipapi.Call, meta request.AttemptMeta) {
	t.Helper()
	decision, err := transform.HandleAttempt(context.Background(), call, meta, request.Services{})
	if err != nil {
		t.Fatalf("HandleAttempt: %v", err)
	}
	if decision.Kind != request.AttemptContinue {
		t.Fatalf("decision=%q, want %q: the feature never excludes a candidate", decision.Kind, request.AttemptContinue)
	}
}

// TestAttemptTransform_Identity pins the extension identity the bundle
// contributes.
func TestAttemptTransform_Identity(t *testing.T) {
	t.Parallel()
	transform, _ := mustTransform(t, DefaultConfig())
	var _ request.AttemptTransform = transform
	if got := transform.ID(); got != ID {
		t.Fatalf("ID()=%q, want %q", got, ID)
	}
	if got := transform.Order(); got != 0 {
		t.Fatalf("Order()=%d, want the default mid-stage position 0", got)
	}
	if got := transform.FailureMode(); got != sdkhooks.FailOpen {
		t.Fatalf("FailureMode()=%v, want FailOpen", got)
	}
}

// TestNewAttemptTransform_RejectsUnvalidatedConfig proves a Go-built
// configuration cannot bypass validation: an invalid regex is refused at build
// time, not at request time.
func TestNewAttemptTransform_RejectsUnvalidatedConfig(t *testing.T) {
	t.Parallel()
	cfg := supportedConfig(ModelRule{BackendID: "b", ModelPattern: "(", Support: SupportSupported})
	if _, err := NewAttemptTransform(cfg); err == nil {
		t.Fatal("NewAttemptTransform accepted an invalid model pattern")
	}
}

// TestHandleAttempt_NoTrigger proves a request without fresh edit feedback keeps
// its exact options.
func TestHandleAttempt_NoTrigger(t *testing.T) {
	t.Parallel()
	transform, rec := mustTransform(t, supportedConfig(ModelRule{
		BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported,
	}))
	temperature := new(0.9)
	call := quietCall(temperature)
	handle(t, transform, &call, attemptMeta("openai-responses", "my-model"))
	if call.Options.Temperature != temperature {
		t.Fatal("temperature pointer was replaced on a request without a trigger")
	}
	if *call.Options.Temperature != 0.9 {
		t.Fatalf("temperature=%v, want the client value 0.9", *call.Options.Temperature)
	}
	checkOutcome(t, rec, OutcomeNotTriggered)
}

// TestHandleAttempt_Applied pins the clamp: an unset temperature takes the
// target, a higher one is lowered, and a rule temperature overrides the target.
func TestHandleAttempt_Applied(t *testing.T) {
	t.Parallel()
	rule := ModelRule{BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported}
	cases := []struct {
		name      string
		rule      ModelRule
		original  *float64
		wantValue float64
	}{
		{name: "unset takes the global target", rule: rule, original: nil, wantValue: DefaultTargetTemperature},
		{name: "higher original is lowered", rule: rule, original: new(0.9), wantValue: DefaultTargetTemperature},
		{name: "rule temperature overrides the target", rule: ModelRule{BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported, Temperature: new(0.05)}, original: new(0.9), wantValue: 0.05},
		{name: "rule temperature applies to an unset original", rule: ModelRule{BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported, Temperature: new(0.05)}, original: nil, wantValue: 0.05},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			transform, rec := mustTransform(t, supportedConfig(tc.rule))
			call := triggeredCall(tc.original)
			handle(t, transform, &call, attemptMeta("openai-responses", "my-model"))
			if call.Options.Temperature == nil {
				t.Fatal("temperature is unset, want an applied override")
			}
			if got := *call.Options.Temperature; got != tc.wantValue {
				t.Fatalf("temperature=%v, want %v", got, tc.wantValue)
			}
			record := checkOutcome(t, rec, OutcomeApplied)
			if got := record["applied_temperature_present"]; got != true {
				t.Fatalf("applied_temperature_present=%v, want true", got)
			}
			if got := record["original_temperature_present"]; got != (tc.original != nil) {
				t.Fatalf("original_temperature_present=%v, want %v", got, tc.original != nil)
			}
			if got := record["pattern_id"]; got != SignatureOpenCodeApplyPatchVerify {
				t.Fatalf("pattern_id=%v, want %q", got, SignatureOpenCodeApplyPatchVerify)
			}
		})
	}
}

// TestHandleAttempt_AlreadyLower proves the clamp never increases a temperature
// and never reallocates one it leaves alone.
func TestHandleAttempt_AlreadyLower(t *testing.T) {
	t.Parallel()
	for _, original := range []float64{0.1, DefaultTargetTemperature} {
		t.Run(fmt.Sprintf("%g", original), func(t *testing.T) {
			t.Parallel()
			transform, rec := mustTransform(t, supportedConfig(ModelRule{
				BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported,
			}))
			temperature := new(original)
			call := triggeredCall(temperature)
			handle(t, transform, &call, attemptMeta("openai-responses", "my-model"))
			if call.Options.Temperature != temperature {
				t.Fatal("temperature pointer was replaced although the original was already at or below the target")
			}
			if *call.Options.Temperature != original {
				t.Fatalf("temperature=%v, want the original %v", *call.Options.Temperature, original)
			}
			record := checkOutcome(t, rec, OutcomeAlreadyLower)
			if got := record["applied_temperature_present"]; got != false {
				t.Fatalf("applied_temperature_present=%v, want false", got)
			}
		})
	}
}

// TestHandleAttempt_AllocatesAndNeverWritesThrough proves the trap: a shared
// temperature value is never written through, and every applied override is a
// fresh allocation.
func TestHandleAttempt_AllocatesAndNeverWritesThrough(t *testing.T) {
	t.Parallel()
	shared := new(0.9)
	first := triggeredCall(shared)
	second := triggeredCall(shared)
	transform, _ := mustTransform(t, supportedConfig(ModelRule{
		BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported,
	}))
	meta := attemptMeta("openai-responses", "my-model")
	handle(t, transform, &first, meta)
	handle(t, transform, &second, meta)
	if *shared != 0.9 {
		t.Fatalf("shared temperature changed to %v: the feature wrote through the pointer", *shared)
	}
	if first.Options.Temperature == shared || second.Options.Temperature == shared {
		t.Fatal("applied override reuses the client's pointer, want a new allocation")
	}
	if first.Options.Temperature == second.Options.Temperature {
		t.Fatal("two evaluations share one allocated temperature, want one allocation each")
	}
}

// TestHandleAttempt_SupportResolution pins R8's precedence and the outcome that
// separates an empty support table from an unmatched candidate.
func TestHandleAttempt_SupportResolution(t *testing.T) {
	t.Parallel()
	supportedRule := ModelRule{BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported, Temperature: new(0.1)}
	// The ambiguity guard refuses the same backend and pattern text twice, so an
	// operator who needs both assertions matches the model with distinct
	// expressions.
	unsupportedRule := ModelRule{BackendID: "openai-responses", ModelPattern: "my-model", Support: SupportUnsupported}
	secondSupported := ModelRule{BackendID: "openai-responses", ModelPattern: "model", Support: SupportSupported, Temperature: new(0.15)}
	cases := []struct {
		name     string
		rules    []ModelRule
		meta     request.AttemptMeta
		want     Outcome
		wantTemp float64
	}{
		{
			name:  "no rules at all",
			rules: nil,
			meta:  attemptMeta("openai-responses", "my-model"),
			want:  OutcomeSkippedNoRule,
		},
		{
			name:  "rules exist but none names the backend",
			rules: []ModelRule{supportedRule},
			meta:  attemptMeta("other-backend", "my-model"),
			want:  OutcomeSkippedUnknown,
		},
		{
			name:  "backend matches but the model does not",
			rules: []ModelRule{supportedRule},
			meta:  attemptMeta("openai-responses", "another-model"),
			want:  OutcomeSkippedUnknown,
		},
		{
			name:     "supported rule matches",
			rules:    []ModelRule{supportedRule},
			meta:     attemptMeta("openai-responses", "my-model"),
			want:     OutcomeApplied,
			wantTemp: 0.1,
		},
		{
			name:     "model pattern is case-insensitive",
			rules:    []ModelRule{supportedRule},
			meta:     attemptMeta("openai-responses", "MY-MODEL"),
			want:     OutcomeApplied,
			wantTemp: 0.1,
		},
		{
			name:  "unsupported beats supported in configuration order",
			rules: []ModelRule{supportedRule, unsupportedRule},
			meta:  attemptMeta("openai-responses", "my-model"),
			want:  OutcomeSkippedUnsupported,
		},
		{
			name:  "unsupported beats supported in reverse order",
			rules: []ModelRule{unsupportedRule, supportedRule},
			meta:  attemptMeta("openai-responses", "my-model"),
			want:  OutcomeSkippedUnsupported,
		},
		{
			name:     "first supported rule supplies the temperature",
			rules:    []ModelRule{supportedRule, secondSupported},
			meta:     attemptMeta("openai-responses", "my-model"),
			want:     OutcomeApplied,
			wantTemp: 0.1,
		},
		{
			name:  "a Codex rule for another backend does not make this one known",
			rules: []ModelRule{{BackendID: "openai-codex", ModelPattern: "^m$", Support: SupportUnsupported}},
			meta:  attemptMeta("openai-responses", "my-model"),
			want:  OutcomeSkippedUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := DefaultConfig()
			cfg.Rules = tc.rules
			transform, rec := mustTransform(t, cfg)
			original := new(0.9)
			call := triggeredCall(original)
			handle(t, transform, &call, tc.meta)
			checkOutcome(t, rec, tc.want)
			if tc.want != OutcomeApplied {
				if call.Options.Temperature != original || *call.Options.Temperature != 0.9 {
					t.Fatal("a skipped candidate was modified")
				}
				return
			}
			if got := *call.Options.Temperature; got != tc.wantTemp {
				t.Fatalf("temperature=%v, want %v", got, tc.wantTemp)
			}
		})
	}
}

// blockedRoutes are the route identities the feature must never touch: the
// current routes of both blocked namespaces and a route that does not exist
// yet, which only the prefix rule covers.
var blockedRoutes = []string{
	"openai-codex",
	"openai-codex-app-server",
	"openai-codex-future-route",
	"openai-chatgpt-plan",
	"openai-chatgpt-plan-app-server",
	"openai-chatgpt-plan-future-route",
}

// TestHandleAttempt_BlockedRoutesAreHardBlocked proves A2, S5-1 and S6-2: every
// route in a blocked namespace is refused in code by prefix, whatever the
// configuration says.
func TestHandleAttempt_BlockedRoutesAreHardBlocked(t *testing.T) {
	t.Parallel()
	for _, backend := range blockedRoutes {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			transform, rec := mustTransform(t, supportedConfig(ModelRule{
				BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported,
			}))
			original := new(0.9)
			call := triggeredCall(original)
			handle(t, transform, &call, attemptMeta(backend, "my-model"))
			if call.Options.Temperature != original || *call.Options.Temperature != 0.9 {
				t.Fatal("a blocked candidate was modified")
			}
			record := checkOutcome(t, rec, OutcomeSkippedUnsupported)
			if got := record["backend_id"]; got != backend {
				t.Fatalf("backend_id=%v, want %q", got, backend)
			}
		})
	}
}

// TestHandleAttempt_BlockedPrefixesDoNotOverBlock proves the prefixes block only
// the two blocked namespaces: unrelated backends and backends that merely
// contain the same words still resolve through an operator rule.
func TestHandleAttempt_BlockedPrefixesDoNotOverBlock(t *testing.T) {
	t.Parallel()
	for _, backend := range []string{"openai-responses", "codex", "chatgpt-plan"} {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			transform, rec := mustTransform(t, supportedConfig(ModelRule{
				BackendID: backend, ModelPattern: "^my-model$", Support: SupportSupported,
			}))
			call := triggeredCall(nil)
			handle(t, transform, &call, attemptMeta(backend, "my-model"))
			checkOutcome(t, rec, OutcomeApplied)
			if call.Options.Temperature == nil {
				t.Fatal("a supported candidate received no temperature")
			}
			if got := *call.Options.Temperature; got != DefaultTargetTemperature {
				t.Fatalf("temperature=%v, want %v", got, DefaultTargetTemperature)
			}
		})
	}
}

// TestNewAttemptTransform_RefusesSupportedBlockedRule proves the A2/S6-2
// config-build error independently of the decoder.
func TestNewAttemptTransform_RefusesSupportedBlockedRule(t *testing.T) {
	t.Parallel()
	for _, backend := range blockedRoutes {
		cfg := supportedConfig(ModelRule{BackendID: backend, ModelPattern: "^m$", Support: SupportSupported})
		if _, err := NewAttemptTransform(cfg); err == nil {
			t.Fatalf("NewAttemptTransform accepted a supported rule for %q", backend)
		}
	}
}

// TestHandleAttempt_ScanLimitIsReported proves a bounded scan that hides the
// trigger is reported as a skip, never as an applied override.
func TestHandleAttempt_ScanLimitIsReported(t *testing.T) {
	t.Parallel()
	cfg := supportedConfig(ModelRule{BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported})
	cfg.Limits = Limits{MaxRecentItems: 1, MaxScanBytesPerResult: DefaultMaxScanBytesPerResult, MaxTotalScanBytes: DefaultMaxTotalScanBytes}
	transform, rec := mustTransform(t, cfg)
	call := aipapi.Call{Messages: []aipapi.Message{
		toolMessage("c1", "edit", failureText),
		toolMessage("c2", "edit", quietText),
	}}
	handle(t, transform, &call, attemptMeta("openai-responses", "my-model"))
	if call.Options.Temperature != nil {
		t.Fatal("a scan-limited candidate received a temperature")
	}
	checkOutcome(t, rec, OutcomeSkippedScanLimit)
}

// TestHandleAttempt_UnusableOriginalIsRefused proves a request whose own
// temperature is not a canonical value is left exactly as received.
func TestHandleAttempt_UnusableOriginalIsRefused(t *testing.T) {
	t.Parallel()
	cases := map[string]float64{
		"NaN":          math.NaN(),
		"positive inf": math.Inf(1),
		"negative inf": math.Inf(-1),
		"above range":  5,
		"below range":  -1,
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			transform, rec := mustTransform(t, supportedConfig(ModelRule{
				BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported,
			}))
			original := new(value)
			call := triggeredCall(original)
			handle(t, transform, &call, attemptMeta("openai-responses", "my-model"))
			if call.Options.Temperature != original {
				t.Fatal("the original temperature pointer was replaced")
			}
			if got := *call.Options.Temperature; got != value && !(math.IsNaN(value) && math.IsNaN(got)) {
				t.Fatalf("temperature=%v, want the received %v", got, value)
			}
			checkOutcome(t, rec, OutcomeInternalError)
		})
	}
}

// TestHandleAttempt_NilCall proves a defensive nil call continues without a
// record and without a panic.
func TestHandleAttempt_NilCall(t *testing.T) {
	t.Parallel()
	transform, rec := mustTransform(t, DefaultConfig())
	decision, err := transform.HandleAttempt(context.Background(), nil, attemptMeta("b", "m"), request.Services{})
	if err != nil {
		t.Fatalf("HandleAttempt: %v", err)
	}
	if decision.Kind != request.AttemptContinue {
		t.Fatalf("decision=%q, want continue", decision.Kind)
	}
	if records := rec.records(t); len(records) != 0 {
		t.Fatalf("records=%d, want no record for a nil call", len(records))
	}
}

// TestHandleAttempt_OnlyTheTemperatureChanges proves R4: nothing else about the
// canonical call moves.
func TestHandleAttempt_OnlyTheTemperatureChanges(t *testing.T) {
	t.Parallel()
	transform, _ := mustTransform(t, supportedConfig(ModelRule{
		BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported,
	}))
	topP := 0.5
	maxTokens := 128
	parallelToolCalls := true
	call := aipapi.Call{
		Instructions: []aipapi.Message{textMessage(aipapi.RoleSystem, "be careful")},
		Messages:     []aipapi.Message{toolCallMessage("c1", "edit"), toolMessage("c1", "edit", failureText)},
		Tools:        []aipapi.ToolDef{{Name: "edit"}},
		ToolChoice:   aipapi.ToolChoice{Mode: "auto"},
		Options: aipapi.GenerationOptions{
			Temperature:       new(0.9),
			TopP:              &topP,
			MaxOutputTokens:   &maxTokens,
			ReasoningEffort:   "high",
			Verbosity:         "medium",
			ResponseMIMEType:  "text/plain",
			ParallelToolCalls: &parallelToolCalls,
		},
	}
	before := aipapi.CloneCall(call)
	handle(t, transform, &call, attemptMeta("openai-responses", "my-model"))
	if got := *call.Options.Temperature; got != DefaultTargetTemperature {
		t.Fatalf("temperature=%v, want %v", got, DefaultTargetTemperature)
	}
	after := call
	after.Options.Temperature = before.Options.Temperature
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("a field other than the temperature changed:\nbefore=%+v\nafter =%+v", before, after)
	}
	if call.Options.TopP != &topP || call.Options.MaxOutputTokens != &maxTokens || call.Options.ParallelToolCalls != &parallelToolCalls {
		t.Fatal("a generation option other than the temperature was reallocated")
	}
}

// TestHandleAttempt_ItemAuthority proves both canonical authorities reach the
// same decision.
func TestHandleAttempt_ItemAuthority(t *testing.T) {
	t.Parallel()
	transform, rec := mustTransform(t, supportedConfig(ModelRule{
		BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported,
	}))
	call := aipapi.Call{Items: []aipapi.Item{
		{Kind: aipapi.ItemKindToolCall, ToolCall: &aipapi.ToolCallItem{CallID: "c1", Name: "edit"}},
		itemToolResult("c1", "edit", failureText),
	}}
	handle(t, transform, &call, attemptMeta("openai-responses", "my-model"))
	if call.Options.Temperature == nil || *call.Options.Temperature != DefaultTargetTemperature {
		t.Fatalf("temperature=%v, want %v", call.Options.Temperature, DefaultTargetTemperature)
	}
	checkOutcome(t, rec, OutcomeApplied)
}

// TestHandleAttempt_Deterministic proves replaying the same request gives the
// same decision: the feature holds no per-request state.
func TestHandleAttempt_Deterministic(t *testing.T) {
	t.Parallel()
	transform, _ := mustTransform(t, supportedConfig(ModelRule{
		BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported,
	}))
	first := triggeredCall(new(0.9))
	second := triggeredCall(new(0.9))
	meta := attemptMeta("openai-responses", "my-model")
	handle(t, transform, &first, meta)
	handle(t, transform, &second, meta)
	if *first.Options.Temperature != *second.Options.Temperature {
		t.Fatalf("first=%v second=%v, want the same decision", *first.Options.Temperature, *second.Options.Temperature)
	}
}

// TestHandleAttempt_ConcurrentCalls proves one transform serves concurrent
// candidates without cross-talk. It asserts deterministic results and uses no
// race instrumentation.
func TestHandleAttempt_ConcurrentCalls(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.Rules = []ModelRule{
		{BackendID: "supported-backend", ModelPattern: "^verified$", Support: SupportSupported, Temperature: new(0.1)},
		{BackendID: "blocked-backend", ModelPattern: "^verified$", Support: SupportUnsupported},
	}
	transform, _ := mustTransform(t, cfg)
	type want struct {
		backend  string
		model    string
		original float64
		tempo    float64
	}
	cases := []want{
		{backend: "supported-backend", model: "verified", original: 0.9, tempo: 0.1},
		{backend: "blocked-backend", model: "verified", original: 0.9, tempo: 0.9},
		{backend: "unknown-backend", model: "verified", original: 0.9, tempo: 0.9},
		{backend: "supported-backend", model: "other", original: 0.9, tempo: 0.9},
	}
	var wg sync.WaitGroup
	for _, tc := range cases {
		for range 8 {
			wg.Add(1)
			go func(tc want) {
				defer wg.Done()
				call := triggeredCall(new(tc.original))
				if _, err := transform.HandleAttempt(context.Background(), &call, attemptMeta(tc.backend, tc.model), request.Services{}); err != nil {
					t.Errorf("HandleAttempt: %v", err)
					return
				}
				if got := *call.Options.Temperature; got != tc.tempo {
					t.Errorf("backend=%q model=%q temperature=%v, want %v", tc.backend, tc.model, got, tc.tempo)
				}
			}(tc)
		}
	}
	wg.Wait()
}

// TestHandleAttempt_RecordsAreContentFree proves R12's privacy rule: a record
// names bounded labels only, never tool output, file paths, or a model.
func TestHandleAttempt_RecordsAreContentFree(t *testing.T) {
	t.Parallel()
	transform, rec := mustTransform(t, supportedConfig(ModelRule{
		BackendID: "openai-responses", ModelPattern: "^secret-model-name$", Support: SupportSupported,
	}))
	call := triggeredCall(new(0.9))
	handle(t, transform, &call, attemptMeta("openai-responses", "secret-model-name"))
	records := rec.records(t)
	if len(records) != 1 {
		t.Fatalf("records=%d, want 1", len(records))
	}
	encoded, err := json.Marshal(records[0])
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	for _, forbidden := range []string{"apply_patch", "src/main.go", "secret-model-name", failureText} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("record leaks %q: %s", forbidden, encoded)
		}
	}
	for _, attr := range []string{"trace_id", "a_leg_id", "backend_id", "pattern_id", "original_temperature_present"} {
		if _, ok := records[0][attr]; !ok {
			t.Fatalf("record is missing %q: %s", attr, encoded)
		}
	}
}

// TestHandleAttempt_NotTriggeredIsDebug proves an unevaluated candidate does not
// fill the default log level while every decision about a triggered candidate
// stays visible at the default level.
func TestHandleAttempt_NotTriggeredIsDebug(t *testing.T) {
	t.Parallel()
	transform, rec := mustTransform(t, supportedConfig(ModelRule{
		BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported,
	}))
	call := quietCall(new(0.9))
	handle(t, transform, &call, attemptMeta("openai-responses", "my-model"))
	record := onlyRecord(t, rec)
	if got := record["level"]; got != "DEBUG" {
		t.Fatalf("level=%v, want DEBUG for not_triggered", got)
	}
	applied, appliedRec := mustTransform(t, supportedConfig(ModelRule{
		BackendID: "openai-responses", ModelPattern: "^my-model$", Support: SupportSupported,
	}))
	call = triggeredCall(new(0.9))
	handle(t, applied, &call, attemptMeta("openai-responses", "my-model"))
	if got := onlyRecord(t, appliedRec)["level"]; got != "INFO" {
		t.Fatalf("level=%v, want INFO for an applied override", got)
	}
}

// TestAttemptTransform_RenamedCodexInstanceIsBlocked pins that a Codex route
// stays blocked when an operator renames it: the block also reads the route
// prefixes the host reports for the candidate.
func TestAttemptTransform_RenamedCodexInstanceIsBlocked(t *testing.T) {
	t.Parallel()
	transform, rec := mustTransform(t, supportedConfig(ModelRule{
		BackendID:    "codex-primary",
		ModelPattern: "^logical$",
		Support:      SupportSupported,
	}))
	call := triggeredCall(nil)
	meta := attemptMeta("codex-primary", "logical")
	meta.BackendPrefixes = []string{"codex-primary", "openai-codex"}
	handle(t, transform, &call, meta)
	checkOutcome(t, rec, OutcomeSkippedUnsupported)
	if call.Options.Temperature != nil {
		t.Fatalf("temperature = %v, want untouched on a blocked route", *call.Options.Temperature)
	}
}
