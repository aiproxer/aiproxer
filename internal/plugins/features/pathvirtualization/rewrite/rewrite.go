package rewrite

// This file implements the call walk of design.md 231-252: the one pure step that
// both outbound passes share, over ordered canonical items.
//
// The walk is driven by the canonical surface shape, never by a flag a caller sets,
// and it reads the input while writing a published copy. That is what makes the step
// pure: a rewrite either changes nothing and republishes the call it was given, or it
// publishes a deep copy in which only selected payloads differ, and it never modifies
// a byte the caller owns.
//
// A tool name is the only authority that selects anything, and it is exact: the
// canonical resolver answers a name or nothing, and a near-miss spelling reaches no
// profile. A tool call additionally offers its declared argument schema to the
// optional inference step, so requirement 2.1's "safely inferred" half is reachable
// here, while a result surface never does, because a result has no declared schema
// and requirement 3.2 keeps result selectors explicit.
//
// A result's opaque text is the one place where the resolved policy can reach bytes
// no selector names, and it stays exact in the same way: only the opaque mode an
// exact profile declared can turn it on, and the recognizer that mode selects then
// proves line by line which bytes are locations. Every other opaque surface, and
// every opaque surface of every tool no profile claims, comes back unchanged.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/plugins/features/pathvirtualization"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// Rewriter is the pure canonical outbound rewriter.
//
// It holds one workspace-bound mapping and one compiled profile policy, both
// immutable after construction, so a single rewriter may be shared by every request
// of a generation without synchronization. The zero value and a nil pointer are both
// inactive: they publish the call they were given unchanged.
type Rewriter struct {
	// mapping decides what a value means as a filesystem locator. It is the only
	// authority on whether a real-root prefix is present and ends on a segment
	// boundary, and it is the only place an alias is ever produced.
	mapping pathvirtualization.Mapping
	// resolver answers the exact-name profile precedence for one tool. Its nil
	// receiver is safe and publishes no selector, which is the answer for a tool no
	// layer claims.
	resolver *pathvirtualization.Resolver
	// mode decides whether a detected replacement is published or only measured
	// (requirement 7.2). It is read in exactly one place — the publication gate —
	// so the two modes cannot drift apart in what they detect (requirement 7.3).
	mode Mode
}

// New binds one mapping to one compiled profile policy.
//
// It cannot fail. Both arguments are values with no failure mode: a mapping whose
// alias is not shorter than its root simply leaves every surface unchanged, and a
// nil resolver publishes no selector, so a caller that has no policy yet binds a
// rewriter that is off rather than one that guesses.
//
// The rewriter it returns is in rewrite mode, so this is the measuring deployment's
// one-line change to audit; NewWithMode is the same binding with the mode explicit.
func New(mapping pathvirtualization.Mapping, resolver *pathvirtualization.Resolver) *Rewriter {
	return NewWithMode(mapping, resolver, ModeRewrite)
}

// RewriteCall returns the call with every selected path value replaced by its alias.
//
// The returned call is the input itself when nothing changed, and a new deep copy
// when something did; the input is never modified either way. Unchanged immutable
// blobs keep their request-scoped handles. A caller can keep using the call it passed in.
//
// In audit mode no replacement is ever published, so the returned call is always the
// input call while the statistics still report what a rewrite would have done to it
// (requirement 7.3). The measurement is the rewrite's own: this walk is identical in
// both modes, so the two cannot disagree about the same input.
//
// On an unexpected transformation failure the returned call is the input, the
// statistics are zero, and the error is non-nil. That is the fail-open contract the
// outbound pass needs: a request whose paths could not be rewritten must still reach
// the backend with real paths rather than not reach it at all.
func (r *Rewriter) RewriteCall(call *aipapi.Call) (*aipapi.Call, Stats, error) {
	if call == nil {
		return nil, Stats{}, nil
	}
	if r == nil {
		// An inactive rewriter is a no-op rather than a failure: the call is already
		// canonical and the statistics are empty.
		return call, Stats{}, nil
	}
	walk := &callWalker{rewriter: r, in: call}
	walk.run()
	if walk.err != nil {
		return call, Stats{}, walk.err
	}
	stats := walk.acc.stats()
	// All surface handlers build the same candidate. Only this boundary can
	// publish it, including wrapped arguments.
	if walk.out == nil || !walk.publishes() {
		return call, stats, nil
	}
	return walk.out, stats, nil
}

