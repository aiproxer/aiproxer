package runtime

import (
	"context"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/interleavedstate"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

func continuationSurfaceForAttempt(
	call aipapi.Call,
	cand routing.AttemptCandidate,
	replay aipapi.ReasoningReplaySupport,
	dialect aipapi.DialectSupport,
) routing.ContinuationSurface {
	surface := routing.ContinuationSurface{
		CandidateKey: strings.TrimSpace(cand.Key),
		BackendID:    strings.TrimSpace(cand.Primary.Backend),
		Model:        strings.TrimSpace(cand.Primary.Model),
	}
	requirements := aipapi.DeriveProtocolRequirements(call)
	surface.ReasoningDialects = continuationReasoningDialects(requirements, replay, dialect)
	// An interleaved turn can surface output from both a thinker and an
	// executor candidate. A single Lineage pin cannot represent both
	// candidates, so its surface stays portable; the stored trajectory still
	// carries the per-item replay requirements for the next turn.
	if cand.InterleavedRole != interleavedstate.RoleNone {
		return surface
	}
	if !continuationRequirementsProviderBound(call, requirements) {
		return surface
	}
	surface.ProviderBound = true
	surface.NativeRequirements = continuationNativeRequirements(requirements, surface.BackendID, surface.Model, replay, dialect)
	return surface
}

func continuationReasoningDialects(
	reqs aipapi.ProtocolRequirements,
	replay aipapi.ReasoningReplaySupport,
	dialect aipapi.DialectSupport,
) []aipapi.ReasoningDialect {
	var out []aipapi.ReasoningDialect
	for _, d := range reqs.ReasoningDialects {
		out = append(out, aipapi.ReasoningDialect(d.Dialect))
	}
	out = append(out, replay.Dialects...)
	for _, d := range dialect.ReasoningDialects {
		out = append(out, aipapi.ReasoningDialect(d.Dialect))
	}
	return aipapi.NormalizeReasoningDialects(out)
}

func continuationRequirementsProviderBound(
	call aipapi.Call,
	reqs aipapi.ProtocolRequirements,
) bool {
	if slices.Contains(reqs.Capabilities, aipapi.CapabilityReasoningReplay) ||
		slices.Contains(reqs.Capabilities, aipapi.CapabilityCompaction) ||
		slices.Contains(reqs.Capabilities, aipapi.CapabilityOpaqueExtensions) ||
		slices.Contains(reqs.Capabilities, aipapi.CapabilityItemReferences) ||
		slices.Contains(reqs.Capabilities, aipapi.CapabilityAssistantMediaRefs) {
		return true
	}
	if len(reqs.ReasoningDialects) > 0 || len(reqs.CompactionDialects) > 0 || len(reqs.ItemDialects) > 0 {
		return true
	}
	return callHasProviderNativeState(call)
}

func callHasProviderNativeState(call aipapi.Call) bool {
	for _, item := range aipapi.NormalizedItems(call) {
		if item.ToolCall != nil && strings.TrimSpace(item.ToolCall.ProviderItemID) != "" {
			return true
		}
		if item.ToolResult != nil && strings.TrimSpace(item.ToolResult.ProviderItemID) != "" {
			return true
		}
		if item.Reasoning != nil && item.Reasoning.Reasoning != nil {
			rp := item.Reasoning.Reasoning
			if strings.TrimSpace(rp.Signature) != "" || len(rp.Opaque) > 0 || len(rp.EncryptedContent) > 0 || rp.EncryptedContentPresent {
				return true
			}
		}
		for _, part := range item.Content {
			if part.Kind == aipapi.ContentPartReasoning && part.Reasoning != nil {
				rp := part.Reasoning
				if strings.TrimSpace(rp.Signature) != "" || len(rp.Opaque) > 0 || len(rp.EncryptedContent) > 0 || rp.EncryptedContentPresent {
					return true
				}
			}
		}
		if item.ToolResult != nil {
			for _, part := range item.ToolResult.Parts {
				if part.Kind == aipapi.ContentPartReasoning && part.Reasoning != nil {
					rp := part.Reasoning
					if strings.TrimSpace(rp.Signature) != "" || len(rp.Opaque) > 0 || len(rp.EncryptedContent) > 0 || rp.EncryptedContentPresent {
						return true
					}
				}
			}
		}
	}
	return false
}

func continuationNativeRequirements(
	reqs aipapi.ProtocolRequirements,
	backendID, model string,
	replay aipapi.ReasoningReplaySupport,
	dialect aipapi.DialectSupport,
) []aipcont.NativeRequirement {
	var out []aipcont.NativeRequirement
	add := func(kind, dialectID, implementor string) {
		out = append(out, aipcont.NativeRequirement{
			BackendID:   strings.TrimSpace(backendID),
			Model:       strings.TrimSpace(model),
			Kind:        strings.TrimSpace(kind),
			Dialect:     strings.TrimSpace(dialectID),
			Implementor: strings.TrimSpace(implementor),
		})
	}
	for _, d := range reqs.ReasoningDialects {
		impl := d.Implementor
		if impl == "" {
			impl = continuationDialectImplementor("reasoning", d.Dialect, dialect)
		}
		add("reasoning", d.Dialect, impl)
	}
	for _, d := range reqs.CompactionDialects {
		impl := d.Implementor
		if impl == "" {
			impl = continuationDialectImplementor("compaction", d.Dialect, dialect)
		}
		add("compaction", d.Dialect, impl)
	}
	if slices.Contains(reqs.Capabilities, aipapi.CapabilityOpaqueExtensions) {
		for _, ext := range reqs.ExtensionTypes {
			add("extension", ext.Type, ext.Implementor)
		}
	}
	if slices.Contains(reqs.Capabilities, aipapi.CapabilityItemReferences) {
		add("item_reference", "item_reference", "")
	}
	if slices.Contains(reqs.Capabilities, aipapi.CapabilityAssistantMediaRefs) {
		add("assistant_media_ref", "", "")
	}
	if len(reqs.ReasoningDialects) == 0 && slices.Contains(reqs.Capabilities, aipapi.CapabilityReasoning) {
		for _, d := range replay.Dialects {
			nd := string(aipapi.NormalizeReasoningDialect(d))
			add("reasoning", nd, continuationDialectImplementor("reasoning", nd, dialect))
		}
		for _, d := range dialect.ReasoningDialects {
			add("reasoning", d.Dialect, d.Implementor)
		}
	}
	return routing.NormalizeNativeRequirements(out)
}

func continuationDialectImplementor(kind, dialectID string, support aipapi.DialectSupport) string {
	normalizedDialect := strings.ToLower(strings.TrimSpace(dialectID))
	normalizedKind := strings.ToLower(strings.TrimSpace(kind))
	var candidates []aipapi.DialectRequirement
	switch normalizedKind {
	case "reasoning":
		candidates = support.ReasoningDialects
	case "compaction":
		candidates = support.CompactionDialects
	default:
		return ""
	}
	for _, d := range candidates {
		if strings.ToLower(strings.TrimSpace(d.Dialect)) == normalizedDialect && strings.TrimSpace(d.Implementor) != "" {
			return d.Implementor
		}
	}
	return ""
}

func continuationEventNativeRequirement(ev aipapi.Event, backendID, model string) (aipcont.NativeRequirement, bool) {
	makeReq := func(kind, dialectID, implementor string) (aipcont.NativeRequirement, bool) {
		return aipcont.NativeRequirement{
			BackendID:   strings.TrimSpace(backendID),
			Model:       strings.TrimSpace(model),
			Kind:        strings.TrimSpace(kind),
			Dialect:     strings.TrimSpace(dialectID),
			Implementor: strings.TrimSpace(implementor),
		}, true
	}
	switch ev.Kind {
	case aipapi.EventReasoningDelta, aipapi.EventReasoningSignatureDelta, aipapi.EventReasoningOpaqueDelta:
		return makeReq("reasoning", "", "")
	case aipapi.EventReasoningPart:
		dialectID := ""
		if ev.Reasoning != nil {
			dialectID = string(aipapi.NormalizeReasoningDialect(ev.Reasoning.Dialect))
		}
		return makeReq("reasoning", dialectID, "")
	case aipapi.EventAssistantImageRef, aipapi.EventAssistantFileRef:
		return makeReq("assistant_media_ref", "", "")
	case aipapi.EventToolCallStarted, aipapi.EventToolCallArgsDelta, aipapi.EventToolCallFinished:
		if strings.TrimSpace(ev.ProviderToolItemID) != "" {
			return makeReq("provider_tool_item", "", "")
		}
	case aipapi.EventItem:
		if ev.Item == nil {
			return aipcont.NativeRequirement{}, false
		}
		switch ev.Item.Kind {
		case aipapi.ItemKindReasoning:
			dialectID := ""
			if ev.Item.Reasoning != nil && ev.Item.Reasoning.Reasoning != nil {
				dialectID = string(aipapi.NormalizeReasoningDialect(ev.Item.Reasoning.Reasoning.Dialect))
			}
			return makeReq("reasoning", dialectID, "")
		case aipapi.ItemKindCompaction:
			dialectID := ""
			if ev.Item.Compaction != nil {
				dialectID = ev.Item.Compaction.Dialect
			}
			return makeReq("compaction", dialectID, "")
		case aipapi.ItemKindExtension:
			if ev.Item.Extension != nil {
				return makeReq("extension", ev.Item.Extension.Type, ev.Item.Extension.Implementor)
			}
			return makeReq("extension", "", "")
		case aipapi.ItemKindItemReference:
			return makeReq("item_reference", "item_reference", "")
		case aipapi.ItemKindToolCall:
			if ev.Item.ToolCall != nil && strings.TrimSpace(ev.Item.ToolCall.ProviderItemID) != "" {
				return makeReq("provider_tool_item", "", "")
			}
		case aipapi.ItemKindToolResult:
			if ev.Item.ToolResult != nil && strings.TrimSpace(ev.Item.ToolResult.ProviderItemID) != "" {
				return makeReq("provider_tool_item", "", "")
			}
		case aipapi.ItemKindMessage:
			for _, part := range ev.Item.Content {
				if part.Kind != aipapi.ContentPartReasoning || part.Reasoning == nil {
					continue
				}
				return makeReq("reasoning", string(aipapi.NormalizeReasoningDialect(part.Reasoning.Dialect)), "")
			}
		}
	}
	return aipcont.NativeRequirement{}, false
}

func (a *attemptSession) setContinuationSurface(surface routing.ContinuationSurface) {
	if a == nil {
		return
	}
	a.continuationMu.Lock()
	a.continuationSurface = routing.ContinuationSurface{
		CandidateKey:       strings.TrimSpace(surface.CandidateKey),
		BackendID:          strings.TrimSpace(surface.BackendID),
		Model:              strings.TrimSpace(surface.Model),
		ProviderBound:      surface.ProviderBound,
		NativeRequirements: routing.NormalizeNativeRequirements(surface.NativeRequirements),
		ReasoningDialects:  aipapi.NormalizeReasoningDialects(surface.ReasoningDialects),
	}
	a.continuationMu.Unlock()
}

func cloneContinuationSurface(surface routing.ContinuationSurface) routing.ContinuationSurface {
	cloned := surface
	cloned.NativeRequirements = append([]aipcont.NativeRequirement(nil), surface.NativeRequirements...)
	cloned.ReasoningDialects = append([]aipapi.ReasoningDialect(nil), surface.ReasoningDialects...)
	return cloned
}

func (a *attemptSession) continuationSurfaceSnapshot() routing.ContinuationSurface {
	if a == nil {
		return routing.ContinuationSurface{}
	}
	a.continuationMu.Lock()
	defer a.continuationMu.Unlock()
	return cloneContinuationSurface(a.continuationSurface)
}

func (a *attemptSession) observeContinuationEvent(ev aipapi.Event) (routing.ContinuationSurface, bool) {
	if a == nil || a.cand.InterleavedRole != interleavedstate.RoleNone {
		return routing.ContinuationSurface{}, false
	}
	streamingReasoning := false
	switch ev.Kind {
	case aipapi.EventReasoningDelta, aipapi.EventReasoningSignatureDelta, aipapi.EventReasoningOpaqueDelta:
		streamingReasoning = true
		if a.continuationStreamingReasoning.Load() {
			return routing.ContinuationSurface{}, false
		}
	case aipapi.EventReasoningPart, aipapi.EventAssistantImageRef, aipapi.EventAssistantFileRef,
		aipapi.EventToolCallStarted, aipapi.EventToolCallArgsDelta, aipapi.EventToolCallFinished, aipapi.EventItem:
	default:
		return routing.ContinuationSurface{}, false
	}
	backendID := strings.TrimSpace(a.cand.Primary.Backend)
	model := strings.TrimSpace(a.cand.Primary.Model)
	evidence, ok := continuationEventNativeRequirement(ev, backendID, model)
	if !ok {
		return routing.ContinuationSurface{}, false
	}
	a.continuationMu.Lock()
	defer a.continuationMu.Unlock()
	changed := false
	if !a.continuationSurface.ProviderBound {
		a.continuationSurface.ProviderBound = true
		changed = true
	}
	if a.continuationSurface.BackendID == "" {
		a.continuationSurface.BackendID = backendID
		changed = true
	}
	if a.continuationSurface.Model == "" {
		a.continuationSurface.Model = model
		changed = true
	}
	if a.continuationSurface.CandidateKey == "" {
		a.continuationSurface.CandidateKey = strings.TrimSpace(a.cand.Key)
		changed = true
	}
	merged := routing.MergeNativeRequirements(a.continuationSurface.NativeRequirements, []aipcont.NativeRequirement{evidence})
	if !slices.Equal(merged, a.continuationSurface.NativeRequirements) {
		a.continuationSurface.NativeRequirements = merged
		changed = true
	}
	if evidence.Kind == "reasoning" && evidence.Dialect != "" {
		dialects := aipapi.NormalizeReasoningDialects(append(a.continuationSurface.ReasoningDialects, aipapi.ReasoningDialect(evidence.Dialect)))
		if !slices.Equal(dialects, a.continuationSurface.ReasoningDialects) {
			a.continuationSurface.ReasoningDialects = dialects
			changed = true
		}
	}
	if streamingReasoning {
		a.continuationStreamingReasoning.Store(true)
	}
	if !changed {
		return routing.ContinuationSurface{}, false
	}
	return cloneContinuationSurface(a.continuationSurface), true
}

// continuationSurfaceWithConstraint carries a continuation constraint into
// an attempt surface. A provider-bound constraint upgrades a portable
// surface to the pinned candidate and merges its native requirements, so
// the pin survives into attempts (notably semantic-continuation follow-ups)
// that produced no new native evidence of their own. Interleaved attempts
// keep their portable surface: one lineage pin cannot represent both the
// thinker and executor candidates.
func continuationSurfaceWithConstraint(surface routing.ContinuationSurface, constraint routing.ContinuationConstraint, cand routing.AttemptCandidate) routing.ContinuationSurface {
	if !constraint.Lineage.ProviderBound && len(constraint.NativeRequirements) == 0 {
		return surface
	}
	if constraint.Lineage.ProviderBound && cand.InterleavedRole == interleavedstate.RoleNone {
		surface.ProviderBound = true
		if surface.BackendID == "" {
			surface.BackendID = strings.TrimSpace(constraint.Lineage.ProviderID)
		}
		if surface.CandidateKey == "" {
			surface.CandidateKey = strings.TrimSpace(constraint.Lineage.CandidateKey)
		}
		if surface.Model == "" {
			surface.Model = strings.TrimSpace(constraint.Lineage.Model)
		}
	}
	surface.NativeRequirements = routing.MergeNativeRequirements(surface.NativeRequirements, constraint.NativeRequirements)
	for _, req := range constraint.NativeRequirements {
		if req.Kind == "reasoning" && req.Dialect != "" {
			surface.ReasoningDialects = append(surface.ReasoningDialects, aipapi.ReasoningDialect(req.Dialect))
		}
	}
	surface.ReasoningDialects = aipapi.NormalizeReasoningDialects(surface.ReasoningDialects)
	return surface
}

func notifyAttemptContinuationSurface(observer routing.ContinuationSurfaceObserver, attempt *attemptSession, replace bool) {
	if observer == nil || attempt == nil {
		return
	}
	surface := attempt.continuationSurfaceSnapshot()
	surface.Replace = replace
	notifyContinuationSurface(observer, surface)
}

func continuationObserverPresent(ctx context.Context) bool {
	_, ok := routing.ContinuationSurfaceObserverFromContext(ctx)
	return ok
}

func (p *responsePipeline) observeReleasedContinuationEvent(attempt *attemptSession, ev aipapi.Event) {
	if p == nil || p.continuationSuppressed || attempt == nil || ev.Kind == "" {
		return
	}
	if surface, changed := attempt.observeContinuationEvent(ev); changed && p.continuationObserver != nil {
		notifyContinuationSurface(p.continuationObserver, surface)
	}
}

func continuationObserverOf(p *responsePipeline) routing.ContinuationSurfaceObserver {
	if p == nil || p.continuationSuppressed {
		return nil
	}
	return p.continuationObserver
}

func notifyContinuationSurface(observer routing.ContinuationSurfaceObserver, surface routing.ContinuationSurface) {
	if observer == nil {
		return
	}
	observer(surface)
}
