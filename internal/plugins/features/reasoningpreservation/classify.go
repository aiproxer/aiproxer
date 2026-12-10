package reasoningpreservation

import (
	"bytes"
	"fmt"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type Classification string

const (
	ClassMissing     Classification = "missing"
	ClassPreserved   Classification = "preserved"
	ClassConflicting Classification = "conflicting"
	ClassAmbiguous   Classification = "ambiguous"
	ClassUnmatched   Classification = "unmatched"
)

type ClassifiedTurn struct {
	Classification Classification
	ArtifactID     string
}

// anchoredTurn is one assistant turn with its non-reasoning anchor. A turn the
// caller cannot anchor classifies unmatched instead of failing the whole history.
type anchoredTurn struct {
	anchor     [32]byte
	anchorable bool
	message    aipapi.Message
}

func ClassifyAssistantTurns(messages []aipapi.Message, artifacts []TurnArtifact) ([]ClassifiedTurn, error) {
	turns := make([]anchoredTurn, 0, len(messages))
	for _, m := range messages {
		if m.Role != aipapi.RoleAssistant {
			continue
		}
		anchor, err := ComputeAnchor(m)
		if err != nil {
			return nil, err
		}
		turns = append(turns, anchoredTurn{anchor: anchor, anchorable: true, message: m})
	}
	return classifyAnchoredTurns(turns, artifacts)
}

func classifyAnchoredTurns(turns []anchoredTurn, artifacts []TurnArtifact) ([]ClassifiedTurn, error) {
	artByAnchor := make(map[[32]byte][]TurnArtifact)
	for _, a := range artifacts {
		artByAnchor[a.Anchor] = append(artByAnchor[a.Anchor], a)
	}
	turnCount := make(map[[32]byte]int, len(turns))
	for _, turn := range turns {
		if turn.anchorable {
			turnCount[turn.anchor]++
		}
	}

	out := make([]ClassifiedTurn, 0, len(turns))
	for _, turn := range turns {
		if !turn.anchorable {
			out = append(out, ClassifiedTurn{Classification: ClassUnmatched})
			continue
		}
		arts := artByAnchor[turn.anchor]
		switch {
		case len(arts) == 0:
			out = append(out, ClassifiedTurn{Classification: ClassUnmatched})
		case len(arts) > 1 || turnCount[turn.anchor] > 1:
			out = append(out, ClassifiedTurn{Classification: ClassAmbiguous})
		default:
			art := arts[0]
			class, err := classifyUnique(turn.message, art)
			if err != nil {
				return nil, err
			}
			out = append(out, ClassifiedTurn{Classification: class, ArtifactID: art.ID})
		}
	}
	return out, nil
}

func classifyUnique(msg aipapi.Message, art TurnArtifact) (Classification, error) {
	clientPlaced, _, err := DerivePlacementsFromParts(msg.Parts)
	if err != nil {
		return "", err
	}
	if len(clientPlaced) == 0 {
		return ClassMissing, nil
	}
	if placementsEqual(clientPlaced, art.Reasoning) {
		return ClassPreserved, nil
	}
	return ClassConflicting, nil
}

func placementsEqual(a, b []PlacedReasoning) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].BeforeNonReasoningPart != b[i].BeforeNonReasoningPart {
			return false
		}
		if !reasoningPartsEqual(a[i].Part, b[i].Part) {
			return false
		}
	}
	return true
}

func reasoningPartsEqual(a, b aipapi.Part) bool {
	if a.Kind != aipapi.PartReasoning || b.Kind != aipapi.PartReasoning {
		return false
	}
	if a.Reasoning == nil || b.Reasoning == nil {
		return a.Reasoning == nil && b.Reasoning == nil
	}
	ra, rb := a.Reasoning, b.Reasoning
	if aipapi.NormalizeReasoningDialect(ra.Dialect) != aipapi.NormalizeReasoningDialect(rb.Dialect) {
		return false
	}
	if ra.Text != rb.Text || ra.Signature != rb.Signature {
		return false
	}
	return bytes.Equal(ra.Opaque, rb.Opaque)
}

func validateArtifacts(artifacts []TurnArtifact) error {
	for i, a := range artifacts {
		if a.ReasoningBytes < 0 {
			return fmt.Errorf("%s: artifact[%d] has negative ReasoningBytes", ID, i)
		}
		if a.ID == "" {
			return fmt.Errorf("%s: artifact[%d] missing id", ID, i)
		}
		for j, p := range a.Reasoning {
			if p.BeforeNonReasoningPart < 0 {
				return fmt.Errorf("%s: artifact[%d].Reasoning[%d] invalid placement", ID, i, j)
			}
			if p.Part.Kind != aipapi.PartReasoning || p.Part.Reasoning == nil {
				return fmt.Errorf("%s: artifact[%d].Reasoning[%d] invalid part", ID, i, j)
			}
			cloned := clonePart(p.Part)
			probe := aipapi.Event{Kind: aipapi.EventReasoningPart, Reasoning: cloned.Reasoning}
			if err := aipapi.ValidateEventEnvelope(&probe); err != nil {
				return fmt.Errorf("%s: artifact[%d].Reasoning[%d] invalid envelope", ID, i, j)
			}
		}
	}
	return nil
}