// callWalker carries one rewrite across a call: the input it reads, the published
// copy it writes on first change, the running accounting, the resolutions it has
// already made, and the first failure.
//
// The resolution memo is the only field here that grows with the input, and it is
// deliberately walk-local rather than rewriter-local: see resolve.go.
type callWalker struct {
	rewriter *Rewriter
	in       *aipapi.Call
	out      *aipapi.Call
	acc      account
	resolved map[resolutionKey]pathvirtualization.Resolved
	err      error
	// callIDsIndexed records that the historical call-ID index below has been
	// built for this walk. It is built lazily, on the first unnamed result,
	// so trajectories whose results all name their tools pay nothing for it.
	callIDsIndexed bool
	// callIDNames maps one historical call ID to the exact tool name the
	// trajectory attributes to it. A call ID claimed by two different names
	// is ambiguous and lives in callIDAmbiguous instead, never here.
	callIDNames map[string]string
	// callIDAmbiguous marks call IDs two different tool names claim. Either
	// name could be right, so neither is used and the result keeps its
	// pass-through.
	callIDAmbiguous map[string]bool
}

// working returns the published call, cloning the input on first use.
//
// Reads always come from the input and writes always go to the clone, so the two
// stay in step: a surface already rewritten is never read again, and every surface
// the clone does not receive is a byte-for-byte copy of the input's.
func (w *callWalker) working() *aipapi.Call {
	if w.out == nil {
		// The canonical clone is a deep copy, so the published call can never be
		// reached through a payload byte the input still owns.
		clone := aipapi.CloneCall(*w.in)
		w.out = &clone
	}
	return w.out
}

// run walks the ordered trajectory once.
func (w *callWalker) run() {
	if w.rewriter.mapping.VirtualRoot == "" {
		// Requirement 1.4: an alias that does not shorten the root leaves outbound
		// virtualization inactive. The state belongs to the whole call, so it is
		// recorded once instead of once per surface.
		w.acc.skip(SkipReasonMappingInactive)
		return
	}
	w.rewriteItems()
}

// rewriteItems walks ordered item authority.
func (w *callWalker) rewriteItems() {
	for i := range w.in.Items {
		if w.err != nil {
			// One failure ends the walk: a caller that fails open publishes the input
			// call, so a partially rewritten result could never escape.
			return
		}
		item := &w.in.Items[i]
		switch {
		case item.Kind == aipapi.ItemKindToolCall && item.ToolCall != nil:
			w.rewriteToolCall(item.ToolCall.Name, []byte(item.ToolCall.Arguments),
				func(raw []byte) {
					call := w.working().Items[i].ToolCall
					call.Arguments = string(raw)
					call.CustomArgumentJSON = ""
				})
		case item.Kind == aipapi.ItemKindToolResult && item.ToolResult != nil:
			w.rewriteToolResult(i, item.ToolResult)
		}
		// Every other item kind is ordinary conversation content: a message, a
		// reference, reasoning, compaction, or an extension. This feature never
		// inspects or rewrites any of it (requirement 2.7).
	}
}

// rewriteToolCall resolves one tool's policy and rewrites its argument payload.
func (w *callWalker) rewriteToolCall(toolName string, arguments []byte, assign func([]byte)) {
	// Only an argument surface offers its declared schema to the inference step: it
	// is the one surface the tool contract declares, and it is what makes a safely
	// inferred location reachable at all (requirement 2.1). The resolution itself is
	// memoized per pass, so a tool no profile claims does not have its declared
	// schema re-walked once per occurrence (requirements.md 9.3, 9.4).
	resolved := w.resolveToolCall(toolName)
	w.rewritePayload(arguments, resolved.ArgPointers, assign)
}

