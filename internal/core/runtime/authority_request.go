package runtime

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/authoritycoord"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/snapshotgen"
	"github.com/aiproxer/aiproxer/internal/core/terminalwork"
	terminalworkapp "github.com/aiproxer/aiproxer/internal/core/terminalwork/app"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/authority"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type requestAuthorityKey struct{}

// requestAuthorityState holds the once-per-request coordinator result for settle/release.
type requestAuthorityState struct {
	Decision authoritycoord.CompositeDecision
	// Coordinator is the immutable evaluator actually used for admission. It
	// may be candidate-local when a generation-scoped provider (such as the
	// nonfinancial quota gate) is configured; ExecutableGen still pins the
	// process snapshot used for existing providers and version evidence.
	Coordinator *authoritycoord.RequestCoordinator
	RequestID   string
	AttemptID   string
	TraceID     string
	Settled     bool
	Released    bool
	LeaseID     string // primary lease (backward compat / aux parent)
	LeaseSetID  string
	LeaseIDs    []string
	// leaseMu guards the renewal publication below, the heartbeat handle
	// shared with terminal cleanup, and the terminal errors both paths record.
	leaseMu         sync.RWMutex
	LeaseTargets    []leaseRenewTarget
	LeaseGeneration int64
	LeaseExpiresAt  time.Time
	RenewBefore     time.Duration
	LeaseTTL        time.Duration
	FailureBehavior authority.FailureBehavior
	heartbeat       *leaseHeartbeat
	ExecutableGen   *snapshotgen.ExecutableGeneration
	// The terminal owner seals registration before callbacks may drop the live pin.
	executableReleaseReady    atomic.Bool
	executableReconciliations atomic.Int64
	executableReleaseOnce     sync.Once
	settleHandoffAccepted     bool
	leaseSetReleaseAccepted   bool
	leaseSetReleaseReason     string
	cancelRequest             context.CancelFunc
	LeaseSetReleaseAcceptErr  error
	LeaseSetUncertainErr      error

	inheritedOccupancy          bool
	individualLeaseCleanupOwned bool
	// Workload is trusted content-free billing classification captured before
	// terminal paths may receive a bare caller context.
	Workload usageevidence.WorkloadIdentity
}

// leaseRenewalSnapshot returns the last successfully published renewal state.
func (st *requestAuthorityState) leaseRenewalSnapshot() (targets []leaseRenewTarget, generation int64, expiresAt time.Time) {
	if st == nil {
		return nil, 0, time.Time{}
	}
	st.leaseMu.RLock()
	defer st.leaseMu.RUnlock()
	return append([]leaseRenewTarget(nil), st.LeaseTargets...), st.LeaseGeneration, st.LeaseExpiresAt
}

// publishLeaseRenewal records a successful renewal. A zero generation or
// expiry means the provider did not publish that part, so the last known value
// stays authoritative; the lease set itself is replaced atomically.
func (st *requestAuthorityState) publishLeaseRenewal(targets []leaseRenewTarget, generation int64, expiresAt time.Time) {
	if st == nil {
		return
	}
	st.leaseMu.Lock()
	defer st.leaseMu.Unlock()
	if generation > 0 {
		st.LeaseGeneration = generation
	}
	if !expiresAt.IsZero() {
		st.LeaseExpiresAt = expiresAt
	}
	st.LeaseTargets = append([]leaseRenewTarget(nil), targets...)
}

// attachLeaseHeartbeat publishes the request-scoped heartbeat for terminal cleanup.
func (st *requestAuthorityState) attachLeaseHeartbeat(hb *leaseHeartbeat) {
	if st == nil {
		return
	}
	st.leaseMu.Lock()
	st.heartbeat = hb
	st.leaseMu.Unlock()
}

// leaseHeartbeatHandle returns the request-scoped heartbeat, if any.
func (st *requestAuthorityState) leaseHeartbeatHandle() *leaseHeartbeat {
	if st == nil {
		return nil
	}
	st.leaseMu.RLock()
	defer st.leaseMu.RUnlock()
	return st.heartbeat
}

// clearLeaseHeartbeat releases the handle only when it still names hb, so
// concurrent terminal cleanups never detach a replacement.
func (st *requestAuthorityState) clearLeaseHeartbeat(hb *leaseHeartbeat) {
	if st == nil {
		return
	}
	st.leaseMu.Lock()
	if st.heartbeat == hb {
		st.heartbeat = nil
	}
	st.leaseMu.Unlock()
}

