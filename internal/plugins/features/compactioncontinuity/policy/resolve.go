package policy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

const (
	LabelPrefix           = "compaction_continuity."
	LabelEnabled          = LabelPrefix + "enabled"
	LabelRoute            = LabelPrefix + "extractor.route"
	LabelInherit          = LabelPrefix + "extractor.inherit"
	LabelTimeout          = LabelPrefix + "extractor.timeout"
	LabelMaxInputTokens   = LabelPrefix + "extractor.max_input_tokens"
	LabelMaxOutputTokens  = LabelPrefix + "extractor.max_output_tokens"
	LabelBarrierTimeout   = LabelPrefix + "barrier.timeout"
	LabelCapsuleMaxTokens = LabelPrefix + "capsule.max_tokens"
	LabelCapsuleMaxBytes  = LabelPrefix + "capsule.max_bytes"
	LabelSourceMaxBytes   = LabelPrefix + "source.max_bytes"
	LabelResultMaxBytes   = LabelPrefix + "result.max_bytes"
	LabelResultMaxCount   = LabelPrefix + "result.max_count"
	LabelPlan             = LabelPrefix + "preserve.plan"
	LabelUserDecisions    = LabelPrefix + "preserve.user_decisions"
	LabelConstraints      = LabelPrefix + "preserve.constraints"
	LabelRationale        = LabelPrefix + "preserve.rationale"
	LabelRejected         = LabelPrefix + "preserve.rejected_alternatives"
)

var (
	ErrInvalidDefaults = errors.New("continuity policy: invalid defaults")
	ErrUnapprovedRoute = errors.New("continuity policy: default extractor route is not approved")
)

type overrideContextKey struct{}

// WithTrustedOverride attaches a proxy-owned override. Callers must invoke it
// only after the secure-session/session-open policy has authenticated and
// authorized the value. Resolve still requires an authoritative session view,
// so a frontend cannot self-authorize by supplying this value on a wire path.
// The override is a plain value, so it is stored without a defensive clone.
func WithTrustedOverride(ctx context.Context, o Override) context.Context {
	if ctx == nil {
		ctx = context.TODO()
	}
	if o.RouteSet && strings.TrimSpace(o.Route) != "" {
		o.routeApproved = true
	}
	return context.WithValue(ctx, overrideContextKey{}, o)
}

// Resolve applies operator maxima, then trusted session values, then defaults.
// Invalid/unauthorized session values are ignored; invalid global policy is an
// error because silently selecting a different egress route is unsafe.
//
// The view is the caller's trusted session snapshot when provided and is
// otherwise taken from ctx. Both the trusted override and the labels are
// consumed here, so every caller -- the per-turn admission gate and the
// preservation callbacks it gates -- resolves the same policy from the same
// two inputs and cannot disagree. A supplied view is borrowed: labels are read
// in place and never cloned, so callers must not mutate it while Resolve runs.
// A view without an authoritative session id carries no override authority.
func Resolve(ctx context.Context, defaults Defaults, maxima HardMaxima, view session.SessionView) (Effective, error) {
	trusted := strings.TrimSpace(view.AuthoritativeSessionID) != ""
	if !trusted {
		view, trusted = trustedViews(ctx)
	}
	if err := validateDefaults(defaults); err != nil {
		return Effective{}, err
	}
	effective := Effective{
		Enabled:   defaults.Enabled && maxima.Enabled,
		Preserve:  intersectCategories(defaults.Preserve, maxima.Preserve),
		Extractor: defaults.Extractor,
		Limits:    defaults.Limits,
	}
	applyHardLimits(&effective, maxima)
	if !effective.Enabled {
		return effective, nil
	}

	effective.TrustedSession = trusted
	if trusted {
		override := overrideFromContext(ctx)
		mergeOverride(&override, view.Labels)
		applyOverride(&effective, override, maxima)
	}
	if effective.Enabled && !approvedRoute(effective.Extractor.Route, effective.Extractor.Inherit, maxima) {
		return Effective{}, ErrUnapprovedRoute
	}
	// The transcript scope is only consulted when the operator permits a
	// transcript read. Checking the constant first keeps the authorization
	// lookup (which clones the trusted view) off every ordinary resolve.
	if maxima.AllowTranscriptRead {
		if auth, ok := TranscriptAuthorizationFromContext(ctx); ok {
			effective.TranscriptRead = true
			_ = auth // authorization is available through the explicit read helper.
		}
	}
	return effective, nil
}