// unwrapJSONString reports whether raw is a JSON string and, when it is, the
// document it wraps. A non-string payload is returned unchanged with false, so
// callers that only special-case the wrapped spelling fall through to the
// ordinary path.
func unwrapJSONString(raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return raw, false
	}
	var inner string
	if err := jsoncodec.Unmarshal(trimmed, &inner); err != nil {
		return raw, false
	}
	return []byte(inner), true
}

// toolNameForCallID resolves an unnamed result's tool through the historical
// call carrying its call ID.
//
// The index is built lazily from this walk's own tool-call items, so it can never
// disagree with the trajectory being rewritten. A call ID claimed by two
// different tool names is ambiguous and resolves to nothing, and an unknown
// call ID resolves to nothing: both keep the result's pass-through rather
// than guessing a profile.
func (w *callWalker) toolNameForCallID(callID string) (string, bool) {
	if callID == "" {
		return "", false
	}
	if !w.callIDsIndexed {
		w.callIDsIndexed = true
		w.buildCallIDIndex()
	}
	if w.callIDAmbiguous[callID] {
		return "", false
	}
	name, ok := w.callIDNames[callID]
	return name, ok
}

// buildCallIDIndex records every exact tool name this trajectory attributes to
// a call ID. The walk's input is never modified, so the index is a read-only
// view of it; the entry count is bounded by the trajectory's own item and part
// counts, which canonical validation already bounds.
func (w *callWalker) buildCallIDIndex() {
	claim := func(callID, name string) {
		if callID == "" || name == "" {
			return
		}
		if w.callIDNames == nil {
			w.callIDNames = make(map[string]string)
		}
		if w.callIDAmbiguous == nil {
			w.callIDAmbiguous = make(map[string]bool)
		}
		if prev, seen := w.callIDNames[callID]; seen {
			if prev != name {
				w.callIDAmbiguous[callID] = true
				delete(w.callIDNames, callID)
			}
			return
		}
		w.callIDNames[callID] = name
	}
	for i := range w.in.Items {
		item := &w.in.Items[i]
		if item.Kind == aipapi.ItemKindToolCall && item.ToolCall != nil {
			claim(item.ToolCall.CallID, item.ToolCall.Name)
		}
	}
}

// Text Output and every text-bearing content part are opaque, so they reach only
// the bounded recognizer of the tool's declared mode and are otherwise left exactly
// as they arrived. A JSON content part is the structured surface requirement 2.2 and
// 3.2 address, and it is rewritten only through an explicitly selected location.
// rewriteToolResult handles the item-authoritative result surfaces.
func (w *callWalker) rewriteToolResult(index int, result *aipapi.ToolResultItem) {
	if w.err != nil {
		return
	}
	// A result has no declared schema, so nothing is offered to the inference step:
	// requirement 3.2 keeps structured result selection explicit. The memo entry is
	// therefore separate from the same name's argument-surface entry; see resolve.go.
	//
	// A result that names no tool resolves through its historical call ID when
	// exactly one call in this trajectory carries it. Decoders for several
	// frontends produce results with a call ID and no tool name; without the
	// lookup, configured structured-result and opaque-result rewriting silently
	// misses those histories.
	name := result.Name
	if name == "" {
		name, _ = w.toolNameForCallID(result.CallID)
	}
	resolved := w.resolveToolResult(name)
	if result.RawOutput {
		if result.OutputBlob != nil || !isAbsentOrNullPayload([]byte(result.Output)) {
			w.rewriteResultJSON([]byte(result.Output), result.OutputBlob, resolved.ResultJSONPointers,
				true, func(raw []byte) {
					result := w.working().Items[index].ToolResult
					result.Output, result.OutputBlob = string(raw), nil
				})
		}
		return
	}
	w.rewriteResultText(result.Output, result.OutputBlob, resolved.OpaqueResultMode,
		func(raw string) {
			result := w.working().Items[index].ToolResult
			result.Output, result.OutputBlob = raw, nil
		})
	for j := range result.Parts {
		part := result.Parts[j]
		switch part.Kind {
		case aipapi.ContentPartJSON:
			w.rewriteResultJSON([]byte(part.Text), part.TextBlob, resolved.ResultJSONPointers,
				false, func(raw []byte) {
					part := &w.working().Items[index].ToolResult.Parts[j]
					part.Text, part.TextBlob = string(raw), nil
				})
		case aipapi.ContentPartToolResult, aipapi.ContentPartText:
			w.rewriteResultText(part.Text, part.TextBlob, resolved.OpaqueResultMode,
				func(raw string) {
					part := &w.working().Items[index].ToolResult.Parts[j]
					part.Text, part.TextBlob = raw, nil
				})
		default:
			// An image, file, or extension part carries no structured result
			// surface and no text payload, so there is nothing to select or to
			// recognize.
		}
	}
}

