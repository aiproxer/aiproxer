package editprecision

import (
	"context"
	"log/slog"
	"math"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
)

// attemptOrder is this pass's position in the candidate attempt stage. The
// feature reads the incoming trajectory and writes one generation option, so it
// needs no fixed position relative to another transform and keeps the default
// mid-stage slot.
const attemptOrder = 0

// logMessage is the single record the feature emits per evaluated candidate.
// The record carries bounded labels only; no tool output, path, patch text,
// prompt, matched substring, or model value ever reaches it.
const logMessage = "edit-precision: candidate evaluated"

// Outcome is the bounded, content-free result of evaluating one candidate.
type Outcome string

// The closed outcome vocabulary. Every evaluation reports exactly one of these,
// and a skip is never reported as a lowered temperature.
const (
	// OutcomeNotTriggered means the latest feedback carries no built-in
	// edit-failure signature, so the request is untouched.
	OutcomeNotTriggered Outcome = "not_triggered"
	// OutcomeApplied means the candidate's temperature is now the resolved
	// target, on a fresh allocation.
	OutcomeApplied Outcome = "applied"
	// OutcomeAlreadyLower means the original temperature was already at or below
	// the resolved target, so it was kept as the client sent it.
	OutcomeAlreadyLower Outcome = "already_lower"
	// OutcomeSkippedUnsupported means the candidate's backend is blocked in code
	// or an operator rule declares it unsupported.
	OutcomeSkippedUnsupported Outcome = "skipped_unsupported"
	// OutcomeSkippedUnknown means the support table is populated but names no
	// matching backend and model, so the support state is unknown.
	OutcomeSkippedUnknown Outcome = "skipped_unknown"
	// OutcomeSkippedNoRule means the support table is empty: an enabled feature
	// is not evidence that any model accepts a temperature.
	OutcomeSkippedNoRule Outcome = "skipped_no_rule"
	// OutcomeSkippedScanLimit means the bounded scan stopped before it covered
	// the latest-feedback window, so nothing can be claimed about it.
	OutcomeSkippedScanLimit Outcome = "skipped_scan_limit"
	// OutcomeInternalError means the request reached a state this feature cannot
	// reason about, so it left the call exactly as received.
	OutcomeInternalError Outcome = "internal_error"
)

// AttemptTransform is the feature's single contribution: it lowers the sampling
// temperature of one candidate when the incoming request carries fresh
// edit-failure feedback, and it never excludes a candidate, retries, or replays.
//
// It is immutable after construction and holds no per-request, per-session, or
// process state, so one instance serves concurrent candidates.
type AttemptTransform struct {
	detector *Detector
	rules    []ModelRule
	target   float64
	log      *slog.Logger
}

var _ request.AttemptTransform = (*AttemptTransform)(nil)

// NewAttemptTransform builds the transform from a configuration, compiling the
// detector's signatures and every operator model pattern here, once. The logger
// receives one content-free record per evaluated candidate; nil means
// [slog.Default].
//
// A configuration this constructor cannot compile is refused, because the
// bundle is reachable from Go callers that never ran [DecodeConfig].
func NewAttemptTransform(cfg Config, log ...*slog.Logger) (*AttemptTransform, error) {
	resolved, err := cfg.resolve()
	if err != nil {
		return nil, err
	}
	detector, err := NewDetector(resolved.Limits)
	if err != nil {
		return nil, err
	}
	logger := slog.Default()
	if len(log) > 0 && log[0] != nil {
		logger = log[0]
	}
	return &AttemptTransform{
		detector: detector,
		rules:    resolved.Rules,
		target:   resolved.TargetTemperature,
		log:      logger,
	}, nil
}

// ID implements [request.AttemptTransform].
func (*AttemptTransform) AcceptsContentBlobs() bool { return true }

func (t *AttemptTransform) ID() string { return ID }

// Order implements [request.AttemptTransform].
func (t *AttemptTransform) Order() int { return attemptOrder }

// FailureMode implements [request.AttemptTransform]. FailOpen is the only mode
// consistent with an opt-in recovery heuristic: a defect in this pass must leave
// the request on its real path rather than fail it.
func (t *AttemptTransform) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }

// HandleAttempt implements [request.AttemptTransform]. It reads the candidate's
// canonical call, resolves whether an override is allowed for that candidate,
// and either lowers the temperature on a fresh allocation or leaves the call
// exactly as received. A read failure is reported through the fail-open hook
// contract without applying an override.
func (t *AttemptTransform) HandleAttempt(
	ctx context.Context,
	call *aipapi.Call,
	meta request.AttemptMeta,
	_ request.Services,
) (request.AttemptDecision, error) {
	if call == nil {
		return request.AttemptDecision{Kind: request.AttemptContinue}, nil
	}
	detection, err := t.detector.detect(*call)
	if err != nil {
		return request.AttemptDecision{Kind: request.AttemptContinue}, err
	}
	record := outcomeRecord{
		backendID:   strings.TrimSpace(meta.BackendID),
		traceID:     meta.TraceID,
		aLegID:      meta.ALegID,
		patternID:   detection.PatternID,
		hadOriginal: call.Options.Temperature != nil,
	}
	switch {
	case detection.Triggered():
		record.outcome = t.apply(call, meta, &record)
	case detection.ScanLimitReached:
		record.outcome = OutcomeSkippedScanLimit
	default:
		record.outcome = OutcomeNotTriggered
	}
	t.record(ctx, record)
	return request.AttemptDecision{Kind: request.AttemptContinue}, nil
}