func (st *requestAuthorityState) recordLeaseSetUncertainErr(err error) {
	if st == nil {
		return
	}
	st.leaseMu.Lock()
	st.LeaseSetUncertainErr = err
	st.leaseMu.Unlock()
}

func (st *requestAuthorityState) recordLeaseSetReleaseAcceptErr(err error) {
	if st == nil {
		return
	}
	st.leaseMu.Lock()
	st.LeaseSetReleaseAcceptErr = err
	st.leaseMu.Unlock()
}

// leaseRenewTarget is one occupancy the heartbeat renews until settle/release.
type leaseRenewTarget struct {
	LeaseID         string
	Generation      int64
	ExpiresAt       time.Time
	RenewBefore     time.Duration
	TTL             time.Duration
	RuleID          string
	FailureBehavior authority.FailureBehavior
}

func withRequestAuthority(ctx context.Context, st *requestAuthorityState) context.Context {
	if st == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.TODO()
	}
	return context.WithValue(ctx, requestAuthorityKey{}, st)
}

func requestAuthorityFrom(ctx context.Context) *requestAuthorityState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(requestAuthorityKey{}).(*requestAuthorityState)
	return st
}

func (st *requestAuthorityState) inheritOccupancy(requestID, aLegID, traceID string, workload usageevidence.WorkloadIdentity) *requestAuthorityState {
	if st.ExecutableGen != nil {
		st.ExecutableGen.Retain()
	}
	return &requestAuthorityState{
		RequestID: requestID, AttemptID: aLegID, TraceID: traceID,
		LeaseID: st.LeaseID, inheritedOccupancy: true, ExecutableGen: st.ExecutableGen, Workload: workload,
	}
}

// requestAdmissionModel projects the single model named by the frontend ingress
// route selector for model-family admission policy. Composite or unparsable
// selectors yield no single model, so family rules fall back to the un-scoped
// ceiling. Admission precedes executor alias expansion, submit hooks and A-leg
// route overrides; those later rewrites do not re-scope the admitted request.
func requestAdmissionModel(ingress *aipapi.Call) string {
	if ingress == nil {
		return ""
	}
	return routing.SingleLeafModel(ingress.Route.Selector)
}

// releaseBoundGeneration returns the generation pin acquired for one
// admission attempt; the single owner of that release pattern for both
// early-exit paths in admitRequestAuthority.
func releaseBoundGeneration(g *snapshotgen.ExecutableGeneration) {
	if g != nil {
		g.Release()
	}
}

// admitRequestAuthorityOnce runs the logical-request coordinator after FE ingress
// (requirements 4.5, 8.1, 9.3, 10.4). Nil coordinator still persists FE ingress when
// a MeteringRecorder is configured (task 3.3), then returns.
func (e *Executor) admitRequestAuthorityOnce(ctx context.Context, requestID, aLegID, traceID string, sc scope.PrincipalScopeView) (context.Context, error) {
	return e.admitRequestAuthority(ctx, requestID, aLegID, traceID, sc, nil)
}

