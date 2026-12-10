package conversationprojection

import (
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// ProjectWithFilteredBaseline derives the two early views from one trajectory.
// The last two results distinguish projected-view failure from baseline failure.
func ProjectWithFilteredBaseline(call aipapi.Call, snap Snapshot) (projected aipapi.Call, evidence *ProjectionEvidence, baseline aipapi.Call, baselineErr, err error) {
	return projectWithFilteredBaseline(nil, call, snap)
}

// ProjectWithFilteredBaselineWithMemo is ProjectWithFilteredBaseline with
// memo-backed atom identity derivation over the single shared trajectory.
func ProjectWithFilteredBaselineWithMemo(m *IdentityMemo, call aipapi.Call, snap Snapshot) (projected aipapi.Call, evidence *ProjectionEvidence, baseline aipapi.Call, baselineErr, err error) {
	return projectWithFilteredBaseline(m, call, snap)
}

func projectWithFilteredBaseline(m *IdentityMemo, call aipapi.Call, snap Snapshot) (projected aipapi.Call, evidence *ProjectionEvidence, baseline aipapi.Call, baselineErr, err error) {
	in := identifyCallWithMemo(call, m)
	if in.itemAuthority {
		filtered, count, err := excludeItems(in.items, snap.NeverBackend)
		if err != nil {
			return aipapi.Call{}, nil, aipapi.Call{}, nil, err
		}
		return renderProjectionPair(call, snap, filtered, count, renderItems)
	}
	filtered, count, err := excludeLegacy(in.legacy, snap.NeverBackend)
	if err != nil {
		return aipapi.Call{}, nil, aipapi.Call{}, nil, err
	}
	return renderProjectionPair(call, snap, filtered, count, renderLegacy)
}

func renderProjectionPair[T any](call aipapi.Call, snap Snapshot, filtered T, count int, render func(aipapi.Call, T, int, Snapshot, carriedAnchors, bool) (aipapi.Call, *ProjectionEvidence, error)) (aipapi.Call, *ProjectionEvidence, aipapi.Call, error, error) {
	projected, evidence, err := render(call, filtered, count, snap, nil, true)
	if err != nil {
		return aipapi.Call{}, nil, aipapi.Call{}, nil, err
	}
	snap.Steering = nil
	baseline, _, baselineErr := render(call, filtered, count, snap, nil, true)
	return projected, evidence, baseline, baselineErr, nil
}

func cloneProjectionView(call aipapi.Call) aipapi.Call {
	out := aipapi.CloneCall(call)
	if out.Extensions != nil && len(out.Extensions) == 0 {
		out.Extensions = make(map[string]jsoncodec.RawMessage)
	}
	if len(out.SemanticExtensions) == 0 {
		out.SemanticExtensions = out.SemanticExtensions[:0:0]
	}
	if len(out.ToolChoice.AllowedTools) == 0 {
		out.ToolChoice.AllowedTools = out.ToolChoice.AllowedTools[:0:0]
	}
	return out
}

// CloneCall normalizes empty legacy slices. Preserve the renderer's exact
// presence without giving either output a writable reference into the input.
func preserveMessagePresence(original, cloned []aipapi.Message) []aipapi.Message {
	if len(original) == 0 {
		return []aipapi.Message{}
	}
	for i, msg := range original {
		if msg.Parts != nil && len(msg.Parts) == 0 {
			cloned[i].Parts = []aipapi.Part{}
		}
		for j, part := range cloned[i].Parts {
			if part.Content != nil && len(part.Content) == 0 {
				cloned[i].Parts[j].Content = jsoncodec.RawMessage{}
			}
		}
	}
	return cloned
}