func (w *callWalker) rewriteResultJSON(inline []byte, blob *aipapi.ContentBlob, pointers pathvirtualization.SelectorSet, nullIsAbsent bool, assign func([]byte)) {
	if w.err != nil {
		return
	}
	if blob != nil {
		if nullIsAbsent && blob.Len() == 0 {
			return
		}
		if len(pointers) == 0 {
			w.acc.skip(SkipReasonNoSelectors)
			return
		}
		var inspected bool
		inspected, w.err = w.inspectResultJSON(blob, pointers, nullIsAbsent)
		if inspected || w.err != nil {
			return
		}
		inline, w.err = blobread.Read(blob, aipapi.MaxPartJSONBytes)
		if w.err != nil || (nullIsAbsent && isAbsentOrNullPayload(inline)) {
			return
		}
	}
	w.rewritePayload(inline, pointers, assign)
}

func (w *callWalker) rewriteResultText(inline string, blob *aipapi.ContentBlob, mode pathvirtualization.OpaqueResultMode, assign func(string)) {
	if w.err != nil {
		return
	}
	if blob != nil && blob.Len() > 0 {
		if !modeRecognizesOpaque(mode) {
			w.acc.skip(SkipReasonOpaqueResultUnchanged)
			return
		}
		var eligible bool
		eligible, w.err = w.rewriter.opaqueBlobHasPath(blob, mode)
		if w.err != nil {
			return
		}
		if !eligible {
			w.acc.skip(SkipReasonOpaqueResultBounded)
			return
		}
		inline, w.err = blobread.ReadText(blob, aipapi.MaxPartTextBytes)
		if w.err != nil {
			return
		}
	}
	if inline != "" {
		w.rewriteOpaque(inline, mode, assign)
	}
}

// pathPrefix holds just enough of a decoded value to check the mapping's
// root and its following segment boundary.
type pathPrefix struct {
	mapping pathvirtualization.Mapping
	bytes   []byte
}

func (p *pathPrefix) Write(in []byte) (int, error) {
	size := min(len(in), cap(p.bytes)-len(p.bytes))
	p.bytes = append(p.bytes, in[:size]...)
	return len(in), nil
}

func (p *pathPrefix) matches() bool {
	_, ok := p.mapping.VirtualizePath(string(p.bytes))
	return ok
}

func (r *Rewriter) opaqueBlobHasPath(blob *aipapi.ContentBlob, mode pathvirtualization.OpaqueResultMode) (bool, error) {
	if blob.Len() > aipapi.MaxPartTextBytes {
		return false, blobread.ErrLimit
	}
	prefix := pathPrefix{mapping: r.mapping, bytes: make([]byte, 0, len(r.mapping.RealRoot)+1)}
	var found, invalid bool
	tokens := 0
	endToken := func() {
		if len(prefix.bytes) == 0 {
			return
		}
		tokens++
		invalid = invalid || !prefix.matches() || (mode == pathvirtualization.OpaqueResultModePathLines && tokens > 1)
		prefix.bytes = prefix.bytes[:0]
	}
	endLine := func() {
		endToken()
		found = found || (!invalid && tokens > 0)
		tokens, invalid = 0, false
	}
	err := blobread.Walk(blob, func(chunk []byte) error {
		for i, b := range chunk {
			switch {
			case found:
				return nil
			case b == lineFeed:
				endLine()
			case invalid:
			case isTokenDelimiter(b):
				endToken()
			default:
				_, _ = prefix.Write(chunk[i : i+1])
			}
		}
		return nil
	})
	endLine()
	return found, err
}

