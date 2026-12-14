package runtime

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/capabilityfacts"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/modelcatalog"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkterminal "github.com/aiproxer/aiproxer/pkg/aipsdk/terminal"
)

type generationControlProjection struct {
	stopLoss               diag.ProtocolDegradation
	dropTopK               bool
	dropThinking           bool
	effort                 string
	effortExact            bool
	chat                   chatControlFields
	extensionLosses        []generationControlLoss
	chatToolStrictnessLoss bool
}

type generationControlLoss struct {
	key        string
	diagnostic diag.ProtocolDegradation
}

func projectGenerationControls(ctx context.Context, c aipapi.Call, be execbackend.Backend, wire routing.AttemptCandidate) (generationControlProjection, error) {
	o := c.Options
	chat := requestedChatControls(c)
	if o.StopSequences == nil && o.TopK == nil && o.Thinking == nil && chat == 0 &&
		len(c.Extensions[capabilityfacts.ChatLogprobs]) == 0 &&
		len(c.Extensions[capabilityfacts.ChatTopLogprobs]) == 0 &&
		len(c.Extensions[capabilityfacts.AnthropicOutputFormat]) == 0 &&
		len(c.Extensions[capabilityfacts.AnthropicStrictTools]) == 0 {
		return generationControlProjection{}, nil
	}
	resolved, err := aipapi.MergeRouteQueryIntoGenerationOptions(o, wire.Primary.Params)
	if err != nil {
		return generationControlProjection{}, err
	}
	o = resolved
	c.Options = resolved
	var support execbackend.GenerationControlSupport
	if be.ResolveGenerationControlSupport != nil {
		support = be.ResolveGenerationControlSupport(ctx, c, wire)
		if support.Rejection != nil {
			return generationControlProjection{}, support.Rejection
		}
	}
	var extensionLosses []generationControlLoss
	if c.Invocation.Operation == aipapi.OperationOpenAIChatCompletions && !support.ChatLogprobs {
		if len(c.Extensions[capabilityfacts.ChatLogprobs]) != 0 {
			extensionLosses = append(extensionLosses, generationControlLoss{capabilityfacts.ChatLogprobs, diag.DegradedChatLogprobs})
		}
		if len(c.Extensions[capabilityfacts.ChatTopLogprobs]) != 0 {
			extensionLosses = append(extensionLosses, generationControlLoss{capabilityfacts.ChatTopLogprobs, diag.DegradedChatTopLogprobs})
		}
	}
	if len(c.Extensions[capabilityfacts.AnthropicOutputFormat]) != 0 && !support.AnthropicOutputFormat {
		extensionLosses = append(extensionLosses, generationControlLoss{capabilityfacts.AnthropicOutputFormat, diag.DegradedAnthropicOutputFormat})
	}
	var stopLoss diag.ProtocolDegradation
	if o.StopSequences != nil && !support.StopSequences {
		stopLoss = diag.DegradedAnthropicStopSequences
		switch c.Invocation.Operation {
		case aipapi.OperationGeminiGenerateContent:
			stopLoss = diag.DegradedGeminiStopSequences
		case aipapi.OperationOpenAIChatCompletions:
			stopLoss = diag.DegradedChatStop
		}
	}
	return generationControlProjection{
		stopLoss:               stopLoss,
		extensionLosses:        extensionLosses,
		chatToolStrictnessLoss: support.ChatToolStrictnessLoss,
		chat:                   chat.unsupported(support),
		dropTopK:               o.TopK != nil && !support.TopK,
		dropThinking:           o.Thinking != nil && !support.Thinking,
		effort:                 support.ThinkingEffort,
		effortExact:            support.ThinkingEffortExact && (o.ReasoningEffort == "" || o.ReasoningEffort == support.ThinkingEffort),
	}, nil
}

// A strict manual budget can become incompatible during clamp preview. Defer
// ordinary counting when preflight won't change the bound that preview sees.
func (e *Executor) deferThinkingPreflight(o aipapi.GenerationOptions, facts modelcatalog.ModelFacts) bool {
	return e.ProtocolCompatibility.RejectsLoss() && o.Thinking != nil && o.Thinking.Mode == aipapi.ThinkingEnabled &&
		e.Preflight.Enabled() && !e.Preflight.MayAdjustOutput(o.MaxOutputTokens, facts) && e.resolveAttemptClampPreviewer() != nil
}

func (tx *attemptTx) rejectClampedThinking(ctx context.Context, projected generationControlProjection, plan candidatePlan, facts modelcatalog.EffectiveFacts) bool {
	if !tx.e.ProtocolCompatibility.RejectsLoss() {
		return false
	}
	err := projected.reject()
	if err == nil {
		return false
	}
	tx.e.noteCandidateAdmissionReject(ctx, tx.reqFacts.traceID, tx.routeFacts.affinityKey, tx.routeFacts.affinitySet, plan.cand, plan.stickyBackendID, !plan.parallel && plan.stickyBinding, candidateAdmissionOutcome{
		admitRes: aipapi.CandidateAdmissionResult{Kind: aipapi.NegotiationReject, ProjectionError: err},
		facts:    facts,
	}, "post_output_clamp", tx.failures)
	tx.rollbackSimple(ctx, sdkterminal.CommandPreBackendDenial, usagelimit.ReleaseKindAdmissionFailure, usageevidence.LegOutcomeNeverStarted, nil, "")
	return true
}