func (e *Executor) admitRequestAuthority(ctx context.Context, requestID, aLegID, traceID string, sc scope.PrincipalScopeView, ingress *aipapi.Call) (context.Context, error) {
	if e == nil {
		return ctx, nil
	}
	workload, err := billingWorkloadIdentity(ctx)
	if err != nil {
		return ctx, fmt.Errorf("executor: billing workload identity: %w", err)
	}
	if err := e.enrichFrontendIngressQuantities(ctx, ingress); err != nil {
		if IsIngressCountUnavailable(err) {
			// Strict posture: keep the typed, bounded class intact so the
			// frontend can answer with an honest retryable status.
			return ctx, err
		}
		return ctx, fmt.Errorf("executor: frontend ingress counting: %w", err)
	}
	holder := meteringHolderFrom(ctx)
	if _, err := e.persistFrontendIngressFact(ctx, holder); err != nil {
		return ctx, fmt.Errorf("executor: metering frontend ingress fact: %w", err)
	}
	admitRequestID := strings.TrimSpace(requestID)
	aLegID, traceID = strings.TrimSpace(aLegID), strings.TrimSpace(traceID)
	lifecycle, parentLeaseID, auxPolicy := e.requestAdmissionLifecycle(ctx)
	if parent := requestAuthorityFrom(ctx); parent != nil {
		if parent.RequestID == admitRequestID && parent.AttemptID == aLegID {
			return ctx, nil
		}
		if auxPolicy != "acquire_own" {
			return withRequestAuthority(ctx, parent.inheritOccupancy(admitRequestID, aLegID, traceID, workload)), nil
		}
	}
	if e.RequestCoordinator == nil {
		exec := (*snapshotgen.ExecutableGeneration)(nil)
		if e.SnapshotGeneration != nil {
			exec = e.SnapshotGeneration.CurrentExecutable()
		}
		if exec == nil || exec.RequestCoord == nil {
			if !workload.IsZero() {
				return withRequestAuthority(ctx, &requestAuthorityState{Workload: workload}), nil
			}
			return ctx, nil
		}
	}
	idempotencyKey := "req:" + admitRequestID
	if auxPolicy == "acquire_own" {
		// Distinct logical identity so acquire_own does not replay the parent lease.
		suffix := strings.TrimSpace(aLegID)
		if suffix == "" {
			suffix = "aux"
		}
		admitRequestID = admitRequestID + ":aux:" + suffix
		idempotencyKey = "req-aux:" + admitRequestID
	}
	admitScope := trustedFrontendIngressScope(ctx, sc)
	var boundGen *snapshotgen.ExecutableGeneration
	if e.SnapshotGeneration != nil {
		boundGen = e.SnapshotGeneration.AcquireCurrentExecutable()
	}
	coord := e.requestAdmissionCoordinator(boundGen)
	if coord == nil {
		releaseBoundGeneration(boundGen)
		if !workload.IsZero() {
			return withRequestAuthority(ctx, &requestAuthorityState{Workload: workload}), nil
		}
		return ctx, nil
	}
	model := ""
	if coord.UsesRequestModel() {
		model = requestAdmissionModel(ingress)
	}
	in := authority.RequestAdmission{
		RequestID:      admitRequestID,
		ALegID:         strings.TrimSpace(aLegID),
		TraceID:        strings.TrimSpace(traceID),
		Model:          model,
		Perspective:    metering.PerspectiveCustomer,
		Lifecycle:      lifecycle,
		Scope:          admitScope,
		IdempotencyKey: idempotencyKey,
		ParentLeaseID:  parentLeaseID,
		AuxPolicy:      auxPolicy,
		Exposure: economics.ExposureBasis{
			Perspective: metering.PerspectiveCustomer,
			Boundary:    metering.BoundaryFrontendIngress,
			Lifecycle:   lifecycle,
		},
	}
	if holder != nil && holder.FrontendIngress != nil {
		in.Exposure.Quantities = append([]metering.Quantity(nil), holder.FrontendIngress.Public.Quantities...)
	}
	d, err := coord.Admit(ctx, in)
	if err != nil {
		releaseBoundGeneration(boundGen)
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
			return ctx, ctxErr
		}
		return ctx, mapRequestAuthorityError(err)
	}
	e.mergeGenerationBoundVersionsFrom(boundGen, &d)
	targets := leaseTargetsFromDecision(d.Lease)
	leaseIDs := make([]string, 0, len(targets))
	for _, t := range targets {
		leaseIDs = append(leaseIDs, t.LeaseID)
	}
	primaryID := d.Lease.LeaseID
	primaryGen := d.Lease.Generation
	primaryExp := d.Lease.ExpiresAt
	if primaryID == "" && len(targets) > 0 {
		primaryID = targets[0].LeaseID
		primaryGen = targets[0].Generation
		primaryExp = targets[0].ExpiresAt
	}
	hbCtx, hbCancel := context.WithCancel(ctx)
	st := &requestAuthorityState{
		Decision:        d,
		Coordinator:     coord,
		RequestID:       in.RequestID,
		AttemptID:       strings.TrimSpace(aLegID),
		TraceID:         strings.TrimSpace(traceID),
		LeaseID:         primaryID,
		LeaseSetID:      strings.TrimSpace(d.Lease.SetID),
		LeaseIDs:        leaseIDs,
		LeaseTargets:    targets,
		LeaseGeneration: primaryGen,
		LeaseExpiresAt:  primaryExp,
		RenewBefore:     d.Lease.RenewBefore,
		LeaseTTL:        d.Lease.TTL,
		FailureBehavior: d.Lease.FailureBehavior,
		ExecutableGen:   boundGen,
		cancelRequest:   hbCancel,
		Workload:        workload,
	}
	outCtx := withRequestAuthority(hbCtx, st)
	e.startLeaseHeartbeat(outCtx, st)
	return outCtx, nil
}

