package runtimehost

import (
	"context"
	"errors"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/configreload"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/infra/configsource"
	"github.com/aiproxer/aiproxer/pkg/aipruntime/hostadmission"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
)

// attemptInput is the immutable snapshot Coordinator supplies for one admitted attempt.
type attemptInput struct {
	Trigger          sdkreload.Trigger
	AttemptID        int64
	ActiveGeneration int64
	ActiveEffective  *config.EffectiveConfig
	ActiveSource     *configsource.ActiveSourceVersion
	lease            *attemptLease
	command          func(context.Context) (func(), error)
}

// attemptOutcome is the immutable result of one attemptRunner.Run transaction.
type attemptOutcome struct {
	Result          sdkreload.Result
	proof           attemptProof
	EffectiveUpdate *config.EffectiveConfig
	SourceUpdate    *configsource.ActiveSourceVersion
	SourceOwnerSlot *configsource.SourceOwnerSlot
	AdoptionReceipt *sourceAdoptionReceipt
	Pending         *publicationReservation
	endAttempt      func(sdkreload.Result)
}

func (o attemptOutcome) resolved(outcome PublicationOutcome) attemptOutcome {
	o.Pending = nil
	switch outcome {
	case PublicationCommitted:
		o.Result.Category = sdkreload.ResultPublished
		o.Result.ReasonCategory = configreload.StagePublish
		o.Result.ActiveGeneration = o.AdoptionReceipt.published.ActiveGeneration
	default:
		o.EffectiveUpdate, o.SourceUpdate, o.AdoptionReceipt = nil, nil, nil
		if outcome == PublicationRolledBack {
			o.Result.ReasonCategory = "publication-unavailable"
		}
	}
	return o
}

type attemptRunnerDeps struct {
	Source        StableConfigSource
	Loader        EffectiveLoader
	Classify      func(active, candidate *config.EffectiveConfig) ([]configreload.SafeChange, error)
	Compile       CandidateCompiler
	Manager       *Manager
	Observer      *ReloadObserver
	Gate          *attemptGate
	State         *ReloadState
	PreparePolicy hostadmission.PreparePolicy
}

// attemptRunner exclusively owns one admitted reload attempt transaction.
type attemptRunner struct {
	source        StableConfigSource
	loader        EffectiveLoader
	classify      func(active, candidate *config.EffectiveConfig) ([]configreload.SafeChange, error)
	compile       CandidateCompiler
	mgr           *Manager
	observer      *ReloadObserver
	gate          *attemptGate
	state         *ReloadState
	preparePolicy hostadmission.PreparePolicy
}

func newAttemptRunner(deps attemptRunnerDeps) *attemptRunner {
	classify := deps.Classify
	if classify == nil {
		classify = configreload.ClassifyEffective
	}
	return &attemptRunner{
		source: deps.Source, loader: deps.Loader, classify: classify,
		compile: deps.Compile, mgr: deps.Manager, observer: deps.Observer,
		gate: deps.Gate, state: deps.State, preparePolicy: deps.PreparePolicy,
	}
}

func (r *attemptRunner) isShuttingDown() bool {
	if r == nil {
		return true
	}
	if r.gate != nil && r.gate.shuttingDown() {
		return true
	}
	return r.mgr != nil && r.mgr.ShuttingDown()
}

func (r *attemptRunner) activeGenerationID() int64 {
	if r == nil || r.mgr == nil {
		return 0
	}
	if g := r.mgr.Active(); g != nil {
		return g.ID()
	}
	return 0
}

func (r *attemptRunner) beginStage(ctx context.Context, stage string) (context.Context, func(string)) {
	if r.observer != nil {
		return r.observer.BeginStage(ctx, stage)
	}
	return ctx, func(string) {}
}

func failOutcome(res *sdkreload.Result, cat sdkreload.ResultCategory, reason string) attemptOutcome {
	res.Category = cat
	res.ReasonCategory = reason
	return attemptOutcome{Result: *res}
}

func failFromLoadErr(res *sdkreload.Result, err error) attemptOutcome {
	cat, reason := configreload.MapLoadFailure(err)
	if srcCat, ok := configsource.CategoryOf(err); ok {
		cat, reason = configreload.MapLoadCategory(string(srcCat))
	}
	return failOutcome(res, cat, reason)
}

