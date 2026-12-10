package feature

import "slices"

// GenerationParticipant is a content-free fact about an installed output
// participant. Index is its execution position within Surface; Order is the
// participant's declared order, where that surface supports ordering.
// Missing output declarations are unknown, never preservation proof.
type GenerationParticipant struct {
	Surface                string
	ID                     string
	Index                  int
	Order                  int
	PreservesToolOutput    bool
	TurnValidator          bool
	CompleteToolValidation bool
	ReleasePolicy          bool
	ReleaseObserver        bool
	// Binding is the existing opaque native participant identity, when supplied.
	// Identity is not output-preservation proof.
	// It is opaque here to avoid a dependency cycle with policydecision. Consumers
	// may only compare it to their own key; it grants no execution capability.
	Binding any
}

// GenerationView exposes only detached compilation facts, not live participants
// or mutable planes. It belongs to one unpublished generation.
type GenerationView struct{ participants []GenerationParticipant }

// NewGenerationView captures detached facts from the generation compiler.
func NewGenerationView(participants []GenerationParticipant) GenerationView {
	return GenerationView{participants: slices.Clone(participants)}
}

// Participants returns a defensive copy in surface execution order.
func (v GenerationView) Participants() []GenerationParticipant {
	return slices.Clone(v.participants)
}