func (e *Executor) requestAdmissionCoordinator(gen *snapshotgen.ExecutableGeneration) *authoritycoord.RequestCoordinator {
	candidate := e.RequestCoordinator
	if gen == nil || gen.RequestCoord == nil || candidate.HasGenerationScopedRequestProviders() {
		return candidate
	}
	if candidate != nil && candidate.Concurrency != nil && candidate.ConcurrencyDescriptor == nil && gen.ConcurrencyRegistration == nil {
		bound := *gen.RequestCoord
		bound.Concurrency = candidate.Concurrency
		bound.ConcurrencyDescriptor = nil
		return &bound
	}
	return gen.RequestCoord
}

func (e *Executor) requestAdmissionLifecycle(ctx context.Context) (metering.LifecycleScope, string, string) {
	if execctx.AuxiliaryDepth(ctx) == 0 {
		return metering.LifecycleLogicalRequest, "", ""
	}
	policy := strings.ToLower(strings.TrimSpace(e.ConcurrencyAuxiliaryLeasePolicy))
	if parent := requestAuthorityFrom(ctx); parent != nil && policy != "" && policy != "inherit" {
		return metering.LifecycleAuxiliaryRequest, parent.LeaseID, "acquire_own"
	}
	if policy == "acquire_own" {
		return metering.LifecycleAuxiliaryRequest, "", "acquire_own"
	}
	return metering.LifecycleAuxiliaryRequest, "", ""
}

func leaseTargetsFromDecision(ld authority.LeaseDecision) []leaseRenewTarget {
	if len(ld.Leases) > 0 {
		out := make([]leaseRenewTarget, 0, len(ld.Leases))
		seen := make(map[string]struct{}, len(ld.Leases))
		for _, occ := range ld.Leases {
			id := strings.TrimSpace(occ.LeaseID)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			rb := occ.RenewBefore
			if rb <= 0 {
				rb = ld.RenewBefore
			}
			ttl := occ.TTL
			if ttl <= 0 {
				ttl = ld.TTL
			}
			fb := occ.FailureBehavior
			if fb == "" {
				fb = ld.FailureBehavior
			}
			exp := occ.ExpiresAt
			if exp.IsZero() {
				exp = ld.ExpiresAt
			}
			out = append(out, leaseRenewTarget{
				LeaseID:         id,
				Generation:      occ.Generation,
				ExpiresAt:       exp,
				RenewBefore:     rb,
				TTL:             ttl,
				RuleID:          strings.TrimSpace(occ.RuleID),
				FailureBehavior: fb,
			})
		}
		if len(out) > 0 {
			return out
		}
	}
	if id := strings.TrimSpace(ld.LeaseID); id != "" {
		return []leaseRenewTarget{{
			LeaseID:         id,
			Generation:      ld.Generation,
			ExpiresAt:       ld.ExpiresAt,
			RenewBefore:     ld.RenewBefore,
			TTL:             ld.TTL,
			FailureBehavior: ld.FailureBehavior,
		}}
	}
	return nil
}

// releaseBoundExecutable releases the request-bound executable generation's
// live reference exactly once. Terminal paths call it as soon as the request
// stops needing the bound generation, whether completion landed directly or the
// remaining work safely moved to durable recovery. A generation kept only for
// pending terminal work is retired by the publisher once that work drains.
func (st *requestAuthorityState) releaseBoundExecutable() {
	if st == nil || st.executableReleaseReady.Swap(true) {
		return
	}
	st.releaseReconciledExecutable()
}

func (st *requestAuthorityState) releaseReconciledExecutable() {
	if st.ExecutableGen != nil && st.executableReleaseReady.Load() && st.executableReconciliations.Load() == 0 {
		st.executableReleaseOnce.Do(st.ExecutableGen.Release)
	}
}

func (st *requestAuthorityState) withExecutableResolution(ctx context.Context) context.Context {
	if st.ExecutableGen == nil {
		return ctx
	}
	return terminalworkapp.WithExecutableResolution(ctx, st.holdExecutableResolution)
}

