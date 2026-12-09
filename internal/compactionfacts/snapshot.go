package compactionfacts

import (
	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// ReadReusableFactsFromCall builds facts from an isolated normalized trajectory
// and returns a request-local proof that those facts still describe a call.
// The proof retains the snapshot until the logical request opens or fails.
func ReadReusableFactsFromCall(call aipapi.Call) (RequestFacts, func(aipapi.Call) bool, error) {
	snapshot, matches := factsSnapshot(call)
	facts, err := ReadFactsFromCall(snapshot)
	if err != nil {
		return RequestFacts{}, nil, err
	}
	return facts, matches, nil
}

func factsSnapshot(call aipapi.Call) (aipapi.Call, func(aipapi.Call) bool) {
	items := aipapi.CloneCall(aipapi.Call{Items: aipapi.NormalizedItems(call)}).Items
	op, toolCount := call.Invocation.Operation, len(call.Tools)
	return aipapi.Call{Invocation: call.Invocation, Tools: call.Tools, Items: items}, func(current aipapi.Call) bool {
		return current.Invocation.Operation == op && len(current.Tools) == toolCount && blobread.EqualItems(items, aipapi.NormalizedItems(current))
	}
}
