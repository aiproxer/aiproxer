package compactionfacts

import (
	"sync"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// DetectorFacts has the exact retained history boundary and marker facts.
// Interior hashes are available only through Hashes; Summary never exposes a
// partially populated item hash list as complete facts.
type DetectorFacts struct {
	summary RequestFacts
	hashes  func() [][32]byte
}

func (f DetectorFacts) Summary() RequestFacts { return f.summary }
func (f DetectorFacts) Hashes() [][32]byte    { return f.hashes() }

// ReadDetectorFactsFromCall hashes the retained prefix and tail and scans all
// fields. Interior items with blob handles are hashed during the scan, so
// completing the transient hash list never opens a source again. The caller
// must keep the normalized input unchanged until Hashes returns or is dropped.
func ReadDetectorFactsFromCall(call aipapi.Call) (DetectorFacts, error) {
	items := aipapi.NormalizedItems(call)
	b := NewBuilder(call.Invocation.Operation, 0)
	b.AddToolCount(len(call.Tools))
	var missing []int
	for i, item := range items {
		if i < HeuristicPrefixItems || i >= len(items)-HeuristicTailItems || aipapi.HasContentBlobs(aipapi.Call{Items: items[i : i+1]}) {
			if err := b.AddItem(item); err != nil {
				return DetectorFacts{}, err
			}
			continue
		}
		if err := writeItemCanonical(nil, item, b); err != nil {
			return DetectorFacts{}, err
		}
		if item.ToolCall != nil {
			b.AddToolCount(1)
		}
		// These slots are private to the completion closure, never published.
		if err := b.AddItemHash([32]byte{}); err != nil {
			return DetectorFacts{}, err
		}
		missing = append(missing, i)
	}
	summary, err := b.Build()
	if err != nil {
		return DetectorFacts{}, err
	}
	hashes := summary.ItemHashes
	summary.ItemHashes = nil
	return DetectorFacts{summary: summary, hashes: sync.OnceValue(func() [][32]byte {
		for _, i := range missing {
			hashes[i] = HashItem(items[i])
		}
		return hashes
	})}, nil
}

// ReadReusableDetectorFactsFromCall owns the mutable input for the preview/open
// interval and supplies the same exact reuse predicate as full facts.
func ReadReusableDetectorFactsFromCall(call aipapi.Call) (DetectorFacts, func(aipapi.Call) bool, error) {
	snapshot, matches := factsSnapshot(call)
	facts, err := ReadDetectorFactsFromCall(snapshot)
	if err != nil {
		return DetectorFacts{}, nil, err
	}
	return facts, matches, nil
}
