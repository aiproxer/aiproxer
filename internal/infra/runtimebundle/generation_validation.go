package runtimebundle

import (
	"fmt"
	"net/http"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/safety"
	"github.com/aiproxer/aiproxer/internal/featurebundle"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/completion"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/response"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolcall"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/toolpolicy"
)

type generationEgressFacts struct {
	enabled  []string
	reported map[string]bool
}

func newGenerationEgressFacts(plugins []config.PluginConfig) *generationEgressFacts {
	out := &generationEgressFacts{reported: make(map[string]bool)}
	for _, p := range plugins {
		if p.Enabled {
			out.enabled = append(out.enabled, p.InstanceID())
		}
	}
	return out
}

func (f *generationEgressFacts) report(id string, egress toolcall.OutputPreserver) {
	preserves := egress != nil && egress.PreservesToolOutput()
	if previous, ok := f.reported[id]; ok {
		preserves = previous && preserves
	}
	f.reported[id] = preserves
}

// prepareGenerationEgress installs the compile-only collector and returns the
// facts the post-compose validation reconciles.
func prepareGenerationEgress(validators []featurebundle.GenerationValidator, frozen *config.Config, in *httpcontract.StandardHTTPInput) *generationEgressFacts {
	if len(validators) == 0 {
		return nil
	}
	egress := newGenerationEgressFacts(frozen.Plugins.Frontends)
	in.Frontends.ReportEgress = egress.report
	return egress
}

// validateComposedGeneration completes the handler contract the composer owns
// and then validates the bound generation it produced.
func validateComposedGeneration(cand *candidateAssembly, validators []featurebundle.GenerationValidator, egress *generationEgressFacts, handler http.Handler) error {
	if handler == nil {
		return fmt.Errorf("runtimebundle: handler composer returned nil handler")
	}
	if len(validators) == 0 {
		return nil
	}
	return validateBoundGeneration(cand, validators, egress)
}

func validateBoundGeneration(cand *candidateAssembly, validators []featurebundle.GenerationValidator, egress *generationEgressFacts) (err error) {
	// Extension declarations and compilation callbacks have the same isolation
	// boundary as HTTP composition; a panic must roll back, not leak a candidate.
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("runtimebundle: generation validation panic: %w", safety.Capture(safety.BoundaryExtension, "validate_generation", p))
		}
	}()
	snap := cand.security.runtimeSnapshot
	facts := snap.HookBus().OutputParticipants()
	add := func(surface string, index int, participant interface{ ID() string }) {
		fact := feature.GenerationParticipant{Surface: surface, ID: participant.ID(), Index: index}
		if p, ok := participant.(interface{ Order() int }); ok {
			fact.Order = p.Order()
		}
		if p, ok := participant.(toolcall.OutputPreserver); ok {
			fact.PreservesToolOutput = p.PreservesToolOutput()
		}
		if p, ok := participant.(policydecision.NativeBatchParticipant); ok {
			fact.Binding = p.NativeBatchKey()
		}
		_, fact.TurnValidator = participant.(toolcall.TurnValidator)
		if p, ok := participant.(toolcall.BufferingRequirement); ok && fact.TurnValidator {
			spec := p.ToolCallBufferingRequirement()
			_, partial := participant.(toolcall.BufferingApplicability)
			fact.CompleteToolValidation = !partial && spec.DeclaresMandatoryBound() && spec.Completeness == toolcall.CompletenessMandatory && spec.Overflow == toolcall.OverflowReject
		}
		_, fact.ReleasePolicy = participant.(toolpolicy.ReleasePolicy)
		_, fact.ReleaseObserver = participant.(response.ReleaseObserver)
		facts = append(facts, fact)
	}
	for i, p := range snap.ToolCallFinalizersExecution() {
		add("finalizer", i, p)
	}
	for i, p := range snap.ToolCallPoliciesExecution() {
		add("tool_policy", i, p)
	}
	for i, p := range response.MaterializeSorted(snap.StreamObserverFactories()) {
		add("stream_observer", i, p)
	}
	for i, p := range completion.MaterializeSorted(snap.CompletionGates()) {
		add("completion_gate", i, p)
	}
	for i, p := range snap.CompactionPreservers() {
		add("compaction_preserver", i, p)
	}
	for i, id := range egress.enabled {
		facts = append(facts, feature.GenerationParticipant{Surface: "frontend_egress", ID: id, Index: i, PreservesToolOutput: egress.reported[id]})
	}
	view := feature.NewGenerationView(facts)
	for _, validator := range validators {
		if err := validator.Validate(view); err != nil {
			return fmt.Errorf("runtimebundle: generation validator %q: %w", validator.InstanceID, err)
		}
	}
	return nil
}