// resultSelector records the shape at a configured pointer. A duplicate value
// resets its subtree, matching encoding/json's last-member resolution.
type resultSelector struct {
	children            map[string]*resultSelector
	kind                blobread.JSONEventType
	present, allStrings bool
	arrayLen            int
}

func (s *resultSelector) reset() {
	s.present, s.allStrings, s.arrayLen = false, false, 0
	for _, child := range s.children {
		child.reset()
	}
}

func (s *resultSelector) skip() pathvirtualization.SelectorSkip {
	switch {
	case !s.present:
		return pathvirtualization.SelectorSkipUnresolved
	case s.kind == blobread.JSONString:
		return pathvirtualization.SelectorSkipNone
	case s.kind == blobread.JSONObjectStart:
		return pathvirtualization.SelectorSkipObject
	case s.kind == blobread.JSONArrayStart:
		if s.allStrings {
			return pathvirtualization.SelectorSkipNone
		}
		return pathvirtualization.SelectorSkipNotStringArray
	default:
		return pathvirtualization.SelectorSkipNotString
	}
}

type resultContainer struct {
	selector *resultSelector
	kind     blobread.JSONEventType
	index    int
}

func visitResultJSON(blob *aipapi.ContentBlob, root *resultSelector, shape bool, selected map[*resultSelector]struct{}, prefix *pathPrefix) (bool, error) {
	var stack []resultContainer
	matched := false
	handle := func(e blobread.JSONEvent) error {
		switch e.Type {
		case blobread.JSONKey:
			return nil
		case blobread.JSONArrayEnd, blobread.JSONObjectEnd:
			stack = stack[:len(stack)-1]
			return nil
		}
		node := root
		arraySelected := false
		if len(stack) > 0 {
			parent := &stack[len(stack)-1]
			node = nil
			if parent.selector != nil {
				key := e.Key
				if parent.kind == blobread.JSONArrayStart {
					if shape {
						parent.selector.arrayLen++
						parent.selector.allStrings = parent.selector.allStrings && e.Type == blobread.JSONString
					} else if _, ok := selected[parent.selector]; ok {
						arraySelected = parent.selector.kind == blobread.JSONArrayStart && parent.index < parent.selector.arrayLen
					}
					if len(parent.selector.children) > 0 {
						key = strconv.Itoa(parent.index)
					}
				}
				node = parent.selector.children[key]
			}
			parent.index++
		}
		if shape && node != nil {
			node.reset()
			node.present, node.kind, node.allStrings = true, e.Type, e.Type == blobread.JSONArrayStart
		}
		if e.Type == blobread.JSONObjectStart || e.Type == blobread.JSONArrayStart {
			stack = append(stack, resultContainer{selector: node, kind: e.Type})
		}
		if !shape && e.Type == blobread.JSONString && !matched {
			_, direct := selected[node]
			if arraySelected || direct && node.kind == blobread.JSONString {
				matched = prefix.matches()
			}
		}
		return nil
	}
	var startString func() io.Writer
	if !shape {
		startString = func() io.Writer {
			prefix.bytes = prefix.bytes[:0]
			return prefix
		}
	}
	err := blobread.ScanJSON(context.Background(), blob, handle, startString)
	return matched, err
}

