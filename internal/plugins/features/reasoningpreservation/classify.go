package reasoningpreservation

import (
	"bytes"
	"fmt"

	"github.com/aiproxer/aiproxer/internal/plugins/protocols/chatreasoning"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

type Classification string

const (
	ClassMissing     Classification = "missing"
	ClassPreserved   Classification = "preserved"
	ClassLossyEcho   Classification = "lossy_echo"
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
	nonReasoning := 0
	matched := 0
	equal := true
	for _, p := range msg.Parts {
		if p.Kind != aipapi.PartReasoning {
			nonReasoning++
			continue
		}
		if p.Reasoning == nil {
			return "", fmt.Errorf("%s: nil reasoning payload", ID)
		}
		if equal && (matched >= len(art.Reasoning) ||
			art.Reasoning[matched].BeforeNonReasoningPart != nonReasoning ||
			!reasoningPartsEqual(p, art.Reasoning[matched].Part)) {
			equal = false
		}
		matched++
	}
	if matched == 0 {
		return ClassMissing, nil
	}
	if equal && matched == len(art.Reasoning) {
		return ClassPreserved, nil
	}
	// Lossy-echo is the cold path: only a count-matching mismatch can
	// qualify (isLossyEcho requires equal lengths), so the borrowed
	// placements are collected here instead of on every turn.
	if matched == len(art.Reasoning) {
		clientPlaced := make([]PlacedReasoning, 0, matched)
		nonReasoning = 0
		for _, p := range msg.Parts {
			if p.Kind != aipapi.PartReasoning {
				nonReasoning++
				continue
			}
			clientPlaced = append(clientPlaced, PlacedReasoning{BeforeNonReasoningPart: nonReasoning, Part: p})
		}
		if isLossyEcho(clientPlaced, art.Reasoning) {
			return ClassLossyEcho, nil
		}
	}
	return ClassConflicting, nil
}

// isLossyEcho reports whether the client reasoning is a derivable lossy
// projection of the artifact: same placement count, and per corresponding
// reasoning part (by ordinal among reasoning parts, regardless of the
// recorded boundary the upgrade restores) at least one identity proof —
// a non-empty equal provider ID, or non-empty string-equal extracted
// plaintext (chatreasoning.PlaintextOf on both sides, no trimming beyond
// that extraction). The proofs are alternatives: an equal provider ID
// upgrades even when the extracted plaintexts differ (frontend-trimmed
// or glued echoes), while differing/absent ID with differing plaintext
// stays conflicting. A part where both sides carry a signature, or both
// carry encrypted content, and the values differ is a conflict, not a
// lossy projection, even when an ID or plaintext proof also holds.
//
// Ineligibility here never excludes a candidate: the turn simply stays
// conflicting and untouched. Explicit JSON null encrypted_content
// counts as absent, not as a differing ciphertext. Only a turn
// classified lossy_echo whose
// artifact the candidate cannot represent follows on_unrepresentable,
// exactly like a missing restore.
// encryptedPresent reports whether rp carries actual ciphertext. An
// explicit JSON null is the standard wire form for cleared
// encrypted_content: presence without payload, never a conflicting
// ciphertext on either side.
func encryptedPresent(rp *aipapi.ReasoningPart) bool {
	if !rp.EncryptedContentPresent {
		return false
	}
	v := bytes.TrimSpace(rp.EncryptedContent)
	return len(v) > 0 && string(v) != "null"
}

func isLossyEcho(client, artifact []PlacedReasoning) bool {
	if len(client) == 0 || len(client) != len(artifact) {
		return false
	}
	for i := range client {
		cp, ap := client[i].Part.Reasoning, artifact[i].Part.Reasoning
		if cp == nil || ap == nil {
			return false
		}
		ce, ae := effectiveReasoningPart(cp), effectiveReasoningPart(ap)
		if ce.Signature != "" && ae.Signature != "" && ce.Signature != ae.Signature {
			return false
		}
		if encryptedPresent(ce) && encryptedPresent(ae) && !bytes.Equal(ce.EncryptedContent, ae.EncryptedContent) {
			return false
		}
		idMatch := ce.ID != "" && ce.ID == ae.ID
		clientPlain := chatreasoning.PlaintextOf(ce)
		plainMatch := clientPlain != "" && clientPlain == chatreasoning.PlaintextOf(ae)
		if !idMatch && !plainMatch {
			return false
		}
	}
	return true
}

// effectiveReasoningPart returns rp with canonical carriers
// backfilled from a Responses item envelope when one canonizes, so ID,
// plaintext, and encrypted comparisons all read the same backfilled view
// restore would insert. The input part is never mutated: when no
// envelope backfill applies (the restoreReasoningPart precondition)
// rp itself is returned, so callers must treat the result as read-only.
func effectiveReasoningPart(rp *aipapi.ReasoningPart) *aipapi.ReasoningPart {
	if rp == nil {
		return nil
	}
	if len(rp.Opaque) == 0 || aipapi.NormalizeReasoningDialect(rp.Dialect) != aipapi.ReasoningDialectOpenAIResponsesItemV1 {
		return rp
	}
	clone := cloneReasoningPartForView(rp)
	restoreReasoningPart(clone)
	return clone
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
	// Exactness includes the Summary/Content/EncryptedContent carriers
	// (presence and bytes) on the backfilled view: a client echo that
	// dropped encrypted content is not preserved even when its text and
	// envelope match, which is what makes it a lossy echo instead.
	ra, rb := effectiveReasoningPart(a.Reasoning), effectiveReasoningPart(b.Reasoning)
	if aipapi.NormalizeReasoningDialect(ra.Dialect) != aipapi.NormalizeReasoningDialect(rb.Dialect) {
		return false
	}
	// Identity: an artifact carrying a provider ID must find that same
	// ID in the echo. A dropped or altered ID is not preserved even
	// when every carrier matches (carrier-only artifacts have no
	// Opaque to differ on); the echo then falls through to the lossy
	// upgrade, which restores the stored identity. A client-only ID
	// (the artifact carries none) does not falsify exactness.
	if rb.ID != "" && ra.ID != rb.ID {
		return false
	}
	if ra.Text != rb.Text || ra.Signature != rb.Signature {
		return false
	}
	if ra.SummaryPresent != rb.SummaryPresent || !bytes.Equal(ra.Summary, rb.Summary) {
		return false
	}
	if ra.ContentPresent != rb.ContentPresent || !bytes.Equal(ra.Content, rb.Content) {
		return false
	}
	if ra.EncryptedContentPresent != rb.EncryptedContentPresent || !bytes.Equal(ra.EncryptedContent, rb.EncryptedContent) {
		return false
	}
	return bytes.Equal(ra.Opaque, rb.Opaque)
}

func validateArtifacts(artifacts []TurnArtifact) error {
	for i, a := range artifacts {
		if err := validateArtifact(i, a); err != nil {
			return err
		}
	}
	return nil
}

func validateArtifact(i int, a TurnArtifact) error {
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
		probe := aipapi.Event{Kind: aipapi.EventReasoningPart, Reasoning: p.Part.Reasoning}
		if err := aipapi.ValidateEventEnvelope(&probe); err != nil {
			return fmt.Errorf("%s: artifact[%d].Reasoning[%d] invalid envelope", ID, i, j)
		}
	}
	return nil
}