// apply resolves support for the candidate and writes the override, reporting
// the outcome it reached.
func (t *AttemptTransform) apply(call *aipapi.Call, meta request.AttemptMeta, record *outcomeRecord) Outcome {
	support := t.resolveSupport(meta.BackendID, meta.BackendPrefixes, meta.Model)
	switch support.state {
	case supportUnsupported:
		return OutcomeSkippedUnsupported
	case supportNoRule:
		return OutcomeSkippedNoRule
	case supportUnknown:
		return OutcomeSkippedUnknown
	}
	target := t.target
	if support.temperature != nil {
		target = *support.temperature
	}
	original := call.Options.Temperature
	if original != nil {
		if !admissibleTemperature(*original) {
			return OutcomeInternalError
		}
		if *original <= target {
			return OutcomeAlreadyLower
		}
	}
	applied := target
	call.Options.Temperature = &applied
	record.applied = true
	return OutcomeApplied
}

// resolveSupport applies R8's precedence to one candidate: a backend in a
// blocked route namespace is refused in code, then any matching operator
// unsupported rule wins over every matching supported rule, then the first
// matching supported rule in configuration order supplies the temperature, and
// otherwise support is unknown. No rules at all is a distinct state, because an
// enabled feature is not evidence of support.
//
// Matching uses the candidate's resolved backend ID and the effective model the
// host reports in [request.AttemptMeta.Model].
func (t *AttemptTransform) resolveSupport(backendID string, prefixes []string, model string) supportDecision {
	if isBlockedBackend(backendID) || slices.ContainsFunc(prefixes, isBlockedBackend) {
		return supportDecision{state: supportUnsupported}
	}
	if len(t.rules) == 0 {
		return supportDecision{state: supportNoRule}
	}
	backendID = strings.TrimSpace(backendID)
	var supported *ModelRule
	for i := range t.rules {
		rule := &t.rules[i]
		if rule.BackendID != backendID || rule.pattern == nil || !rule.pattern.MatchString(model) {
			continue
		}
		if rule.Support == SupportUnsupported {
			return supportDecision{state: supportUnsupported}
		}
		if supported == nil {
			supported = rule
		}
	}
	if supported == nil {
		return supportDecision{state: supportUnknown}
	}
	return supportDecision{state: supportSupported, temperature: supported.Temperature}
}

// supportState is one candidate's support resolution.
type supportState int

const (
	// supportNoRule means the operator configured no rules at all.
	supportNoRule supportState = iota
	// supportUnknown means no configured rule names this candidate.
	supportUnknown
	// supportSupported means a matching rule allows an override.
	supportSupported
	// supportUnsupported means the backend is blocked or a matching rule denies
	// an override.
	supportUnsupported
)

// supportDecision is the resolved support state, with the rule's temperature
// when a rule supplied one.
type supportDecision struct {
	state       supportState
	temperature *float64
}

// admissibleTemperature reports whether value is a temperature the feature can
// reason about. A request whose own temperature is non-finite or outside the
// canonical range is left exactly as received, so the feature never rewrites a
// value it cannot interpret and never turns an invalid request into a valid one.
func admissibleTemperature(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= MinTemperature && value <= MaxTemperature
}

// outcomeRecord is the content-free material of one emitted record.
type outcomeRecord struct {
	outcome     Outcome
	patternID   string
	backendID   string
	traceID     string
	aLegID      string
	hadOriginal bool
	applied     bool
}

// record emits the single bounded record of one evaluation. An untriggered
// candidate is recorded at debug level so an enabled feature does not fill the
// default log stream; every decision the feature actually made is visible at the
// default level.
func (t *AttemptTransform) record(ctx context.Context, r outcomeRecord) {
	level := slog.LevelInfo
	if r.outcome == OutcomeNotTriggered {
		level = slog.LevelDebug
	}
	attrs := make([]slog.Attr, 0, 8)
	attrs = append(attrs, slog.String("feature_id", ID), slog.String("outcome", string(r.outcome)))
	if r.patternID != "" {
		attrs = append(attrs, slog.String("pattern_id", r.patternID))
	}
	if r.backendID != "" {
		attrs = append(attrs, slog.String("backend_id", r.backendID))
	}
	if r.traceID != "" {
		attrs = append(attrs, slog.String("trace_id", r.traceID))
	}
	if r.aLegID != "" {
		attrs = append(attrs, slog.String("a_leg_id", r.aLegID))
	}
	attrs = append(attrs,
		slog.Bool("original_temperature_present", r.hadOriginal),
		slog.Bool("applied_temperature_present", r.applied),
	)
	t.log.LogAttrs(ctx, level, logMessage, attrs...)
}