func recheckClampedThinking(ctx context.Context, call aipapi.Call, be execbackend.Backend, wire routing.AttemptCandidate) (generationControlProjection, error) {
	o := call.Options
	if o.Thinking == nil || o.Thinking.Mode != aipapi.ThinkingEnabled ||
		o.MaxOutputTokens == nil || o.Thinking.BudgetTokens < int64(*o.MaxOutputTokens) ||
		be.ResolveGenerationControlSupport == nil {
		return generationControlProjection{}, nil
	}
	support, err := safety.CallValue(safety.BoundaryBackend, "backend_candidate_admission", func() (execbackend.GenerationControlSupport, error) {
		return be.ResolveGenerationControlSupport(ctx, call, wire), nil
	})
	if err != nil {
		return generationControlProjection{}, err
	}
	return generationControlProjection{dropThinking: !support.Thinking}, nil
}

func (p generationControlProjection) apply(options aipapi.GenerationOptions) aipapi.GenerationOptions {
	if p.stopLoss != 0 {
		options.StopSequences = nil
	}
	if p.dropTopK {
		options.TopK = nil
	}
	if p.dropThinking {
		options.Thinking = nil
		options.ReasoningEffort = cmp.Or(options.ReasoningEffort, p.effort)
	}
	return options
}

func (p generationControlProjection) applyToCall(call *aipapi.Call) {
	call.Options = p.apply(call.Options)
	p.chat.dropFrom(call)
	if len(p.extensionLosses) != 0 {
		call.Extensions = maps.Clone(call.Extensions)
		for _, loss := range p.extensionLosses {
			delete(call.Extensions, loss.key)
		}
	}
}

func (p generationControlProjection) reject() error {
	if p.stopLoss == 0 && !p.dropTopK && (!p.dropThinking || p.effortExact) && p.chat == 0 && len(p.extensionLosses) == 0 && !p.chatToolStrictnessLoss {
		return nil
	}
	var fields []string
	if p.stopLoss != 0 {
		field, _, _, _, _ := p.stopLoss.Labels()
		fields = append(fields, field)
	}
	if p.dropTopK {
		fields = append(fields, "top_k")
	}
	if p.dropThinking && !p.effortExact {
		fields = append(fields, "thinking")
	}
	for _, loss := range p.chat.degradations() {
		field, _, _, _, _ := loss.Labels()
		fields = append(fields, field)
	}
	for _, loss := range p.extensionLosses {
		field, _, _, _, _ := loss.diagnostic.Labels()
		fields = append(fields, field)
	}
	if p.chatToolStrictnessLoss {
		field, _, _, _, _ := diag.DegradedAnthropicToolStrictness.Labels()
		fields = append(fields, field)
	}
	return &aipapi.RejectError{Reason: "candidate cannot preserve request controls: " + strings.Join(fields, ", ")}
}

func (p generationControlProjection) actualLosses(options aipapi.GenerationOptions) []diag.ProtocolDegradation {
	var losses []diag.ProtocolDegradation
	if p.stopLoss != 0 && options.StopSequences == nil {
		losses = append(losses, p.stopLoss)
	}
	if p.dropTopK && options.TopK == nil {
		losses = append(losses, diag.DegradedAnthropicTopK)
	}
	exactEffort := p.effortExact && p.effort == options.ReasoningEffort
	if p.dropThinking && options.Thinking == nil && !exactEffort {
		loss := diag.DegradedAnthropicThinking
		if p.effort != "" && p.effort == options.ReasoningEffort {
			loss = diag.DegradedAnthropicThinkingToEffort
		}
		losses = append(losses, loss)
	}
	return losses
}

func stripUnsupportedResponsesTruncation(call *aipapi.Call, dialect aipapi.DialectSupport) bool {
	if call.Invocation.Operation != aipapi.OperationOpenAIResponses ||
		string(call.Extensions[capabilityfacts.ResponsesTruncation]) != `"auto"` {
		return false
	}
	if slices.Contains(dialect.ExtensionTypes, aipapi.ExtensionRequirement{
		Namespace: "call",
		Type:      capabilityfacts.RequiredResponsesTruncation,
	}) {
		return false
	}
	delete(call.Extensions, capabilityfacts.ResponsesTruncation)
	return true
}

func stripUnsupportedResponsesStore(call *aipapi.Call, dialect aipapi.DialectSupport) bool {
	if call.Invocation.Operation != aipapi.OperationOpenAIResponses {
		return false
	}
	raw, ok := call.Extensions[capabilityfacts.ResponsesStore]
	if !ok || string(raw) != "false" {
		return false
	}
	delete(call.Extensions, capabilityfacts.ResponsesStore)
	if slices.Contains(dialect.ExtensionTypes, aipapi.ExtensionRequirement{
		Namespace: "call",
		Type:      capabilityfacts.RequiredResponsesStore,
	}) {
		call.Extensions[capabilityfacts.RequiredResponsesStore] = raw
		return false
	}
	return true
}

func (e *Executor) noteResponsesControlLosses(ctx context.Context, traceID string, c routing.AttemptCandidate, truncationLost, storeLost bool) {
	if truncationLost {
		e.noteCandidateProtocolDegradation(ctx, traceID, c, "post_request_hooks", diag.DegradedResponsesTruncation)
	}
	if storeLost {
		e.noteCandidateProtocolDegradation(ctx, traceID, c, "post_request_hooks", diag.DegradedResponsesStoreNotForwarded)
	}
}

func (p generationControlProjection) actualLossesForCall(call aipapi.Call) []diag.ProtocolDegradation {
	losses := p.actualLosses(call.Options)
	if p.chat != 0 {
		removed := p.chat &^ requestedChatControls(call)
		losses = append(losses, removed.degradations()...)
	}
	return losses
}