// inspectResultJSON records the existing selector outcome in bounded space.
// Replay the original document only when an eligible path needs byte splicing
// or the stricter streaming JSON scanner cannot represent the raw carrier.
func (w *callWalker) inspectResultJSON(blob *aipapi.ContentBlob, pointers pathvirtualization.SelectorSet, nullIsAbsent bool) (bool, error) {
	if blob.Len() > aipapi.MaxPartJSONBytes {
		return false, blobread.ErrLimit
	}
	root := &resultSelector{}
	targets := make([]*resultSelector, 0, len(pointers))
	for _, pointer := range pointers {
		node := root
		for _, token := range pointer.Tokens() {
			if node.children == nil {
				node.children = make(map[string]*resultSelector)
			}
			child := node.children[token]
			if child == nil {
				child = &resultSelector{}
				node.children[token] = child
			}
			node = child
		}
		targets = append(targets, node)
	}
	if _, err := visitResultJSON(blob, root, true, nil, nil); err != nil {
		if errors.Is(err, aipapi.ErrContentBlobRead) {
			return false, err
		}
		return false, nil
	}
	if root.kind == blobread.JSONNull && blob.Len() == 4 {
		if !nullIsAbsent {
			w.acc.skip(SkipReasonPayloadAbsent)
		}
		return true, nil
	}
	if root.kind != blobread.JSONObjectStart {
		w.acc.skip(SkipReasonPayloadNotObject)
		return true, nil
	}
	selected := make(map[*resultSelector]struct{}, len(targets))
	var skips []pathvirtualization.SelectorSkip
	for _, node := range targets {
		if reason := node.skip(); reason != pathvirtualization.SelectorSkipNone {
			skips = append(skips, reason)
		} else {
			selected[node] = struct{}{}
		}
	}
	if len(selected) > 0 && w.rewriter.mapping.VirtualRoot != "" {
		prefix := pathPrefix{mapping: w.rewriter.mapping, bytes: make([]byte, 0, len(w.rewriter.mapping.RealRoot)+1)}
		matched, err := visitResultJSON(blob, root, false, selected, &prefix)
		if err != nil {
			return false, err
		}
		if matched {
			return false, nil
		}
	}
	for _, reason := range skips {
		w.acc.skip(selectorSkipReason(reason))
	}
	return true, nil
}

// rewritePayload applies one selector set to one payload and publishes the result.
//
// A surface with no selector at all is reported as such: that is the required answer
// for an unknown tool, and it is what keeps requirement 3.8's refusal of opaque
// rewriting for unknown tools visible without inspecting anything.
func (w *callWalker) rewritePayload(payload []byte, pointers pathvirtualization.SelectorSet, assign func([]byte)) {
	if w.err != nil {
		return
	}
	if len(pointers) == 0 {
		w.acc.skip(SkipReasonNoSelectors)
		return
	}
	rewritten, changed, err := w.rewriter.rewriteDocument(payload, pointers, &w.acc)
	if err != nil {
		w.err = err
		return
	}
	if changed {
		assign(rewritten)
	}
}

// rewriteOpaque applies the bounded recognizer of a declared opaque mode to one
// opaque result payload and publishes the result.
//
// The mode is the whole authority: it comes from the exact profile that claimed this
// tool, the disabled value rewrites nothing, and the recognizer itself decides which
// lines it can prove. A payload with no unambiguous location records its bounded
// reason inside the recognizer and is published unchanged.
func (w *callWalker) rewriteOpaque(text string, mode pathvirtualization.OpaqueResultMode, assign func(string)) {
	if w.err != nil {
		return
	}
	rewritten, changed := w.rewriter.rewriteOpaqueText(text, mode, &w.acc)
	if changed {
		assign(rewritten)
	}
}

// publishes is the single outbound publication policy. Undefined modes measure
// without publishing, just like audit.
func (w *callWalker) publishes() bool { return w.rewriter.mode == ModeRewrite }

// declaredSchema returns the declared argument schema of the exact-named tool, or
// nil when the call declares no such tool.
//
// The comparison is byte-exact, matching the authority the profile layers use, so a
// near-miss spelling never hands one tool's schema to the inference step on behalf of
// another. A tool that declares no schema gives the step nothing to prove, which is
// what keeps an unknown tool from acquiring selectors by accident.
func (w *callWalker) declaredSchema(toolName string) []byte {
	if toolName == "" {
		return nil
	}
	for _, tool := range w.in.Tools {
		if tool.Name == toolName {
			return tool.Parameters
		}
	}
	return nil
}
