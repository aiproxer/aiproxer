package codexclientcompat

import (
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

var foldedPromptMarkers = slices.Concat(
	[]string{"opencode", "compatibility", "harness", "tool", "execute", "todowrite", strings.ToLower(hermesIdentitySentence)},
	piPromptMarkers, droidSystemPromptKeywords,
)

var exactPromptMarkers = []string{openCodeBridgeMarker, piBridgeMarker, droidBridgeMarker, hermesBridgeMarker}

const promptOverlap = len(hermesIdentitySentence) - 1 // all other markers are shorter

type compatText struct {
	folded   map[string]bool
	exact    map[string]bool
	nonBlank bool
}

func readCompatText(messages ...[]aipapi.Message) (compatText, error) {
	text := compatText{folded: make(map[string]bool), exact: make(map[string]bool)}
	for _, group := range messages {
		for _, m := range group {
			for _, p := range m.Parts {
				if p.Kind == aipapi.PartText {
					if err := text.scan(p); err != nil {
						return compatText{}, err
					}
				}
			}
		}
	}
	return text, nil
}

func readCompatTextItems(items []aipapi.Item) (compatText, error) {
	text := compatText{folded: make(map[string]bool), exact: make(map[string]bool)}
	for _, item := range items {
		if item.Kind != aipapi.ItemKindMessage {
			continue
		}
		for _, p := range item.Content {
			if p.Kind == aipapi.ContentPartText {
				if err := text.scanText(p.Text, p.TextBlob); err != nil {
					return compatText{}, err
				}
			}
		}
	}
	return text, nil
}

func (t *compatText) merge(other compatText) {
	for marker, found := range other.folded {
		t.folded[marker] = found
	}
	for marker, found := range other.exact {
		t.exact[marker] = found
	}
	t.nonBlank = t.nonBlank || other.nonBlank
}

func (t *compatText) scan(p aipapi.Part) error {
	return t.scanText(p.Text, p.TextBlob)
}

func (t *compatText) scanText(text string, blob *aipapi.ContentBlob) error {
	if blob == nil {
		t.nonBlank = t.nonBlank || strings.TrimSpace(text) != ""
		findPromptMarkers(t.folded, foldedPromptMarkers, strings.ToLower(text))
		findPromptMarkers(t.exact, exactPromptMarkers, text)
		return nil
	}
	// The original inter-part separator was a newline, absent from every marker.
	// Retain overlap only within a logical part so a spill chunk is not a boundary.
	var exactTail, foldedTail string
	return blobread.WalkText(blob, func(chunk string) {
		t.nonBlank = t.nonBlank || strings.TrimSpace(chunk) != ""
		exactTail = scanPromptChunk(t.exact, exactPromptMarkers, exactTail+chunk)
		foldedTail = scanPromptChunk(t.folded, foldedPromptMarkers, foldedTail+strings.ToLower(chunk))
	})
}

func findPromptMarkers(found map[string]bool, markers []string, text string) {
	for _, marker := range markers {
		if !found[marker] && strings.Contains(text, marker) {
			found[marker] = true
		}
	}
}

func scanPromptChunk(found map[string]bool, markers []string, text string) string {
	findPromptMarkers(found, markers, text)
	return strings.Clone(text[max(0, len(text)-promptOverlap):])
}
