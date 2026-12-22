package runtime

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/snapshotgen"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/controlplane"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type attemptAuthorityState struct {
	correlation controlplane.Correlation
	scope       scope.PrincipalScopeView
	// reserved records that the coordinator admitted at least one handle for
	// this attempt, so the lifecycle owns live reservations.
	reserved       bool
	cleanupTimeout time.Duration
	// viaCoordinator is set when admit ran through AttemptCoordinator so settle/
	// release must preserve stack provider identity (not flatten to handles).
	viaCoordinator bool
	stack          authoritycoord.CompensationStack
	boundVersions  []economics.PolicySnapshotRef
	admitClamps    []authority.Clamp
	requestID      string
	attemptID      string
	bLegID         string
	// settledProviders tracks AttemptCoordinator providers that already
	// completed Settle successfully so retries skip them and Release never
	// runs after a successful Settle (requirement 15.5).
	settledProviders map[string]struct{}
}

func (e *Executor) admitAttemptAuthority(
	ctx context.Context,
	traceID string,
	aLegID string,
	bleg b2bua.BLegRecord,
	call aipapi.Call,
	c routing.AttemptCandidate,
	decision accountingpreflight.Decision,
	estimateOnly bool,
) (attemptAuthorityState, error) {
	// The estimate-only precheck belonged to the retired built-in usage-authority
	// admission path. External AttemptProviders run at the real attempt stage.
	if estimateOnly || e == nil {
		return attemptAuthorityState{}, nil
	}
	bound := requestAuthorityFrom(ctx)
	if e.AttemptCoordinator == nil && (bound == nil || bound.ExecutableGen == nil || bound.ExecutableGen.AttemptCoord == nil) {
		return attemptAuthorityState{}, nil
	}
	return e.admitAttemptViaCoordinator(ctx, traceID, aLegID, bleg, call, c, decision)
}

// backendIngressFactRefs references the frozen backend-ingress fact for bleg,
// when the metering holder captured one.
func backendIngressFactRefs(ctx context.Context, blegID string) []metering.FactRef {
	holder := meteringHolderFrom(ctx)
	if holder == nil {
		return nil
	}
	id := strings.TrimSpace(holder.BackendIngressFactID(blegID))
	if id == "" {
		return nil
	}
	streamID := "operator-attempt:" + strings.TrimSpace(blegID)
	if be := holder.BackendIngressFor(blegID); be != nil && strings.TrimSpace(be.Public.StreamID) != "" {
		streamID = be.Public.StreamID
	}
	return []metering.FactRef{{StreamID: streamID, FactID: id}}
}

func attemptAuthorityExposure(quantities []metering.Quantity, factRefs []metering.FactRef) economics.ExposureBasis {
	return economics.ExposureBasis{
		Perspective: metering.PerspectiveOperator,
		Boundary:    metering.BoundaryBackendIngress,
		Lifecycle:   metering.LifecycleBackendAttempt,
		Quantities:  quantities,
		FactRefs:    append([]metering.FactRef(nil), factRefs...),
	}
}

func (e *Executor) admitAttemptViaCoordinator(
	ctx context.Context,
	traceID string,
	aLegID string,
	bleg b2bua.BLegRecord,
	call aipapi.Call,
	c routing.AttemptCandidate,
	decision accountingpreflight.Decision,
) (attemptAuthorityState, error) {
	quantities := finalOperatorAttemptQuantities(ctx, bleg.BLegID, decision)
	factRefs := backendIngressFactRefs(ctx, bleg.BLegID)
	boundGen := (*snapshotgen.ExecutableGeneration)(nil)
	if st := requestAuthorityFrom(ctx); st != nil {
		boundGen = st.ExecutableGen
	}
	in := authority.AttemptAdmission{
		RequestID:      strings.TrimSpace(call.ID),
		AttemptID:      strings.TrimSpace(bleg.BLegID),
		BLegID:         strings.TrimSpace(bleg.BLegID),
		ALegID:         strings.TrimSpace(aLegID),
		BackendID:      strings.TrimSpace(c.Primary.Backend),
		Model:          strings.TrimSpace(c.Primary.Model),
		Perspective:    metering.PerspectiveOperator,
		Lifecycle:      metering.LifecycleBackendAttempt,
		Scope:          trustedFrontendIngressScope(ctx, scopeFromCtx(ctx)),
		IdempotencyKey: attemptAuthorityIdempotencyKey(call.ID, traceID, aLegID, bleg, c),
		Exposure:       attemptAuthorityExposure(quantities, factRefs),
	}
	attemptCoord := e.AttemptCoordinator
	if boundGen != nil && boundGen.AttemptCoord != nil {
		attemptCoord = boundGen.AttemptCoord
	}
	if attemptCoord == nil {
		return attemptAuthorityState{}, attemptAuthorityUnavailableAdmissionError(errors.New("attempt coordinator unavailable"))
	}
	d, err := attemptCoord.Admit(ctx, in)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
			return attemptAuthorityState{}, ctxErr
		}
		return attemptAuthorityState{}, mapAttemptAuthorityCoordinatorError(err)
	}
	correlation := attemptAuthorityCorrelation(traceID, call.ID, aLegID, call, bleg, c)
	return attemptAuthorityState{
		correlation:    correlation,
		scope:          scopeFromCtx(ctx),
		reserved:       len(d.Stack.Handles()) > 0,
		viaCoordinator: true,
		stack:          d.Stack,
		boundVersions:  append([]economics.PolicySnapshotRef(nil), d.BoundVersions...),
		admitClamps:    append([]authority.Clamp(nil), d.Clamps...),
		requestID:      in.RequestID,
		attemptID:      in.AttemptID,
		bLegID:         in.BLegID,
	}, nil
}

