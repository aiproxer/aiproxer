package runtime

import (
	"slices"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// cloneCallSharingToolParameters behaves like aipapi.CloneCall except that
// ToolDef.Parameters bytes are shared with the source. The Tools slice, each
// ToolDef struct (including its Custom format), and every other field
// CloneCall clones are still cloned, so replacing Tools or assigning a
// tool's fields on either call never reaches the other; only an in-place
// write to Parameters bytes would. Callers must keep both calls inside one
// request and rely on the invariant that Parameters bytes are never written
// in place: transforms replace the Tools slice or a tool's Parameters field
// wholesale. A copy that crosses a request boundary must use aipapi.CloneCall.
// Shared Parameters headers are clipped to their length, so an append to a
// clone's Parameters reallocates instead of writing into shared backing.
func cloneCallSharingToolParameters(c aipapi.Call) aipapi.Call {
	tools := c.Tools
	c.Tools = nil
	cloned := aipapi.CloneCall(c)
	cloned.Tools = cloneToolsSharingParameters(tools)
	return cloned
}

func cloneToolsSharingParameters(in []aipapi.ToolDef) []aipapi.ToolDef {
	if in == nil {
		return nil
	}
	out := make([]aipapi.ToolDef, len(in))
	copy(out, in)
	for i := range out {
		if in[i].Custom != nil {
			out[i].Custom = new(*in[i].Custom)
		}
		out[i].Parameters = slices.Clip(in[i].Parameters)
	}
	return out
}