func validateDefaults(d Defaults) error {
	if d.Extractor.Timeout < 0 || d.Extractor.MaxInputTokens < 0 || d.Extractor.MaxOutputTokens < 0 || d.Limits.BarrierTimeout < 0 {
		return fmt.Errorf("%w: negative extractor or barrier limit", ErrInvalidDefaults)
	}
	if d.Extractor.Route != "" && d.Extractor.Inherit {
		return fmt.Errorf("%w: route and inherit are both set", ErrInvalidDefaults)
	}
	return nil
}

func applyHardLimits(e *Effective, m HardMaxima) {
	e.Extractor.Timeout = capDuration(e.Extractor.Timeout, m.Limits.Timeout)
	e.Extractor.MaxInputTokens = capInt(e.Extractor.MaxInputTokens, m.Limits.MaxInputTokens)
	e.Extractor.MaxOutputTokens = capInt(e.Extractor.MaxOutputTokens, m.Limits.MaxOutputTokens)
	e.Limits.Timeout = e.Extractor.Timeout
	e.Limits.MaxInputTokens = e.Extractor.MaxInputTokens
	e.Limits.MaxOutputTokens = e.Extractor.MaxOutputTokens
	e.Limits.BarrierTimeout = capDuration(e.Limits.BarrierTimeout, m.Limits.BarrierTimeout)
	e.Limits.CapsuleMaxTokens = capInt(e.Limits.CapsuleMaxTokens, m.Limits.CapsuleMaxTokens)
	e.Limits.CapsuleMaxBytes = capInt(e.Limits.CapsuleMaxBytes, m.Limits.CapsuleMaxBytes)
	e.Limits.SourceMaxBytes = capInt(e.Limits.SourceMaxBytes, m.Limits.SourceMaxBytes)
	e.Limits.ResultMaxBytes = capInt(e.Limits.ResultMaxBytes, m.Limits.ResultMaxBytes)
	e.Limits.ResultMaxCount = capInt(e.Limits.ResultMaxCount, m.Limits.ResultMaxCount)
}

func applyOverride(e *Effective, o Override, m HardMaxima) {
	if o.Enabled.Set && !o.Enabled.Value {
		e.Enabled = false
	}
	if o.Preserve.Set {
		e.Preserve = intersectCategories(o.Preserve.Value, m.Preserve)
	}
	if o.PreservePatch.any() {
		categories := e.Preserve
		applyCategoryPatch(&categories, o.PreservePatch)
		e.Preserve = intersectCategories(categories, m.Preserve)
	}
	if o.RouteSet && o.routeApproved && !o.InheritValue() {
		route := strings.TrimSpace(o.Route)
		if route != "" && (len(m.ApprovedRoutes) == 0 || contains(m.ApprovedRoutes, route)) {
			e.Extractor.Route = route
			e.Extractor.Inherit = false
		}
	}
	if o.Inherit.Set && o.Inherit.Value && m.AllowInherit {
		e.Extractor.Route = ""
		e.Extractor.Inherit = true
	}
	applyLimitOverride(e, o.Limits, m)
}

