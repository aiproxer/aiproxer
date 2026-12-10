package runtime

import (
	"context"
	"crypto/rand"
	"encoding/json"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/workspace"
)

type (
	prefixWireKey     struct{}
	prefixWireRequest struct {
		owner   *prefixReuseRequest
		id      prefixreuse.RequestID
		session aipapi.SessionRef
	}
)

// PrefixReuseWireEligible reports this executor's frozen strict
// decoder-resume eligibility. A composition below it may still hold a
// post-decode-only derived store; the frontend must not attempt wire
// decoder resume for it.
func (e *Executor) PrefixReuseWireEligible() bool {
	return e != nil && e.prefixReuseEligible
}

// NewPrefixReuseStore binds storage callbacks to this immutable executor and the
// host's live request-generation predicate. Bearer carriers remain request-local.
func (e *Executor) NewPrefixReuseStore(b *prefixreuse.Budget, cfg prefixreuse.Config, active func(context.Context) bool) (*prefixreuse.Store, func(context.Context, string, string, aipapi.SessionRef, string) (context.Context, prefixreuse.ProbeInput, bool), error) {
	if !e.prefixReuseDerivedEligible {
		return nil, nil, nil
	}
	current := func(ctx context.Context, in prefixreuse.ProbeInput) (*prefixWireRequest, bool) {
		w, _ := ctx.Value(prefixWireKey{}).(*prefixWireRequest)
		return w, w != nil && w.owner.e == e && w.id == in.Request && active(ctx)
	}
	probe := func(ctx context.Context, in prefixreuse.ProbeInput) (prefixreuse.ScopeProof, bool) {
		w, ok := current(ctx, in)
		if !ok {
			return prefixreuse.ScopeProof{}, false
		}
		// Strict compositions keep the pre-decode proof first, with the
		// post-decode actual scope as fallback. Derived-only compositions
		// must never authorize from wire hints: only the actual scope
		// confirmed by the normal Begin/route barrier may probe.
		var p prefixScopeProof
		var proven bool
		if e.prefixReuseEligible {
			p, proven = w.owner.probe(ctx, w.session, w.owner.selector)
		}
		if !proven {
			p, proven = w.owner.probeActual(ctx)
		}
		if !proven {
			return prefixreuse.ScopeProof{}, false
		}
		return prefixreuse.ScopeProof{Request: w.id, Generation: cfg.Generation, Scope: p.key.storageScope(cfg.Generation), Deadline: p.deadline}, true
	}
	confirm := func(ctx context.Context, binding prefixreuse.CandidateBinding) (prefixreuse.TurnReceipt, bool) {
		w, ok := current(ctx, prefixreuse.ProbeInput{Request: binding.Request})
		if !ok || binding.Generation != cfg.Generation {
			return prefixreuse.TurnReceipt{}, false
		}
		// Recheck the current resume bearer on resumed turns, without keeping it in r.
		if w.session.ResumeToken != "" {
			s, p, ok := e.resolveRequestScope(ctx)
			if !ok {
				return prefixreuse.TurnReceipt{}, false
			}
			in := e.secureSessionBeginInput(SecureSessionPrepInput{Session: w.session, ContinuityKey: w.session.ContinuityKey}, p, s, workspace.WorkspaceView{}, e.now())
			if _, ok := e.SecureSession.CheckResumeEligibility(ctx, in); !ok {
				return prefixreuse.TurnReceipt{}, false
			}
		}
		receipt, ok := w.owner.takeReceipt(ctx)
		if !ok {
			return prefixreuse.TurnReceipt{}, false
		}
		return prefixreuse.TurnReceipt{Binding: binding, Scope: receipt.key.storageScope(cfg.Generation), Deadline: receipt.deadline}, true
	}
	alive := func(ctx context.Context, s prefixreuse.Scope) bool {
		rec, err := e.SecureSession.LoadByALegID(ctx, s.ALegID)
		return err == nil && rec.ResumeEligible && !rec.Status.IsQuarantined()
	}
	store, err := prefixreuse.NewStore(b, cfg, probe, confirm, alive)
	if err != nil || store == nil {
		return store, nil, err
	}
	bind := func(ctx context.Context, frontend, operation string, s aipapi.SessionRef, selector string) (context.Context, prefixreuse.ProbeInput, bool) {
		if !active(ctx) || !e.prefixReuseDerivedEligible {
			return ctx, prefixreuse.ProbeInput{}, false
		}
		var id prefixreuse.RequestID
		if _, err := rand.Read(id[:]); err != nil {
			return ctx, prefixreuse.ProbeInput{}, false
		}
		r, bound := e.newPrefixReuseRequest(ctx, frontend, operation, s, selector)
		r.store, r.probeInput = store, prefixreuse.ProbeInput{Request: id}
		bound = context.WithValue(bound, prefixWireKey{}, &prefixWireRequest{owner: r, id: id, session: s})
		// Continuity watermark reuse acquires its memo lazily at the
		// post-open boundary; attaching the lookup authorizes nothing.
		bound = blobread.WithWatermarkMemoLookup(bound, &prefixLazyWatermarkMemoLookup{r: r})
		// Production collectors register at actual consumer invocations
		// under this request; the frontend harvests them at publish time
		// and attaches the values to its single decoded candidate.
		bound = prefixreuse.WithDerivedItemsSource(bound, r)
		bound = blobread.WithWatermarkCollectorRegistry(bound, r)
		return bound, prefixreuse.ProbeInput{Request: id}, true
	}
	return store, bind, nil
}

func (k prefixScopeKey) storageScope(generation uint64) prefixreuse.Scope {
	// Every field of prefixScopeKey participates, with exact unambiguous serialization.
	b, _ := json.Marshal([]any{generation, k.frontend, k.operation, k.owner, k.origin, k.subject, k.session, k.aleg, k.selector, k.wireModel, k.backend, k.model, k.nativeModel, k.revision, k.modelView, k.registry, k.catalog})
	return prefixreuse.Scope{Key: string(b), ALegID: k.aleg}
}
