package reasoningpreservation

import (
	"errors"
	"fmt"
	"slices"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type RestoreResult struct {
	Mutated       bool
	RestoredCount int
	RestoredBytes int
	// BridgedCount is the number of restored placements converted
	// lossily into the chat plaintext dialect (reported as text_bridged).
	BridgedCount int
	Exclude      bool
	ReasonCode   string
	Outcomes     []SafeOutcome
}

type RestoreInput struct {
	Action            string
	OnUnrepresentable string
	OnStateError      string
	Call              *aipapi.Call
	Artifacts         []TurnArtifact
	ReplaySupport     aipapi.ReasoningReplaySupport
	Eligible          bool
}

func RestoreMissingReasoning(in RestoreInput) (RestoreResult, error) {
	if in.Call == nil {
		return RestoreResult{}, fmt.Errorf("%s: call is required", ID)
	}
	// Unmatched / ineligible candidates stay fully inert: no restore and no outcomes.
	if !in.Eligible {
		return RestoreResult{}, nil
	}
	in.Artifacts = cloneArtifacts(in.Artifacts)
	return restoreMissingReasoningOwned(in, false)
}

// restoreMissingReasoningOwned runs restore/observe over artifacts the
// caller already exclusively owns (cloned at the snapshot boundary);
// prevalidated skips the validateArtifacts pass when every artifact's
// write-time verdict is known.
func restoreMissingReasoningOwned(in RestoreInput, prevalidated bool) (RestoreResult, error) {
	if in.Call == nil {
		return RestoreResult{}, fmt.Errorf("%s: call is required", ID)
	}
	if in.Action == ActionObserve {
		if !prevalidated {
			if err := validateArtifacts(in.Artifacts); err != nil {
				return RestoreResult{ReasonCode: "state_error", Outcomes: []SafeOutcome{OutcomeStateError}}, nil
			}
		}
		classified, err := classifyCallAssistantTurns(in.Call, in.Artifacts)
		if err != nil {
			return RestoreResult{ReasonCode: "state_error", Outcomes: []SafeOutcome{OutcomeStateError}}, nil
		}
		return RestoreResult{Outcomes: outcomesFromClassifications(classified, nil)}, nil
	}
	if in.Action != ActionRestore {
		return RestoreResult{}, fmt.Errorf("%s: unknown action %q", ID, in.Action)
	}
	classified, candidates, err := collectRestoreCandidatesOwned(in.Call, in.Artifacts, in.ReplaySupport, prevalidated)
	if err != nil {
		return applyStateErrorPolicy(in.OnStateError)
	}
	return restoreWithCandidates(in, classified, candidates)
}

func restoreWithCandidates(in RestoreInput, classified []ClassifiedTurn, candidates []restoreCandidate) (RestoreResult, error) {
	if len(candidates) == 0 {
		return RestoreResult{Outcomes: outcomesFromClassifications(classified, nil)}, nil
	}
	supported := nativeDialectSet(in.ReplaySupport)
	// Resolve every candidate before cloning or mutating anything:
	// one conversion pass serves both the unrepresentable gate and
	// insertion, and the reasoning-bytes ceiling is whole-call —
	// pre-existing reasoning net of replaced lossy echoes plus every
	// candidate's resolved placements (native and bridged alike) —
	// matching the total Call.Validate enforces after insertion. A
	// pre-existing call already over the ceiling is invalid input, not
	// an unrepresentable restore: it keeps the Validate backstop's
	// state-error classification below.
	type resolvedCandidate struct {
		placements []PlacedReasoning
		lossy      int
	}
	resolved := make([]resolvedCandidate, len(candidates))
	existingBytes := aipapi.CallReasoningPayloadBytes(in.Call)
	totalBytes := existingBytes
	for i, c := range candidates {
		placements, lossy, ok := restorePlacementsForSupport(c.Artifact.Reasoning, supported)
		if !ok {
			return applyUnrepresentablePolicy(in.OnUnrepresentable)
		}
		resolved[i] = resolvedCandidate{placements: placements, lossy: lossy}
		for _, p := range placements {
			totalBytes = aipapi.SaturatingAddInt64(totalBytes, int64(aipapi.ReasoningPayloadBytes(p.Part.Reasoning)))
		}
		if c.Classification == ClassLossyEcho {
			// A lossy upgrade replaces the turn's client reasoning: its
			// bytes are already in existingBytes and leave the final
			// call, so the ceiling projection nets them out (the final
			// total Call.Validate enforces counts them once, not twice).
			totalBytes -= replacedReasoningBytes(in.Call, c)
		}
	}
	// The ceiling binds the final projected call only. Intermediate
	// prefix states may cross it transiently when a later lossy
	// replacement removes a larger echo than it inserts, so enforcing
	// the ceiling per candidate would make the outcome depend on turn
	// order.
	if existingBytes <= int64(aipapi.MaxReasoningBytesPerCall) && totalBytes > int64(aipapi.MaxReasoningBytesPerCall) {
		return applyUnrepresentablePolicy(in.OnUnrepresentable)
	}

	work := aipapi.CloneCall(*in.Call)
	restoredCount := 0
	restoredBytes := 0
	bridged := 0
	restoredIDs := map[string]struct{}{}
	for i, c := range slices.Backward(candidates) {
		var items []aipapi.Item
		var bytes int
		var err error
		if c.Classification == ClassLossyEcho {
			// Transactional per candidate: the replacement is built on
			// the work clone and committed only on success (including
			// validation of the trial call). A mechanics failure (for
			// example a recorded placement falling inside one message
			// item) skips only this upgrade: work and the shared call
			// stay untouched for this turn, the candidate is served,
			// and its outcome remains lossy_echo because its artifact
			// never enters restoredIDs. This is distinct from an
			// unrepresentable artifact, which the gate above routes
			// through on_unrepresentable.
			if existing, ok := placedReasoningInRange(work.Items, c); ok && placementsEqual(existing, resolved[i].placements) {
				// The resolved destination representation is already in
				// place (for example a prior bridge-converted upgrade):
				// committing a byte-identical replacement would recount a
				// no-op as a restoration, so skip it like a mechanics
				// failure and leave the outcome as lossy_echo.
				continue
			}
			items, bytes, err = replaceItemPlacements(work.Items, c, resolved[i].placements)
			if err == nil {
				trial := work
				trial.Items = items
				if verr := trial.Validate(); verr != nil && !reasoningCeilingViolation(verr) {
					err = verr
					items = nil
				}
				// A ceiling-only trial failure is transient while the
				// remaining (earlier) candidates are still unapplied:
				// the final projection above already fits, and the
				// committed-call guard below re-checks the actual call
				// before anything is committed to the shared call.
			}
			if err != nil {
				continue
			}
		} else {
			items, bytes, err = insertItemPlacements(work.Items, c, resolved[i].placements)
			if err != nil {
				return applyStateErrorPolicy(in.OnStateError)
			}
		}
		work.Items = items
		bridged += resolved[i].lossy
		restoredCount++
		restoredBytes += bytes
		restoredIDs[c.Artifact.ID] = struct{}{}
	}
	if existingBytes <= int64(aipapi.MaxReasoningBytesPerCall) {
		// A transactionally skipped upgrade retains its (possibly larger)
		// client echo, so the committed call can exceed the ceiling even
		// when the all-candidates projection fit. That is the documented
		// strict-fidelity outcome (on_unrepresentable), not a state error
		// from the Validate backstop below. Measure the actual work call
		// rather than reconstructing committed deltas.
		if projected := aipapi.CallReasoningPayloadBytes(&work); projected > int64(aipapi.MaxReasoningBytesPerCall) {
			return applyUnrepresentablePolicy(in.OnUnrepresentable)
		}
	}
	if restoredCount == 0 {
		return RestoreResult{Outcomes: outcomesFromClassifications(classified, restoredIDs)}, nil
	}
	if err := work.Validate(); err != nil {
		return applyStateErrorPolicy(in.OnStateError)
	}
	in.Call.Items = work.Items
	return RestoreResult{
		Mutated:       true,
		RestoredCount: restoredCount,
		RestoredBytes: restoredBytes,
		BridgedCount:  bridged,
		Outcomes:      outcomesFromClassifications(classified, restoredIDs),
	}, nil
}

// reasoningCeilingViolation reports whether err is the whole-call
// reasoning-bytes ceiling from Call.Validate. It lets a lossy trial whose
// intermediate state crosses the ceiling only until a pending replacement
// removes a larger echo commit transactionally; the final projection and
// the committed-call guard bound the state that is actually committed.
func reasoningCeilingViolation(err error) bool {
	var ve *aipapi.ValidationError
	if !errors.As(err, &ve) {
		return false
	}
	return ve.Message == fmt.Sprintf("total reasoning payload exceeds %d bytes", aipapi.MaxReasoningBytesPerCall)
}

// placedReasoningInRange projects the candidate turn's current items in
// the work clone back to legacy parts and derives their placements, using
// the same projection classification used. ok is false when the range is
// invalid or a part cannot be projected, in which case the caller falls
// back to attempting the replacement.
func placedReasoningInRange(items []aipapi.Item, c restoreCandidate) ([]PlacedReasoning, bool) {
	if c.ItemStart < 0 || c.ItemEnd > len(items) || c.ItemStart > c.ItemEnd {
		return nil, false
	}
	var parts []aipapi.Part
	for _, item := range items[c.ItemStart:c.ItemEnd] {
		ps, err := itemLegacyParts(item)
		if err != nil {
			return nil, false
		}
		parts = append(parts, ps...)
	}
	placed, _, err := DerivePlacementsFromParts(parts)
	if err != nil {
		return nil, false
	}
	return placed, true
}

// replacedReasoningBytes totals the client reasoning payload inside a
// candidate turn's item range on the original call: standalone reasoning
// items plus embedded content/tool-result reasoning parts, mirroring
// aipapi.CallReasoningPayloadBytes restricted to the range.
func replacedReasoningBytes(call *aipapi.Call, c restoreCandidate) int64 {
	if call == nil || c.ItemStart < 0 || c.ItemEnd > len(call.Items) || c.ItemStart > c.ItemEnd {
		return 0
	}
	var total int64
	add := func(rp *aipapi.ReasoningPart) {
		total = aipapi.SaturatingAddInt64(total, int64(aipapi.ReasoningPayloadBytes(rp)))
	}
	for i := c.ItemStart; i < c.ItemEnd; i++ {
		item := &call.Items[i]
		if item.Reasoning != nil {
			add(item.Reasoning.Reasoning)
		}
		for j := range item.Content {
			if item.Content[j].Kind == aipapi.ContentPartReasoning {
				add(item.Content[j].Reasoning)
			}
		}
		if item.ToolResult != nil {
			for j := range item.ToolResult.Parts {
				if item.ToolResult.Parts[j].Kind == aipapi.ContentPartReasoning {
					add(item.ToolResult.Parts[j].Reasoning)
				}
			}
		}
	}
	return total
}

func classifyCallAssistantTurns(call *aipapi.Call, artifacts []TurnArtifact) ([]ClassifiedTurn, error) {
	return classifyItemTurns(assistantItemTurns(call.Items), artifacts)
}

func outcomesFromClassifications(classified []ClassifiedTurn, restoredIDs map[string]struct{}) []SafeOutcome {
	out := make([]SafeOutcome, 0, len(classified))
	for _, c := range classified {
		switch c.Classification {
		case ClassMissing:
			if _, ok := restoredIDs[c.ArtifactID]; ok {
				out = append(out, OutcomeRestored)
			} else {
				out = append(out, OutcomeMissing)
			}
		case ClassPreserved:
			out = append(out, OutcomePreserved)
		case ClassLossyEcho:
			// An applied upgrade reuses OutcomeRestored (the turn now
			// carries the exact artifact, counted with RestoredCount/
			// Bytes); a merely observed lossy echo reports its own
			// bounded, content-free outcome.
			if _, ok := restoredIDs[c.ArtifactID]; ok {
				out = append(out, OutcomeRestored)
			} else {
				out = append(out, OutcomeLossyEcho)
			}
		case ClassConflicting:
			out = append(out, OutcomeConflicting)
		case ClassAmbiguous:
			out = append(out, OutcomeAmbiguous)
		case ClassUnmatched:
			out = append(out, OutcomeUnmatched)
		}
	}
	return out
}

func applyUnrepresentablePolicy(policy string) (RestoreResult, error) {
	switch policy {
	case PolicyReject, "":
		return RestoreResult{Exclude: true, ReasonCode: "unrepresentable_replay", Outcomes: []SafeOutcome{OutcomeUnrepresentable}}, nil
	case PolicyLogSkip:
		return RestoreResult{ReasonCode: "unrepresentable", Outcomes: []SafeOutcome{OutcomeUnrepresentable}}, nil
	default:
		return RestoreResult{}, fmt.Errorf("%s: unknown on_unrepresentable policy", ID)
	}
}

func applyStateErrorPolicy(policy string) (RestoreResult, error) {
	switch policy {
	case PolicyReject:
		return RestoreResult{Exclude: true, ReasonCode: "state_error", Outcomes: []SafeOutcome{OutcomeStateError}}, nil
	case PolicyLogSkip, "":
		return RestoreResult{ReasonCode: "state_error", Outcomes: []SafeOutcome{OutcomeStateError}}, nil
	default:
		return RestoreResult{}, fmt.Errorf("%s: unknown on_state_error policy", ID)
	}
}

func dialectSet(dialects []aipapi.ReasoningDialect) map[aipapi.ReasoningDialect]struct{} {
	out := make(map[aipapi.ReasoningDialect]struct{}, len(dialects))
	for _, d := range aipapi.NormalizeReasoningDialects(dialects) {
		out[d] = struct{}{}
	}
	return out
}