func applyCategoryPatch(categories *Categories, patch CategoryPatch) {
	if patch.Plan.Set {
		categories.Plan = patch.Plan.Value
	}
	if patch.UserDecisions.Set {
		categories.UserDecisions = patch.UserDecisions.Value
	}
	if patch.Constraints.Set {
		categories.Constraints = patch.Constraints.Value
	}
	if patch.Rationale.Set {
		categories.Rationale = patch.Rationale.Value
	}
	if patch.RejectedAlternatives.Set {
		categories.RejectedAlternatives = patch.RejectedAlternatives.Value
	}
}

func (o Override) InheritValue() bool { return o.Inherit.Set && o.Inherit.Value }

func applyLimitOverride(e *Effective, o LimitOverride, m HardMaxima) {
	e.Extractor.Timeout = tighterDuration(e.Extractor.Timeout, o.Timeout, m.Limits.Timeout)
	e.Extractor.MaxInputTokens = tighterInt(e.Extractor.MaxInputTokens, o.MaxInputTokens, m.Limits.MaxInputTokens)
	e.Extractor.MaxOutputTokens = tighterInt(e.Extractor.MaxOutputTokens, o.MaxOutputTokens, m.Limits.MaxOutputTokens)
	e.Limits.Timeout = e.Extractor.Timeout
	e.Limits.MaxInputTokens = e.Extractor.MaxInputTokens
	e.Limits.MaxOutputTokens = e.Extractor.MaxOutputTokens
	e.Limits.BarrierTimeout = tighterDuration(e.Limits.BarrierTimeout, o.BarrierTimeout, m.Limits.BarrierTimeout)
	e.Limits.CapsuleMaxTokens = tighterInt(e.Limits.CapsuleMaxTokens, o.CapsuleMaxTokens, m.Limits.CapsuleMaxTokens)
	e.Limits.CapsuleMaxBytes = tighterInt(e.Limits.CapsuleMaxBytes, o.CapsuleMaxBytes, m.Limits.CapsuleMaxBytes)
	e.Limits.SourceMaxBytes = tighterInt(e.Limits.SourceMaxBytes, o.SourceMaxBytes, m.Limits.SourceMaxBytes)
	e.Limits.ResultMaxBytes = tighterInt(e.Limits.ResultMaxBytes, o.ResultMaxBytes, m.Limits.ResultMaxBytes)
	e.Limits.ResultMaxCount = tighterInt(e.Limits.ResultMaxCount, o.ResultMaxCount, m.Limits.ResultMaxCount)
}

func tighterInt(current int, proposed OptInt, hard int) int {
	if !proposed.Set || proposed.Value <= 0 || (current > 0 && proposed.Value > current) {
		return current
	}
	return capInt(proposed.Value, hard)
}

func tighterDuration(current time.Duration, proposed OptDuration, hard time.Duration) time.Duration {
	if !proposed.Set || proposed.Value <= 0 || (current > 0 && proposed.Value > current) {
		return current
	}
	return capDuration(proposed.Value, hard)
}

func capInt(v, hard int) int {
	if hard > 0 && (v == 0 || hard < v) {
		return hard
	}
	return v
}

func capDuration(v, hard time.Duration) time.Duration {
	if hard > 0 && (v == 0 || hard < v) {
		return hard
	}
	return v
}

func intersectCategories(a, b Categories) Categories {
	return Categories{Plan: a.Plan && b.Plan, UserDecisions: a.UserDecisions && b.UserDecisions, Constraints: a.Constraints && b.Constraints, Rationale: a.Rationale && b.Rationale, RejectedAlternatives: a.RejectedAlternatives && b.RejectedAlternatives}
}

func approvedRoute(route string, inherit bool, m HardMaxima) bool {
	if inherit {
		return m.AllowInherit
	}
	if strings.TrimSpace(route) == "" {
		return false
	}
	return len(m.ApprovedRoutes) == 0 || contains(m.ApprovedRoutes, strings.TrimSpace(route))
}

func contains(values []string, want string) bool {
	want = strings.TrimSpace(want)
	for _, value := range values {
		if strings.TrimSpace(value) == want {
			return true
		}
	}
	return false
}
