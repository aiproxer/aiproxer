package aipruntime

import "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"

// generationPublicationCallbacks carry process-owned publication diagnostics,
// kept out of the request-plane seam that the composition growth budget bounds.
type generationPublicationCallbacks struct {
	// OnGenerationPublished observes every committed startup/reload generation,
	// including an empty feature surface. It runs synchronously at the serialized
	// publication boundary, never for rejected candidates. It must be bounded,
	// must not fail, and must not re-enter the host or retain/mutate the planes.
	// It is for process-owned diagnostics, not resource acquisition or activation.
	// Unexpected panics are isolated and do not interrupt publication.
	OnGenerationPublished func(feature.FrozenPlaneSet)
}
