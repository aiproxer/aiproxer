package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

// maxClampPreviewIterations bounds the strictly-narrowing clamp preview loop
// (adapter PreviewAttempt comment; design Clamp Preview / V-15).
const maxClampPreviewIterations = 4

// attemptClampPreviewFunc previews non-widening clamps for one bounded-loop
// iteration without recording durable admission evidence or reservations.
type attemptClampPreviewFunc func(ctx context.Context, in authority.AttemptAdmission) ([]authority.Clamp, error)

// resolveAttemptClampPreviewer selects the clamp-preview path: the full
// AttemptCoordinator when at least one slot implements AttemptClampPreviewer,
// otherwise a direct UsageAuthority adapter fallback (V-15) so single-provider
// deployments without a multi-provider AttemptCoordinator still get bounded,
// side-effect-free clamp preview.
func (e *Executor) resolveAttemptClampPreviewer() attemptClampPreviewFunc {
	if e == nil {
		return nil
	}
	if e.AttemptCoordinator != nil {
		for _, slot := range e.AttemptCoordinator.Slots {
			if _, ok := slot.Provider.(authority.AttemptClampPreviewer); ok {
				return e.AttemptCoordinator.PreviewClamps
			}
		}
		return nil
	}
	adapter := newUsageAuthorityProviderAdapter(e.UsageAuthority)
	if adapter == nil {
		return nil
	}
	return func(ctx context.Context, in authority.AttemptAdmission) ([]authority.Clamp, error) {
		d, err := adapter.PreviewAttempt(ctx, in)
		if err != nil {
			return nil, &authoritycoord.UnavailableError{ProviderID: usageAuthorityAttemptProviderID, Err: err}
		}
		if d.Kind == authority.DecisionDeny {
			return nil, fmt.Errorf("executor: attempt clamp preview denied by usage authority")
		}
		return d.Clamps, nil
	}
}

// previewAndApplyAttemptClamps runs side-effect-free bounded strictly-narrowing
// clamp preview before backend-ingress freeze (design Final Attempt Sequence /
// Clamp Preview). The loop exclusively owns its working call and only narrows
// the output-token bound, so billable content cannot change between iterations.
// The private content proof is therefore captured once, before any exposure,
// and checked again only after the count service received the mutable call. A
// call without counter exposure needs only the original content validation,
// not a comparison fingerprint.
func (e *Executor) previewAndApplyAttemptClamps(
	ctx context.Context,
	call *aipapi.Call,
	c routing.AttemptCandidate,
	aLegID string,
	blegID string,
) (previewed []authority.Clamp, previewRan bool, err error) {
	if e == nil || call == nil {
		return nil, false, nil
	}
	preview := e.resolveAttemptClampPreviewer()
	if preview == nil {
		return nil, false, nil
	}

	// The caller's call is never exposed to the counter and never assigned
	// from working: only the narrowed output bound is applied to it on
	// convergence, in a fresh allocation. Anything the counter retained
	// from working therefore cannot alias or poison the returned call.
	working := aipapi.CloneCall(*call)
	counted := e.AdminCountService != nil
	var contentProof checkpoint.BillableFreeze
	if counted {
		// The counted path exposes the call to the counter, so the initial
		// proof is a consumed comparison fingerprint and may reuse verified
		// leaves. The per-iteration CheckNotWidened rechecks below stay cold
		// current-turn arithmetic, never memo-supplied. The unexposed path
		// validates content without acquiring a memo at all.
		billableMemo, _, releaseLeafMemo, _ := prefixMeteringLeafMemos(ctx)
		contentProof, err = checkpoint.FreezeBillableWithMemo(working, billableMemo)
		if releaseLeafMemo != nil {
			releaseLeafMemo()
		}
	} else {
		err = checkpoint.ValidateBillableContent(working)
	}
	if err != nil {
		return nil, true, fmt.Errorf("executor: preview clamp widened exposure: %w", err)
	}
	var converged []authority.Clamp
	for range maxClampPreviewIterations {
		// The counter can see working's mutable fields, so it runs against the
		// proof captured before exposure and the proof is checked again right
		// after it. The preview provider only sees admission values, not the
		// Call owned by this loop.
		beforeCount := previewOutputAssumption(working)
		qs := e.previewExposureQuantities(ctx, working)
		if counted {
			afterCount := previewOutputAssumption(working)
			if beforeCount.Present && beforeCount.TokenCount >= 0 && (!afterCount.Present || afterCount.TokenCount < 0 || afterCount.TokenCount > beforeCount.TokenCount) {
				return nil, true, fmt.Errorf("executor: preview clamp widened exposure: %w", checkpoint.ErrUnmeasuredWidening)
			}
			verified, verr := contentProof.CheckNotWidened(working)
			if verr != nil {
				return nil, true, fmt.Errorf("executor: preview clamp widened exposure: %w", verr)
			}
			contentProof = verified
		}
		in := authority.AttemptAdmission{
			RequestID:   strings.TrimSpace(working.ID),
			AttemptID:   strings.TrimSpace(blegID),
			BLegID:      strings.TrimSpace(blegID),
			ALegID:      strings.TrimSpace(aLegID),
			BackendID:   strings.TrimSpace(c.Primary.Backend),
			Model:       strings.TrimSpace(c.Primary.Model),
			Perspective: metering.PerspectiveOperator,
			Lifecycle:   metering.LifecycleBackendAttempt,
			Scope:       scopeFromCtx(ctx),
			Exposure: economics.ExposureBasis{
				Perspective: metering.PerspectiveOperator,
				Boundary:    metering.BoundaryBackendIngress,
				Lifecycle:   metering.LifecycleBackendAttempt,
				Quantities:  qs,
				Output:      previewOutputAssumption(working),
			},
		}
		next, perr := preview(ctx, in)
		if perr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(perr, ctxErr) {
				return nil, true, ctxErr
			}
			return nil, true, fmt.Errorf("executor: attempt clamp preview: %w", perr)
		}
		narrowed, aerr := narrowPreviewMaxOutput(&working, next)
		if aerr != nil {
			return nil, true, aerr
		}
		if clampSetsEqualExact(converged, next) && !narrowed {
			if working.Options.MaxOutputTokens != nil {
				bound := *working.Options.MaxOutputTokens
				call.Options.MaxOutputTokens = &bound
			}
			return converged, true, nil
		}
		converged = cloneAuthorityClamps(next)
	}
	return nil, true, fmt.Errorf("executor: attempt clamp preview did not converge within %d iterations", maxClampPreviewIterations)
}