func (st *requestAuthorityState) holdExecutableResolution() func() {
	st.executableReconciliations.Add(1)
	return func() {
		st.executableReconciliations.Add(-1)
		st.releaseReconciledExecutable()
	}
}

func (st *requestAuthorityState) settlement(facts []metering.Fact) authority.RequestSettlement {
	return authority.RequestSettlement{
		RequestID: st.RequestID, Handles: st.Decision.Stack.Handles(), Facts: facts, BoundVersions: st.Decision.BoundVersions,
	}
}

func (e *Executor) settleLocalRequestAuthority(ctx context.Context, facts []metering.Fact) error {
	st := requestAuthorityFrom(ctx)
	if e == nil || st == nil || st.Settled || st.Released || st.executableReleaseReady.Load() || st.settleHandoffAccepted {
		return nil
	}
	if st.inheritedOccupancy {
		return e.settleRequestAuthority(ctx, nil)
	}
	coord := e.requestCoordinatorFor(st)
	handled, err := coord.SettleUnpersisted(ctx, st.Decision.Stack, st.settlement(facts))
	if handled && err == nil && len(st.Decision.Stack.UnfinishedSettleProviders()) == 0 {
		return e.settleRequestAuthority(ctx, nil)
	}
	return err
}

func (e *Executor) settleRequestAuthority(ctx context.Context, facts []metering.Fact) error {
	if e == nil {
		return nil
	}
	st := requestAuthorityFrom(ctx)
	if st == nil || st.Settled || st.Released || st.executableReleaseReady.Load() {
		return nil
	}
	if st.inheritedOccupancy {
		st.Settled, st.Released = true, true
		st.releaseBoundExecutable()
		return nil
	}
	coord := e.requestCoordinatorFor(st)
	if coord == nil {
		return nil
	}
	var settleErr error
	if st.settleHandoffAccepted {
		settleErr = terminalworkapp.ErrDurablePending
	} else if err := coord.Settle(ctx, st.Decision.Stack, st.settlement(facts)); err != nil {
		st.settleHandoffAccepted, settleErr = e.acceptSettleDurableIntents(st.withExecutableResolution(ctx), st)
	}
	e.stopLeaseHeartbeat(st)
	if settleErr != nil && !st.settleHandoffAccepted {
		return settleErr
	}

	// Settle does not release concurrency occupancy. Finish that obligation
	// after provider settlement has completed or has an independent owner.
	var leaseDone bool
	var leaseErr error
	if strings.TrimSpace(st.LeaseSetID) != "" {
		leaseDone, leaseErr = e.finishLeaseSetRelease(ctx, st, coord, "settled", "settle_release_failure")
	} else {
		leaseDone, leaseErr = e.settleIndividualLeases(ctx, st, coord)
	}
	if leaseDone {
		st.Settled = settleErr == nil && leaseErr == nil
		st.Released = st.Settled
		st.releaseBoundExecutable()
	}
	return errors.Join(settleErr, leaseErr)
}

func (e *Executor) releaseRequestAuthority(ctx context.Context) error {
	if e == nil {
		return nil
	}
	st := requestAuthorityFrom(ctx)
	if st == nil || st.Settled || st.Released || st.executableReleaseReady.Load() {
		return nil
	}
	if st.inheritedOccupancy {
		st.Released = true
		st.releaseBoundExecutable()
		return nil
	}
	if st.settleHandoffAccepted {
		// A duplicate release may retry occupancy cleanup, but the providers
		// already belong to settlement recovery.
		return e.settleRequestAuthority(ctx, nil)
	}
	coord := e.requestCoordinatorFor(st)
	if coord == nil {
		return nil
	}
	e.stopLeaseHeartbeat(st)
	leaseDone := true
	var leaseErr error
	stack := st.Decision.Stack
	hasLeaseSet := strings.TrimSpace(st.LeaseSetID) != ""
	if hasLeaseSet {
		leaseDone, leaseErr = e.finishLeaseSetRelease(ctx, st, coord, "released", "release_failure")
	}
	if hasLeaseSet || st.individualLeaseCleanupOwned {
		// Compensate independent provider reservations without repeating any
		// lease cleanup owned by the set or the individual-lease worker.
		stack = authoritycoord.CompensationStack{}
		for _, entry := range st.Decision.Stack.Entries() {
			if !entry.IsLease {
				stack.Push(entry)
			}
		}
	}
	fails := coord.Release(ctx, stack)
	if !hasLeaseSet && !st.individualLeaseCleanupOwned {
		var releases []authority.LeaseRelease
		providerFails := fails[:0]
		for _, fail := range fails {
			if fail.IsLease {
				releases = append(releases, authority.LeaseRelease{LeaseID: fail.Handle, RequestID: st.RequestID})
				leaseErr = errors.Join(leaseErr, fail.Err)
			} else {
				providerFails = append(providerFails, fail)
			}
		}
		fails = providerFails
		leaseDone = e.finishIndividualLeaseRelease(st, coord, releases)
	}
	providersDone := true
	var providerErr error
	if len(fails) > 0 {
		providersDone, providerErr = e.acceptReleaseDurableIntents(st.withExecutableResolution(ctx), st, fails)
	}
	if leaseDone && providersDone {
		st.Released = leaseErr == nil && providerErr == nil
		st.releaseBoundExecutable()
	}
	return errors.Join(leaseErr, providerErr)
}

