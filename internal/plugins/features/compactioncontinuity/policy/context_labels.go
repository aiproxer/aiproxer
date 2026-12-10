package policy

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

func trustedViews(ctx context.Context) (session.SessionView, bool) {
	view, ok := session.SessionViewFromContext(ctx)
	if !ok || strings.TrimSpace(view.AuthoritativeSessionID) == "" {
		return session.SessionView{}, false
	}
	return view, true
}

func overrideFromContext(ctx context.Context) Override {
	if ctx == nil {
		return Override{}
	}
	o, _ := ctx.Value(overrideContextKey{}).(Override)
	return o
}

func mergeOverride(o *Override, labels map[string]string) {
	if o == nil || len(labels) == 0 {
		return
	}
	if !o.Enabled.Set {
		o.Enabled = parseOptBool(labels, LabelEnabled)
	}
	if !o.RouteSet {
		if route := strings.TrimSpace(labels[LabelRoute]); route != "" {
			o.Route, o.RouteSet, o.routeApproved = route, true, true
		}
	}
	if !o.Inherit.Set {
		o.Inherit = parseOptBool(labels, LabelInherit)
	}
	if !o.Preserve.Set && !o.PreservePatch.any() {
		patch := CategoryPatch{
			Plan:                 parseOptBool(labels, LabelPlan),
			UserDecisions:        parseOptBool(labels, LabelUserDecisions),
			Constraints:          parseOptBool(labels, LabelConstraints),
			Rationale:            parseOptBool(labels, LabelRationale),
			RejectedAlternatives: parseOptBool(labels, LabelRejected),
		}
		if patch.any() {
			o.PreservePatch = patch
		}
	}
	o.Limits = mergeLimitLabels(o.Limits, labels)
}

func mergeLimitLabels(o LimitOverride, labels map[string]string) LimitOverride {
	if !o.Timeout.Set {
		o.Timeout = parseOptDuration(labels, LabelTimeout)
	}
	if !o.MaxInputTokens.Set {
		o.MaxInputTokens = parseOptInt(labels, LabelMaxInputTokens)
	}
	if !o.MaxOutputTokens.Set {
		o.MaxOutputTokens = parseOptInt(labels, LabelMaxOutputTokens)
	}
	if !o.BarrierTimeout.Set {
		o.BarrierTimeout = parseOptDuration(labels, LabelBarrierTimeout)
	}
	if !o.CapsuleMaxTokens.Set {
		o.CapsuleMaxTokens = parseOptInt(labels, LabelCapsuleMaxTokens)
	}
	if !o.CapsuleMaxBytes.Set {
		o.CapsuleMaxBytes = parseOptInt(labels, LabelCapsuleMaxBytes)
	}
	if !o.SourceMaxBytes.Set {
		o.SourceMaxBytes = parseOptInt(labels, LabelSourceMaxBytes)
	}
	if !o.ResultMaxBytes.Set {
		o.ResultMaxBytes = parseOptInt(labels, LabelResultMaxBytes)
	}
	if !o.ResultMaxCount.Set {
		o.ResultMaxCount = parseOptInt(labels, LabelResultMaxCount)
	}
	return o
}

// The parsers read presence from the label map first: an absent label yields an
// absent override without constructing a parse error, so resolving policy for a
// turn with few or no continuity labels allocates nothing.

func parseOptBool(labels map[string]string, key string) OptBool {
	raw, ok := labels[key]
	if !ok {
		return OptBool{}
	}
	v, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return OptBool{}
	}
	return SomeBool(v)
}

func parseOptInt(labels map[string]string, key string) OptInt {
	raw, ok := labels[key]
	if !ok {
		return OptInt{}
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		return OptInt{}
	}
	return SomeInt(v)
}

func parseOptDuration(labels map[string]string, key string) OptDuration {
	raw, ok := labels[key]
	if !ok {
		return OptDuration{}
	}
	v, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		return OptDuration{}
	}
	return SomeDuration(v)
}
