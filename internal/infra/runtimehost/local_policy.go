package runtimehost

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/configreload"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/infra/configsource"
	"github.com/aiproxer/aiproxer/pkg/aipruntime/hostadmission"
	sdkreload "github.com/aiproxer/aiproxer/pkg/aipsdk/configreload"
	"gopkg.in/yaml.v3"
)

const processPolicyReason = "process_policy"

type attemptKind uint8

const (
	fixedFile attemptKind = iota + 1
	fileAtomicNoop
	fileValidated
	policyAPI
)

// Private proof produced by the admitted runner, never by an SDK trigger.
type attemptProof struct {
	kind   attemptKind
	id     int64
	source *configsource.ActiveSourceVersion
}

func (p attemptProof) matches(kind attemptKind, id int64, source *configsource.ActiveSourceVersion) bool {
	return id > 0 && p.kind == kind && p.id == id && (p.source == nil && source == nil || sameActiveSource(p.source, source))
}

func sameNonPolicyConfig(a, b *config.EffectiveConfig) (bool, error) {
	if a == nil || b == nil || a.Config == nil || b.Config == nil {
		return false, nil
	}
	aTyped, aOpaque, err := nonPolicyConfigParts(a.Config)
	if err != nil {
		return false, err
	}
	bTyped, bOpaque, err := nonPolicyConfigParts(b.Config)
	return err == nil && bytes.Equal(aTyped, bTyped) && slices.EqualFunc(aOpaque, bOpaque, configreload.OpaqueNodeEqual), err
}

func nonPolicyConfigParts(c *config.Config) ([]byte, []*yaml.Node, error) {
	typed := *c
	opaque := []*yaml.Node{&c.NativeAPIs, &c.HostAdmission}
	typed.NativeAPIs, typed.HostAdmission, typed.RuntimePolicy = yaml.Node{}, yaml.Node{}, yaml.Node{}
	for _, group := range []*[]config.PluginConfig{&typed.Plugins.Frontends, &typed.Plugins.Backends, &typed.Plugins.Features} {
		rows := slices.Clone(*group)
		for i := range rows {
			opaque = append(opaque, &(*group)[i].Config)
			rows[i].Config = yaml.Node{}
		}
		*group = rows
	}
	raw, err := yaml.Marshal(&typed)
	return raw, opaque, err
}

func (r *attemptRunner) policyFailure(res *sdkreload.Result, err error) attemptOutcome {
	if r.canceled(err) {
		return failOutcome(res, sdkreload.ResultCanceled, configreload.StageShutdown)
	}
	if rejection, ok := errors.AsType[*hostadmission.PolicyRejection](err); ok && safePolicyReason(rejection.Reason) &&
		(rejection.Category == sdkreload.ResultInvalid || rejection.Category == sdkreload.ResultRestartRequired) {
		return failOutcome(res, rejection.Category, rejection.Reason)
	}
	return failOutcome(res, sdkreload.ResultInvalid, configreload.StagePrepare)
}

func safePolicyReason(s string) bool {
	if len(s) == 0 || len(s) > 64 || looksLikeSecretText(s) {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && c != '_' {
			return false
		}
	}
	return true
}

func (r *attemptRunner) bindingCurrent(ctx context.Context) bool {
	b, ok := BindingFromContext(ctx)
	g := r.mgr.Active()
	return ok && g != nil && b.lease.gen == g
}

func (r *attemptRunner) prepareFilePolicy(ctx context.Context, in attemptInput, res *sdkreload.Result, proof attemptProof, eff *config.EffectiveConfig, src *configsource.ActiveSourceVersion, owner *configsource.SourceOwnerSlot, borrow *configsource.SourceBorrow) (attemptOutcome, bool) {
	stageCtx, end := r.beginStage(ctx, configreload.StagePrepare)
	commit, err := r.preparePolicy(stageCtx, eff.Config.RuntimePolicy)
	if err != nil {
		out := r.policyFailure(res, err)
		end(string(out.Result.Category))
		return out, true
	}
	same, err := sameNonPolicyConfig(in.ActiveEffective, eff)
	if err != nil {
		end(string(sdkreload.ResultInternalFailed))
		return failOutcome(res, sdkreload.ResultInternalFailed, configreload.StagePrepare), true
	}
	if commit != nil && !same {
		end(string(sdkreload.ResultInvalid))
		return failOutcome(res, sdkreload.ResultInvalid, "policy_mixed_reload"), true
	}
	end("ok")
	if !same {
		return attemptOutcome{}, false
	}
	if src.HandleIdentity.Platform == "linux" {
		if err := borrow.ValidateBaseline(src); err != nil {
			return failFromLoadErr(res, err), true
		}
	}
	borrow.Release()
	return r.commitLocal(ctx, in, res, proof, eff, src, owner, commit), true
}