func (e *Executor) settleIndividualLeases(ctx context.Context, st *requestAuthorityState, coord *authoritycoord.RequestCoordinator) (bool, error) {
	if st.individualLeaseCleanupOwned {
		return true, nil
	}
	ids := st.LeaseIDs
	if len(ids) == 0 && st.LeaseID != "" {
		ids = []string{st.LeaseID}
	}
	releases, err := coord.ReleaseLeases(ctx, ids, st.RequestID, "settled")
	return e.finishIndividualLeaseRelease(st, coord, releases), err
}

func (e *Executor) finishIndividualLeaseRelease(st *requestAuthorityState, coord *authoritycoord.RequestCoordinator, releases []authority.LeaseRelease) bool {
	st.individualLeaseCleanupOwned = len(releases) == 0 || e.IndividualLeaseRecovery.take(st, coord, releases)
	return st.individualLeaseCleanupOwned
}

func (e *Executor) finishLeaseSetRelease(ctx context.Context, st *requestAuthorityState, coord *authoritycoord.RequestCoordinator, reason, intentReason string) (bool, error) {
	if st.leaseSetReleaseAccepted {
		return true, terminalworkapp.ErrDurablePending
	}
	err := coord.ReleaseLeaseSet(ctx, st.LeaseSetID, st.LeaseID, st.RequestID, reason)
	if err == nil {
		return true, nil
	}
	if acceptErr := e.acceptLeaseSetReleaseIntent(ctx, st, intentReason); acceptErr != nil {
		return false, errors.Join(err, acceptErr, terminalworkapp.ErrDurableIntentRejected)
	}
	return true, errors.Join(err, terminalworkapp.ErrDurablePending)
}

func (e *Executor) requestCoordinatorFor(st *requestAuthorityState) *authoritycoord.RequestCoordinator {
	if st != nil && st.Coordinator != nil {
		return st.Coordinator
	}
	if st != nil && st.ExecutableGen != nil && st.ExecutableGen.RequestCoord != nil {
		return st.ExecutableGen.RequestCoord
	}
	if e != nil {
		return e.RequestCoordinator
	}
	return nil
}

// leaseCleanupTimeout resolves the one cleanup budget shared by lease-set
// release intents, uncertain marking, and heartbeat renewal. The request-bound
// coordinator override wins, then the existing two-second default.
func (e *Executor) leaseCleanupTimeout(st *requestAuthorityState) time.Duration {
	if coord := e.requestCoordinatorFor(st); coord != nil && coord.CleanupTimeout > 0 {
		return coord.CleanupTimeout
	}
	return defaultAuthorityCleanupTimeout
}

