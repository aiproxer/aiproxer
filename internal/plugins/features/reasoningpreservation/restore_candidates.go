package reasoningpreservation

import (
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// restoreCandidate is the shared classification result used by both restore and poll.
// Classification is performed once over ordered assistant turns; a missing
// artifact ID is a state error. Restore resolves each candidate's placements
// bridge-aware in restoreWithCandidates; poll and selection use the
// native-only Unsupported flag.
type restoreCandidate struct {
	ItemStart      int
	ItemEnd        int
	ItemBoundaries []int
	Artifact       TurnArtifact
	ArtifactID     string
	Classification Classification
	// Unsupported is native-only: no placement dialect is in the
	// candidate's native support (see nativeDialectSet). Compression
	// poll/selection keep using it, since surrogate replay still
	// requires native support; bridge-aware restore classification
	// happens in restoreWithCandidates, not here.
	Unsupported bool
}

// restorableArtifacts returns the ordered supported ClassMissing artifacts
// sharing the same classification as restore. It is the poll-facing filtered
// view of collectRestoreCandidates.
func restorableArtifacts(call *aipapi.Call, artifacts []TurnArtifact, support aipapi.ReasoningReplaySupport) ([]TurnArtifact, error) {
	_, candidates, err := collectRestoreCandidates(call, artifacts, support)
	if err != nil {
		return nil, err
	}
	var out []TurnArtifact
	for _, c := range candidates {
		// Lossy-echo turns are restore-only upgrades, never
		// compression candidates: poll/selection stay missing-only.
		if c.Classification != ClassMissing || c.Unsupported {
			continue
		}
		out = append(out, c.Artifact)
	}
	return out, nil
}

// collectRestoreCandidates classifies assistant turns and builds the ordered
// candidate list for ClassMissing and ClassLossyEcho. It returns the full classified slice and the
// candidate list with Unsupported flagged per native dialect support. Missing artifact ID
// or assistant/classified length mismatch is returned as a state-error sentinel.
func collectRestoreCandidates(call *aipapi.Call, artifacts []TurnArtifact, support aipapi.ReasoningReplaySupport) (classified []ClassifiedTurn, candidates []restoreCandidate, err error) {
	return collectRestoreCandidatesOwned(call, cloneArtifacts(artifacts), support, false)
}

func collectRestoreCandidatesOwned(call *aipapi.Call, artifacts []TurnArtifact, support aipapi.ReasoningReplaySupport, prevalidated bool) (classified []ClassifiedTurn, candidates []restoreCandidate, err error) {
	if call == nil {
		return nil, nil, fmt.Errorf("%s: call is required", ID)
	}
	if !prevalidated {
		if err := validateArtifacts(artifacts); err != nil {
			return nil, nil, err
		}
	}
	return collectItemRestoreCandidates(call, artifacts, support)
}

func artifactUnsupported(artifact TurnArtifact, supported map[aipapi.ReasoningDialect]struct{}) bool {
	for _, placement := range artifact.Reasoning {
		if placement.Part.Reasoning == nil {
			continue
		}
		dialect := aipapi.NormalizeReasoningDialect(placement.Part.Reasoning.Dialect)
		if _, ok := supported[dialect]; !ok {
			return true
		}
	}
	return false
}