func (e *Executor) previewExposureQuantities(ctx context.Context, call aipapi.Call) []metering.Quantity {
	qs := checkpoint.QuantitiesFromCall(call)
	if e == nil || e.AdminCountService == nil {
		return qs
	}
	count, err := e.AdminCountService.CountCall(ctx, accountingapp.CountCallInput{
		CallID: strings.TrimSpace(call.ID),
		Call:   call,
	})
	if err != nil {
		return qs
	}
	return checkpoint.MergeQuantities(qs, countedInputQuantities(count))
}

func previewOutputAssumption(call aipapi.Call) economics.ConservativeOutputAssumption {
	if call.Options.MaxOutputTokens == nil {
		return economics.ConservativeOutputAssumption{}
	}
	return economics.ConservativeOutputAssumption{
		BoundKind:  economics.OutputBoundClientProvided,
		TokenCount: int64(*call.Options.MaxOutputTokens),
		Present:    true,
	}
}

// narrowPreviewMaxOutput applies the preview's clamps to the loop-owned call.
// Only the output-token bound may narrow, so nothing here can change billable
// content or invalidate the proof captured before the loop; every other clamp
// kind fails closed. The caller's own call is never assigned, so an error here
// leaves it unchanged.
func narrowPreviewMaxOutput(call *aipapi.Call, clamps []authority.Clamp) (narrowed bool, err error) {
	for _, clamp := range clamps {
		if clamp.Kind != authority.ClampMaxOutputTokens {
			return false, fmt.Errorf("executor: preview unknown clamp kind %q", clamp.Kind)
		}
		if clamp.Value < 0 {
			return false, fmt.Errorf("executor: preview max_output_tokens clamp negative")
		}
		maxOut := int(clamp.Value)
		if int64(maxOut) != clamp.Value {
			return false, fmt.Errorf("executor: preview max_output_tokens clamp out of range")
		}
		if cur := call.Options.MaxOutputTokens; cur != nil && *cur >= 0 && *cur < maxOut {
			continue
		}
		if call.Options.MaxOutputTokens == nil || *call.Options.MaxOutputTokens != maxOut {
			narrowed = true
		}
		call.Options.MaxOutputTokens = &maxOut
	}
	return narrowed, nil
}

func clampSetsEqualExact(a, b []authority.Clamp) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		if !clampExactInSet(b, x) {
			return false
		}
	}
	for _, y := range b {
		if !clampExactInSet(a, y) {
			return false
		}
	}
	return true
}

func clampExactInSet(set []authority.Clamp, want authority.Clamp) bool {
	for _, c := range set {
		if clampsExactEqual(c, want) {
			return true
		}
	}
	return false
}

func clampsExactEqual(a, b authority.Clamp) bool {
	if a.Kind != b.Kind {
		return false
	}
	if a.RuleID != "" && b.RuleID != "" && a.RuleID != b.RuleID {
		return false
	}
	switch a.Kind {
	case authority.ClampMaxOutputTokens:
		return a.Value == b.Value
	default:
		return false
	}
}

func cloneAuthorityClamps(in []authority.Clamp) []authority.Clamp {
	if len(in) == 0 {
		return nil
	}
	out := make([]authority.Clamp, len(in))
	copy(out, in)
	return out
}

// enforcePostAdmitClamps rejects exposure-changing admit clamps that were not
// exactly previewed. Matching clamps leave the authorized output bound intact.
func enforcePostAdmitClamps(authorizedMaxOutput *int, previewed []authority.Clamp, previewRan bool, admitClamps []authority.Clamp) error {
	if previewRan {
		for _, clamp := range admitClamps {
			if !clampExactInSet(previewed, clamp) {
				return fmt.Errorf("executor: unpreviewed exposure clamp rejected (compensate and deny before Open)")
			}
		}
		return nil
	}
	for _, clamp := range admitClamps {
		if clamp.Kind != authority.ClampMaxOutputTokens {
			return fmt.Errorf("executor: unknown admit clamp kind %q", clamp.Kind)
		}
		if authorizedMaxOutput == nil || *authorizedMaxOutput != int(clamp.Value) {
			return fmt.Errorf("executor: legacy exposure-changing admit clamp rejected (compensate and deny before Open)")
		}
	}
	return nil
}