func (e *Executor) acceptSettleDurableIntents(ctx context.Context, st *requestAuthorityState) (bool, error) {
	if st == nil {
		return false, fmt.Errorf("%w: missing request authority state", terminalworkapp.ErrDurableIntentRejected)
	}
	if e == nil || e.TerminalWork == nil {
		return false, fmt.Errorf("%w: terminal work not configured", terminalworkapp.ErrDurableIntentRejected)
	}
	handlesByProvider := handlesByProviderFromStack(st.Decision.Stack)
	providers := st.Decision.Stack.UnfinishedSettleProviders()
	if len(providers) == 0 {
		// Fall back to every provider with handles when tracker has no unfinished set.
		for id := range handlesByProvider {
			providers = append(providers, id)
		}
	}
	if len(providers) == 0 {
		return false, fmt.Errorf("%w: no unfinished settle providers", terminalworkapp.ErrDurableIntentRejected)
	}
	accepted := 0
	for _, providerID := range providers {
		providerID = strings.TrimSpace(providerID)
		if providerID == "" {
			continue
		}
		outcome, err := e.TerminalWork.AcceptSettleFailureWithOwnership(ctx, terminalworkapp.SettleFailureInput{
			RequestID:  st.RequestID,
			AttemptID:  st.AttemptID,
			TraceID:    st.TraceID,
			ProviderID: providerID,
			Handles:    handlesByProvider[providerID],
			Versions:   boundVersionsForProvider(st, providerID),
		})
		if st.acceptsIntentOwnership(outcome, err) {
			accepted++
		}
	}
	return requestDurableAcceptance(accepted, len(providers))
}

func (e *Executor) acceptLeaseSetReleaseIntent(ctx context.Context, st *requestAuthorityState, reason string) error {
	if st == nil {
		return fmt.Errorf("%w: missing request authority state", terminalworkapp.ErrDurableIntentRejected)
	}
	setID := strings.TrimSpace(st.LeaseSetID)
	if setID == "" {
		return fmt.Errorf("%w: missing lease set id", terminalworkapp.ErrDurableIntentRejected)
	}
	if st.leaseSetReleaseAccepted {
		return nil
	}
	if e == nil || e.TerminalWork == nil {
		err := fmt.Errorf("%w: terminal work not configured", terminalworkapp.ErrDurableIntentRejected)
		st.recordLeaseSetReleaseAcceptErr(err)
		return err
	}
	timeout := e.leaseCleanupTimeout(st)
	base := ctx
	if base == nil {
		base = context.Background()
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(base), timeout)
	defer cancel()
	if st.leaseSetReleaseReason == "" {
		st.leaseSetReleaseReason = reason
	}
	accept := e.TerminalWork.AcceptLeaseSetReleaseWithOwnership
	if reason == leaseRenewFailClosedReason {
		accept = e.TerminalWork.TryAcceptLeaseSetReleaseWithOwnership
	}
	outcome, err := accept(st.withExecutableResolution(actx), terminalworkapp.LeaseSetReleaseInput{
		RequestID:  st.RequestID,
		AttemptID:  st.AttemptID,
		TraceID:    st.TraceID,
		LeaseSetID: setID,
		Reason:     st.leaseSetReleaseReason,
		Versions:   boundVersionsForProvider(st, "concurrency"),
	})
	if st.acceptsIntentOwnership(outcome, err) {
		if reason == leaseRenewFailClosedReason {
			e.reportLeaseHeartbeatFailure(ctx, st, err)
		}
		err = nil
	} else if err == nil {
		err = fmt.Errorf("%w: lease set release did not acquire executable ownership", terminalworkapp.ErrDurableIntentRejected)
	}
	st.recordLeaseSetReleaseAcceptErr(err)
	st.leaseSetReleaseAccepted = err == nil
	return err
}

type leaseSetUncertainMarker interface {
	MarkLeaseSetUncertain(ctx context.Context, setID string) error
}

func (e *Executor) markLeaseSetUncertain(ctx context.Context, st *requestAuthorityState) error {
	if st == nil {
		return nil
	}
	setID := strings.TrimSpace(st.LeaseSetID)
	if setID == "" {
		return nil
	}
	coord := e.requestCoordinatorFor(st)
	if coord == nil || coord.Concurrency == nil {
		return nil
	}
	if m, ok := coord.Concurrency.(leaseSetUncertainMarker); ok {
		base := ctx
		if base == nil {
			base = context.Background()
		}
		mctx, cancel := context.WithTimeout(context.WithoutCancel(base), e.leaseCleanupTimeout(st))
		defer cancel()
		return m.MarkLeaseSetUncertain(mctx, setID)
	}
	return nil
}