func attemptAuthorityCorrelation(traceID, requestID, aLegID string, call aipapi.Call, bleg b2bua.BLegRecord, c routing.AttemptCandidate) controlplane.Correlation {
	reqID := strings.TrimSpace(requestID)
	if reqID == "" {
		reqID = strings.TrimSpace(traceID)
	}
	return controlplane.Correlation{
		TraceID:    strings.TrimSpace(traceID),
		RequestID:  reqID,
		SessionID:  strings.TrimSpace(call.Session.CorrelationID()),
		ALegID:     strings.TrimSpace(aLegID),
		BLegID:     strings.TrimSpace(bleg.BLegID),
		AttemptSeq: bleg.Seq,
		BackendID:  strings.TrimSpace(c.Primary.Backend),
		Model:      strings.TrimSpace(c.Primary.Model),
	}
}

// backendCanEnforceAuthorityClamp reports whether the selected backend can
// represent a MaxOutputTokens authority clamp on the wire.
func backendCanEnforceAuthorityClamp(be execbackend.Backend, call *aipapi.Call) bool {
	return be.CanEnforceAuthorityMaxOutputTokens(call)
}

// attemptAuthorityIdempotencyKey builds the coordinator admission idempotency
// key from the attempt identity and selected candidate rule.
func attemptAuthorityIdempotencyKey(requestID, traceID, aLegID string, bleg b2bua.BLegRecord, c routing.AttemptCandidate) string {
	reqID := strings.TrimSpace(requestID)
	if reqID == "" {
		reqID = strings.TrimSpace(traceID)
	}
	blegID := strings.TrimSpace(bleg.BLegID)
	return strings.Join([]string{
		reqID,
		strings.TrimSpace(aLegID),
		blegID,
		blegID,
		strings.TrimSpace(c.Key),
		"1",
	}, "|")
}

func mapAttemptAuthorityCoordinatorError(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	if denial := coordinatorLimitDenial(err, authority.StageAttemptAdmit); denial != nil {
		return denial
	}
	if _, unavailable := errors.AsType[*authoritycoord.UnavailableError](err); !unavailable && authoritycoord.IsDenied(err) {
		return attemptAuthorityDeniedAdmissionError(err)
	}
	return attemptAuthorityUnavailableAdmissionError(err)
}

func attemptAuthorityUnavailableAdmissionError(err error) error {
	return aipapi.NewPolicyFailureError("usage_authority_admission", "", "usage_authority_denied", "accounting_authority", "usage authority unavailable", err)
}

func attemptAuthorityDeniedAdmissionError(err error) error {
	return aipapi.NewPolicyDeniedError("usage_authority_admission", "", "usage_authority_denied", "accounting_authority", "request denied by usage authority", err)
}

// mergeGenerationBoundVersionsFrom appends bound executable generation evidence.
func (e *Executor) mergeGenerationBoundVersionsFrom(bound *snapshotgen.ExecutableGeneration, d *authoritycoord.CompositeDecision) {
	if e == nil || d == nil {
		return
	}
	if bound != nil {
		obj := bound.EvidenceObjectID()
		if obj != "" {
			ref := economics.PolicySnapshotRef{
				VersionRef: economics.VersionRef{
					ID: obj, Version: bound.Version, EffectiveAt: bound.PublishedAt,
				},
				PolicyID: obj,
			}
			d.BoundVersions = prependPolicyRef(d.BoundVersions, ref)
		}
		return
	}
	if e.SnapshotGeneration == nil {
		return
	}
	if exec := e.SnapshotGeneration.CurrentExecutable(); exec != nil {
		e.mergeGenerationBoundVersionsFrom(exec, d)
		return
	}
	gen := e.SnapshotGeneration.Current()
	if gen == nil {
		return
	}
	if strings.TrimSpace(gen.Usage.Version) != "" {
		policyID := strings.TrimSpace(gen.Usage.ID)
		if policyID == "" {
			policyID = string(economics.PolicyKindUsageAuthority)
		}
		ref := gen.Usage.PolicyRef(policyID)
		d.BoundVersions = prependPolicyRef(d.BoundVersions, ref)
	}
	if strings.TrimSpace(gen.Concurrency.Version) != "" {
		policyID := strings.TrimSpace(gen.Concurrency.ID)
		if policyID == "" {
			policyID = string(economics.PolicyKindConcurrency)
		}
		ref := gen.Concurrency.PolicyRef(policyID)
		d.BoundVersions = prependPolicyRef(d.BoundVersions, ref)
	}
}

func prependPolicyRef(existing []economics.PolicySnapshotRef, ref economics.PolicySnapshotRef) []economics.PolicySnapshotRef {
	out := make([]economics.PolicySnapshotRef, 0, len(existing)+1)
	out = append(out, ref)
	for _, cur := range existing {
		if cur.Version == ref.Version && cur.ID == ref.ID && cur.PolicyID == ref.PolicyID {
			continue
		}
		out = append(out, cur)
	}
	return out
}