func restartRequiredOutcome(res *sdkreload.Result, stage string, rr *configreload.RestartRequiredError) attemptOutcome {
	res.Category = sdkreload.ResultRestartRequired
	res.ReasonCategory = stage
	if rr != nil {
		res.RestartFields = append([]string(nil), rr.RestartRequiredFields...)
		res.RestartFieldCount = rr.TotalBlocked
	}
	return attemptOutcome{Result: *res}
}

func (r *attemptRunner) canceled(err error) bool {
	return r.isShuttingDown() || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// Run executes exactly one admitted attempt transaction and returns an immutable outcome.
func (r *attemptRunner) Run(ctx context.Context, in attemptInput) (out attemptOutcome) {
	res := sdkreload.Result{AttemptID: in.AttemptID, ActiveGeneration: in.ActiveGeneration}
	proof := attemptProof{kind: fixedFile, id: in.AttemptID}
	if in.command != nil {
		proof.kind = policyAPI
	}
	endAttempt := func(sdkreload.Result) {}
	if r.observer != nil {
		ctx, endAttempt = r.observer.BeginAttempt(ctx, in.Trigger, in.AttemptID, in.ActiveGeneration)
	}

	var gen *Generation
	var candidateSnapshot *configsource.SourceSnapshot
	var pendingSourceOwner *configsource.SourceOwnerSlot
	var sourceBorrow *configsource.SourceBorrow
	var publication attemptOutcome
	defer func() {
		if recover() != nil {
			if receipt := publication.AdoptionReceipt; receipt != nil && receipt.adopted {
				out = publication.resolved(PublicationCommitted)
			} else {
				out = attemptOutcome{Result: sdkreload.Result{
					Category: sdkreload.ResultInternalFailed, AttemptID: in.AttemptID,
					ActiveGeneration: r.activeGenerationID(), ReasonCategory: configreload.StagePanic,
				}}
			}
		}
		if gen != nil {
			_ = r.mgr.discardCandidate(gen)
		}
		sourceBorrow.Release()
		r.closeSourceOwner(pendingSourceOwner)
		r.closeSourceSnapshot(candidateSnapshot)
		out.proof = proof
		if out.Result.AttemptID == 0 {
			out.Result.AttemptID = in.AttemptID
		}
		if out.Result.ActiveGeneration == 0 {
			out.Result.ActiveGeneration = r.activeGenerationID()
		}
		if out.Pending == nil {
			endAttempt(out.Result)
		}
	}()

	cancelOut := func() attemptOutcome {
		return failOutcome(&res, sdkreload.ResultCanceled, configreload.StageShutdown)
	}
	if r.isShuttingDown() || ctx.Err() != nil {
		out = cancelOut()
		return out
	}

	if in.command != nil {
		return r.runPolicyCommand(ctx, in, &res, proof)
	}
	activeSrc := cloneActiveSource(in.ActiveSource)
	stageCtx, endStage := r.beginStage(ctx, configreload.StageRead)
	snap, atomicRes, err := r.source.ReadStable(stageCtx, activeSrc)
	if err != nil {
		if configsource.IsSourceCleanupError(err) {
			r.observeSourceCleanupFailure()
		}
		if r.canceled(err) {
			out = cancelOut()
		} else {
			out = failFromLoadErr(&res, err)
		}
		endStage(string(out.Result.Category))
		return out
	}
	candidateSnapshot = &snap
	snap.SetCleanupObserver(r.sourceCleanupObserver())
	endStage("ok")
	if atomicRes == configsource.AtomicNoop {
		if r.isShuttingDown() || ctx.Err() != nil {
			return cancelOut()
		}
		proof.kind, proof.source = fileAtomicNoop, activeSrc
		out = failOutcome(&res, sdkreload.ResultNoop, configreload.StageNoop)
		return out
	}

	stageCtx, endStage = r.beginStage(ctx, configreload.StageLoad)
	eff, err := r.loader.LoadEffective(stageCtx, snap.Bytes)
	if err != nil {
		if r.canceled(err) {
			out = cancelOut()
		} else {
			out = failFromLoadErr(&res, err)
		}
		endStage(string(out.Result.Category))
		return out
	}
	endStage("ok")

	srcUpdate, sourceOwner := snap.TakeBaseline()
	candidateSnapshot = nil
	pendingSourceOwner = sourceOwner
	if srcUpdate == nil || sourceOwner == nil || r.state == nil || !sourceOwner.ValidFor(srcUpdate) {
		out = failOutcome(&res, sdkreload.ResultInternalFailed, configreload.StagePrepare)
		return out
	}
	sourceBorrow, err = srcUpdate.Borrow()
	if err != nil {
		out = failFromLoadErr(&res, err)
		return out
	}
	if srcUpdate.HandleIdentity.Platform == "linux" {
		if err = sourceBorrow.ValidateBaseline(srcUpdate); err != nil {
			out = failFromLoadErr(&res, err)
			return out
		}
	}
	proof.kind, proof.source = fileValidated, cloneActiveSource(srcUpdate)
	activeEff := in.ActiveEffective
	if activeEff != nil && activeEff.Identity.PrivateDigest == eff.Identity.PrivateDigest {
		// Advance source baseline without publishing (req 2.9).
		res.Category = sdkreload.ResultNoop
		res.ReasonCategory = configreload.StageNoop
		out = attemptOutcome{Result: res, SourceUpdate: srcUpdate, SourceOwnerSlot: sourceOwner}
		pendingSourceOwner = nil
		return out
	}

	if activeEff != nil {
		_, endStage = r.beginStage(ctx, configreload.StageClassify)
		_, err := r.classify(activeEff, eff)
		if err != nil {
			if rr, ok := errors.AsType[*configreload.RestartRequiredError](err); ok {
				out = restartRequiredOutcome(&res, configreload.StageClassify, rr)
				endStage(string(res.Category))
				return out
			}
			out = failOutcome(&res, sdkreload.ResultInvalid, configreload.StageClassify)
			endStage(string(out.Result.Category))
			return out
		}
		endStage("ok")
	}

	if r.preparePolicy != nil && eff.Config.RuntimePolicyConfigured() {
		if local, handled := r.prepareFilePolicy(ctx, in, &res, proof, eff, srcUpdate, sourceOwner, sourceBorrow); handled {
			return local
		}
	}
	if r.isShuttingDown() {
		out = cancelOut()
		return out
	}
	if err := r.mgr.retryDiscardedCandidates(ctx); err != nil {
		if r.isShuttingDown() || ctx.Err() != nil {
			return cancelOut()
		}
		return failOutcome(&res, sdkreload.ResultRetentionBlocked, configreload.StageRetention)
	}

	liveKinds := r.collectLiveFactoryKinds()
	stageCtx, endStage = r.beginStage(ctx, configreload.StageCompile)
	plane, compileErr := r.compileIsolated(stageCtx, eff.Config, liveKinds)
	if plane != nil {
		label := string(in.Trigger.Kind)
		if label == "" {
			label = "reload"
		}
		gen = r.mgr.PrepareRequestPlane(label, plane)
	}
	if compileErr != nil {
		if rr, ok := errors.AsType[*configreload.RestartRequiredError](compileErr); ok {
			out = restartRequiredOutcome(&res, configreload.StageCompile, rr)
			endStage(string(res.Category))
			return out
		}
		switch {
		case r.canceled(compileErr):
			out = cancelOut()
		case errors.Is(compileErr, errCompilePanic):
			out = failOutcome(&res, sdkreload.ResultInternalFailed, configreload.StagePanic)
		default:
			out = failOutcome(&res, sdkreload.ResultPreparationFailed, configreload.StageCompile)
		}
		endStage(string(out.Result.Category))
		return out
	}
	endStage("ok")
	if plane == nil {
		out = failOutcome(&res, sdkreload.ResultPreparationFailed, configreload.StageCompile)
		return out
	}

	if r.isShuttingDown() || ctx.Err() != nil {
		out = cancelOut()
		return out
	}

	_, endStage = r.beginStage(ctx, configreload.StagePrepare)
	gen.SetMetaHints(MetaHints{
		PublicFingerprint: eff.Identity.PublicFingerprint,
		TriggerKind:       string(in.Trigger.Kind),
		LoadedAt:          eff.LoadedAt,
	})
	endStage("ok")

	if r.isShuttingDown() {
		out = cancelOut()
		return out
	}

	stageCtx, endStage = r.beginStage(ctx, configreload.StagePublish)
	res.Category = sdkreload.ResultPublished
	res.PreviousGeneration = in.ActiveGeneration
	res.ReasonCategory = configreload.StagePublish
	receipt := &sourceAdoptionReceipt{proof: proof}
	publication = attemptOutcome{Result: res, proof: proof, EffectiveUpdate: eff, SourceUpdate: srcUpdate, AdoptionReceipt: receipt}
	candidate, published := gen, res
	// The owner retains the source pin; synchronous rollback must not wait on our borrow.
	sourceBorrow.Release()
	gen, pendingSourceOwner = nil, nil
	postPublish, pending, publishErr := r.mgr.commitPublish(stageCtx, candidate, func(outcome PublicationOutcome) {
		if outcome != PublicationCommitted {
			r.closeSourceOwner(sourceOwner)
			return
		}
		published.ActiveGeneration = candidate.ID()
		if !r.state.adoptPublishedSource(eff, srcUpdate, sourceOwner, published, receipt) {
			r.closeSourceOwner(sourceOwner)
			return
		}
		_ = receipt.closeDisplaced(context.Background())
	})
	if pending != nil {
		publication.Pending = pending
		publication.Result.Category = sdkreload.ResultPreparationFailed
		publication.Result.ReasonCategory = "publication-unknown"
		publication.endAttempt = func(result sdkreload.Result) {
			endStage(string(result.Category))
			endAttempt(result)
		}
		return publication
	}
	if publishErr != nil {
		switch {
		case errors.Is(publishErr, ErrRetentionBlocked):
			res.Category = sdkreload.ResultRetentionBlocked
			res.ReasonCategory = configreload.StageRetention
		case errors.Is(publishErr, ErrPublicationUnavailable):
			res.Category = sdkreload.ResultPreparationFailed
			res.ReasonCategory = "publication-unavailable"
		case errors.Is(publishErr, ErrHostShuttingDown) || r.canceled(publishErr):
			res.Category = sdkreload.ResultCanceled
			res.ReasonCategory = configreload.StageShutdown
		default:
			res.Category = sdkreload.ResultPreparationFailed
			res.ReasonCategory = configreload.StagePublish
		}
		res.ActiveGeneration = r.activeGenerationID()
		endStage(string(res.Category))
		out = attemptOutcome{Result: res}
		return out
	}
	postPublish.run()
	endStage(string(sdkreload.ResultPublished))
	return publication.resolved(PublicationCommitted)
}

func (r *attemptRunner) closeSourceOwner(slot *configsource.SourceOwnerSlot) {
	if slot != nil {
		_ = slot.Close(context.Background())
	}
}

func (r *attemptRunner) closeSourceSnapshot(snapshot *configsource.SourceSnapshot) {
	if snapshot != nil {
		_ = snapshot.Close(context.Background())
	}
}

func (r *attemptRunner) sourceCleanupObserver() func(error) {
	if r == nil || r.observer == nil {
		return nil
	}
	return func(error) {
		r.observer.ObserveLifecycle(context.Background(), "cleanup", string(LifecycleOutcomeCleanupFailed), 0)
	}
}

func (r *attemptRunner) observeSourceCleanupFailure() {
	if r == nil || r.observer == nil {
		return
	}
	r.observer.ObserveLifecycle(context.Background(), "cleanup", string(LifecycleOutcomeCleanupFailed), 0)
}

func (r *attemptRunner) collectLiveFactoryKinds() map[string]int {
	if r == nil || r.mgr == nil {
		return nil
	}
	out := make(map[string]int)
	add := func(g *Generation) {
		if g == nil {
			return
		}
		plane := g.RequestPlane()
		counter, ok := plane.(BackendFactoryKindCounter)
		if !ok || counter == nil {
			return
		}
		for k, n := range counter.BackendFactoryKindCounts() {
			if k == "" || n <= 0 {
				continue
			}
			out[k] += n
		}
	}
	add(r.mgr.Active())
	for _, g := range r.mgr.SnapshotRetained() {
		add(g)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

var errCompilePanic = errors.New("runtimehost: candidate compile panic")

func (r *attemptRunner) compileIsolated(ctx context.Context, cfg *config.Config, liveKinds map[string]int) (plane PublishedRequestPlane, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = errors.Join(errCompilePanic, safety.Capture(safety.BoundaryWorker, "compile_candidate", recovered))
		}
	}()
	return r.compile.Compile(ctx, cfg, liveKinds)
}