func (r *attemptRunner) runPolicyCommand(ctx context.Context, in attemptInput, res *sdkreload.Result, proof attemptProof) attemptOutcome {
	if !r.bindingCurrent(ctx) {
		return failOutcome(res, sdkreload.ResultInvalid, "policy_stale_authorization")
	}
	stageCtx, end := r.beginStage(ctx, configreload.StagePrepare)
	commit, err := in.command(stageCtx)
	if err != nil {
		out := r.policyFailure(res, err)
		end(string(out.Result.Category))
		return out
	}
	end("ok")
	return r.commitLocal(ctx, in, res, proof, nil, nil, nil, commit)
}

// commitLocal borrows the same publication permit as generation acceptance.
// Only the source handoff and infallible local Store run inside the fence.
func (r *attemptRunner) commitLocal(ctx context.Context, in attemptInput, res *sdkreload.Result, proof attemptProof, eff *config.EffectiveConfig, src *configsource.ActiveSourceVersion, owner *configsource.SourceOwnerSlot, commit func()) attemptOutcome {
	stageCtx, end := r.beginStage(ctx, configreload.StagePublish)
	out := r.withLocalFence(stageCtx, in, res, proof, eff, src, owner, commit)
	_ = safety.Call(safety.BoundaryWorker, "process_policy_completion", func() error {
		if out.AdoptionReceipt != nil {
			_ = out.AdoptionReceipt.closeDisplaced(context.Background())
		}
		end(string(out.Result.Category))
		return nil
	})
	return out
}

func (r *attemptRunner) withLocalFence(ctx context.Context, in attemptInput, res *sdkreload.Result, proof attemptProof, eff *config.EffectiveConfig, src *configsource.ActiveSourceVersion, owner *configsource.SourceOwnerSlot, commit func()) attemptOutcome {
	cancel := func() attemptOutcome { return failOutcome(res, sdkreload.ResultCanceled, configreload.StageShutdown) }
	if in.lease == nil || r.gate == nil || r.mgr.publicationGate.Acquire(ctx, 1) != nil {
		return cancel()
	}
	defer r.mgr.publicationGate.Release(1)
	r.gate.mu.Lock()
	defer r.gate.mu.Unlock()
	r.mgr.mu.Lock()
	defer r.mgr.mu.Unlock()
	if r.gate.shutdown || r.gate.active != in.lease || r.mgr.shuttingDown.Load() || ctx.Err() != nil {
		return cancel()
	}
	active := r.mgr.active.Load()
	if active == nil || active.ID() != in.ActiveGeneration || r.mgr.pending != nil {
		if proof.kind == policyAPI {
			return failOutcome(res, sdkreload.ResultInvalid, "policy_stale_authorization")
		}
		return failOutcome(res, sdkreload.ResultInternalFailed, configreload.StagePrepare)
	}
	if proof.kind == policyAPI && !r.bindingCurrent(ctx) {
		return failOutcome(res, sdkreload.ResultInvalid, "policy_stale_authorization")
	}
	if proof.kind == policyAPI && commit == nil {
		return failOutcome(res, sdkreload.ResultNoop, configreload.StageNoop)
	}
	res.Category, res.ReasonCategory, res.PreviousGeneration = sdkreload.ResultPublished, processPolicyReason, in.ActiveGeneration
	if proof.kind == policyAPI {
		commit()
		return attemptOutcome{Result: *res}
	}
	receipt := &sourceAdoptionReceipt{proof: proof}
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	if !r.state.adoptSourceLocked(eff, src, owner, *res, receipt) {
		return failOutcome(res, sdkreload.ResultInternalFailed, configreload.StagePrepare)
	}
	if commit != nil {
		commit()
	}
	return attemptOutcome{Result: *res, EffectiveUpdate: eff, SourceUpdate: src, AdoptionReceipt: receipt}
}