func (e *Executor) acceptReleaseDurableIntents(ctx context.Context, st *requestAuthorityState, fails []authoritycoord.CompensateFailed) (bool, error) {
	if st == nil {
		return false, fmt.Errorf("%w: missing request authority state", terminalworkapp.ErrDurableIntentRejected)
	}
	if e == nil || e.TerminalWork == nil {
		return false, fmt.Errorf("%w: terminal work not configured", terminalworkapp.ErrDurableIntentRejected)
	}
	accepted := 0
	for _, fail := range fails {
		providerID := strings.TrimSpace(fail.ProviderID)
		if providerID == "" || fail.IsLease {
			continue
		}
		outcome, err := e.TerminalWork.AcceptReleaseFailureWithOwnership(ctx, terminalworkapp.ReleaseFailureInput{
			RequestID:  st.RequestID,
			AttemptID:  st.AttemptID,
			TraceID:    st.TraceID,
			ProviderID: providerID,
			Handle:     fail.Handle,
			Versions:   boundVersionsForProvider(st, providerID),
		})
		if st.acceptsIntentOwnership(outcome, err) {
			accepted++
		}
	}
	return requestDurableAcceptance(accepted, len(fails))
}

func (st *requestAuthorityState) acceptsIntentOwnership(outcome terminalworkapp.IntentOwnership, err error) bool {
	return outcome == terminalworkapp.IntentQueued ||
		err == nil && (st.ExecutableGen == nil || outcome == terminalworkapp.IntentPending || outcome == terminalworkapp.IntentTerminal)
}

func requestDurableAcceptance(accepted, total int) (bool, error) {
	if accepted == 0 {
		return false, terminalworkapp.ErrDurableIntentRejected
	}
	if accepted < total {
		return false, errors.Join(
			terminalworkapp.ErrDurablePending,
			fmt.Errorf("%w: partial durable intent acceptance", terminalworkapp.ErrDurableIntentRejected),
		)
	}
	return true, terminalworkapp.ErrDurablePending
}

func handlesByProviderFromStack(stack authoritycoord.CompensationStack) map[string][]string {
	out := make(map[string][]string)
	for _, e := range stack.Entries() {
		id := strings.TrimSpace(e.ProviderID)
		h := strings.TrimSpace(e.Handle)
		if id == "" || h == "" || e.IsLease {
			continue
		}
		out[id] = append(out[id], h)
	}
	return out
}

func boundVersionsForProvider(st *requestAuthorityState, providerID string) terminalwork.BoundVersions {
	ver := terminalwork.BoundVersions{ProviderID: providerID}
	if st == nil {
		return ver
	}
	if st.ExecutableGen != nil {
		ver.GenerationID = strconv.FormatInt(st.ExecutableGen.ID, 10)
		if v := strings.TrimSpace(st.ExecutableGen.Version); v != "" {
			ver.RatingID = v
		}
		return ver
	}
	for _, ref := range st.Decision.BoundVersions {
		id := strings.TrimSpace(ref.ID)
		if id == "" {
			id = strings.TrimSpace(ref.PolicyID)
		}
		if id == "" {
			continue
		}
		ver.GenerationID = id
		if v := strings.TrimSpace(ref.Version); v != "" {
			ver.RatingID = v
		}
		break
	}
	return ver
}

func mapRequestAuthorityError(err error) error {
	if denial := coordinatorLimitDenial(err, authority.StageRequestAdmit); denial != nil {
		return denial
	}
	var providerID string
	if unavail, ok := errors.AsType[*authoritycoord.UnavailableError](err); ok && unavail != nil {
		providerID = unavail.ProviderID
	} else if denied, ok := err.(*authoritycoord.DeniedError); ok && denied != nil {
		providerID = denied.ProviderID
	}
	if providerID == "concurrency" {
		return aipapi.NewPolicyFailureError(
			"request_authority",
			"",
			"concurrency_unavailable",
			"concurrency_limit",
			"concurrency authority unavailable",
			err,
		)
	}
	return fmt.Errorf("executor: request authority: %w", err)
}

// BuildAuthorityCoordinators wires the optional concurrency provider into a
// request coordinator. Descriptor-bound request and attempt registrations are
// attached by composition.
func BuildAuthorityCoordinators(concurrency authority.ConcurrencyProvider) (*authoritycoord.RequestCoordinator, *authoritycoord.AttemptCoordinator) {
	if concurrency == nil {
		return nil, nil
	}
	return &authoritycoord.RequestCoordinator{Concurrency: concurrency}, nil
}
