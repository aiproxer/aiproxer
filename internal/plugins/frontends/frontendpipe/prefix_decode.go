package frontendpipe

import (
	"context"
	"io"
	"math"
	"slices"
	"unsafe"

	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
)

type envelopeField struct {
	span    jsonshape.Span
	present bool
}

// historyCapture observes only scanner structure, never protocol semantics.
// Its opt-in caller supplies the codec's exact supported outer vocabulary and
// owns close alongside the request capture. Refusal leaves full cold capture
// and its original scanner errors untouched.
type historyCapture struct {
	known                             []string
	historyField                      string
	outer                             []envelopeField
	items                             []jsonshape.Span
	limiter                           *decodeqos.Limiter
	releaseOuter, releaseItems        func()
	depth                             int
	fallback                          prefixreuse.Decision
	supported, historyArray, complete bool
}

func newHistoryCapture(ctx context.Context, retained *retainedBody, known []string) *historyCapture {
	return newHistoryCaptureField(ctx, retained, known, "messages")
}

func newHistoryCaptureField(ctx context.Context, retained *retainedBody, known []string, field string) *historyCapture {
	if field == "" {
		field = "messages"
	}
	h := &historyCapture{known: known, historyField: field, limiter: retained.limiter, fallback: prefixreuse.DecodeUnsupported}
	if !slices.Contains(known, field) || !slices.Contains(known, "model") || len(known) > math.MaxInt/int(unsafe.Sizeof(envelopeField{})) {
		return h
	}
	release, err := retained.reserve(ctx, int64(len(known))*int64(unsafe.Sizeof(envelopeField{})))
	if err != nil {
		h.fallback = prefixreuse.DecodeBudget
		return h
	}
	h.releaseOuter = release
	h.outer = make([]envelopeField, len(known))
	h.supported = true
	return h
}

// HistoryLayout borrows completed original-body spans for this synchronous decode.
// A context without the capture receipt cannot authorize skipping history parsing.
func (d DecodeContext) HistoryLayout() (jsonshape.Span, []jsonshape.Span) {
	h := d.history
	if h == nil || !h.supported || !h.complete || !h.historyArray {
		return jsonshape.Span{}, nil
	}
	i := slices.Index(h.known, h.historyField)
	if i < 0 || i >= len(h.outer) || !h.outer[i].present {
		return jsonshape.Span{}, nil
	}
	return h.outer[i].span, h.items
}

func (h *historyCapture) retainedBytes() int64 {
	return int64(len(h.outer))*int64(unsafe.Sizeof(envelopeField{})) + int64(cap(h.items))*int64(unsafe.Sizeof(jsonshape.Span{}))
}

func (h *historyCapture) close() {
	if h.releaseOuter != nil {
		h.releaseOuter()
		h.releaseOuter = nil
	}
	if h.releaseItems != nil {
		h.releaseItems()
		h.releaseItems = nil
	}
	h.outer = nil
	h.items = nil
	h.supported = false
}

func (h *historyCapture) onEvent(ctx context.Context, ev jsonshape.Event) {
	if h == nil || !h.supported {
		return
	}
	switch ev.Type {
	case jsonshape.EventObjectStart, jsonshape.EventArrayStart:
		if h.depth == 0 && ev.Type != jsonshape.EventObjectStart {
			h.close()
			return
		}
		h.depth++
	case jsonshape.EventObjectEnd, jsonshape.EventArrayEnd:
		h.depth--
	}
	if ev.TopLevel {
		index := slices.Index(h.known, ev.Key)
		if index < 0 {
			h.close()
			return
		}
		if ev.Key == h.historyField && ev.Type == jsonshape.EventArrayStart {
			h.historyArray = true
		}
		if completeValue(ev.Type) {
			if h.outer[index].present || ev.Key == h.historyField && ev.Type != jsonshape.EventArrayEnd || ev.Key == "model" && ev.Type != jsonshape.EventString {
				h.close()
				return
			}
			h.outer[index] = envelopeField{span: ev.Span, present: true}
		}
	}
	if h.historyArray && h.depth == 2 && !ev.TopLevel && len(ev.Path) == 1 && ev.Path[0] == h.historyField && completeValue(ev.Type) {
		h.appendItem(ctx, ev.Span)
	}
}

func completeValue(t jsonshape.EventType) bool {
	switch t {
	case jsonshape.EventObjectEnd, jsonshape.EventArrayEnd, jsonshape.EventString, jsonshape.EventNumber, jsonshape.EventTrue, jsonshape.EventFalse, jsonshape.EventNull:
		return true
	default:
		return false
	}
}

func (h *historyCapture) appendItem(ctx context.Context, span jsonshape.Span) {
	if len(h.items) == cap(h.items) {
		// Old and replacement capacities overlap until copy finishes.
		capacity := max(8, cap(h.items)*2)
		if capacity <= cap(h.items) || capacity > math.MaxInt/int(unsafe.Sizeof(span)) {
			h.close()
			return
		}
		backing := retainedBody{limiter: h.limiter}
		release, err := backing.reserve(ctx, int64(capacity)*int64(unsafe.Sizeof(span)))
		if err != nil {
			h.fallback = prefixreuse.DecodeBudget
			h.close()
			return
		}
		next := make([]jsonshape.Span, len(h.items), capacity)
		copy(next, h.items)
		if h.releaseItems != nil {
			h.releaseItems()
		}
		h.items, h.releaseItems = next, release
	}
	h.items = append(h.items, span)
}

// projectHistoryBody builds a bounded current wire projection: the exact outer
// controls, one null placeholder for each verified prefix item, and the exact
// unmatched suffix items. Source count and source indexes are preserved so the
// existing codec can skip verified slots while still parsing every current
// control and suffix message. The caller releases the projection after the
// synchronous decode and candidate staging.
func projectHistoryBody(ctx context.Context, c *canonicalCapture, retained *retainedBody, view prefixreuse.HistoryView, prefix prefixreuse.VerifiedPrefix) ([]byte, func(), bool) {
	h := c.history
	if h == nil || !prefix.Present || len(prefix.Items) == 0 || prefix.SourceCount != len(view.Spans) || len(prefix.Items) > len(view.Spans) {
		return nil, nil, false
	}
	index := slices.Index(h.known, h.historyField)
	if index < 0 || index >= len(h.outer) || !h.outer[index].present {
		return nil, nil, false
	}
	history := h.outer[index].span
	end, err := history.End()
	if err != nil || history.Offset < 0 || history.Length < 2 || end > c.size || c.size > math.MaxInt {
		h.fallback = prefixreuse.DecodeUnverifiable
		return nil, nil, false
	}
	size := history.Offset + 1 + (c.size - end) + 1
	for i, span := range view.Spans {
		if i != 0 {
			size++
		}
		if i < len(prefix.Items) {
			size += int64(len("null"))
			continue
		}
		spanEnd, err := span.End()
		if err != nil || span.Offset < history.Offset || span.Length <= 0 || spanEnd > end {
			h.fallback = prefixreuse.DecodeUnverifiable
			return nil, nil, false
		}
		size += span.Length
	}
	if size > int64(math.MaxInt) {
		h.fallback = prefixreuse.DecodeUnverifiable
		return nil, nil, false
	}
	release, err := retained.reserve(ctx, size)
	if err != nil {
		h.fallback = prefixreuse.DecodeBudget
		return nil, nil, false
	}
	body := make([]byte, int(size))
	copySection := func(off, length int64, dst []byte) bool {
		if length == 0 {
			return true
		}
		_, err := io.ReadFull(io.NewSectionReader(view.Source, off, length), dst)
		return err == nil
	}
	start := int(history.Offset)
	pos := 0
	if !copySection(0, history.Offset, body[:start]) {
		release()
		h.fallback = prefixreuse.DecodeUnverifiable
		return nil, nil, false
	}
	pos += start
	body[pos] = '['
	pos++
	for i, span := range view.Spans {
		if i != 0 {
			body[pos] = ','
			pos++
		}
		if i < len(prefix.Items) {
			pos += copy(body[pos:], "null")
			continue
		}
		if !copySection(span.Offset, span.Length, body[pos:pos+int(span.Length)]) {
			release()
			h.fallback = prefixreuse.DecodeUnverifiable
			return nil, nil, false
		}
		pos += int(span.Length)
	}
	body[pos] = ']'
	pos++
	if !copySection(end, c.size-end, body[pos:]) {
		release()
		h.fallback = prefixreuse.DecodeUnverifiable
		return nil, nil, false
	}
	return body, release, true
}

func (c *canonicalCapture) historyView(ctx context.Context) (prefixreuse.HistoryView, bool) {
	h := c.history
	if h == nil || !h.supported || !h.complete || !h.historyArray || c.scanErr != nil || ctx.Err() != nil {
		return prefixreuse.HistoryView{}, false
	}
	model := slices.Index(h.known, "model")
	historyIdx := slices.Index(h.known, h.historyField)
	if model < 0 || historyIdx < 0 || !h.outer[model].present || !h.outer[historyIdx].present {
		return prefixreuse.HistoryView{}, false
	}
	return prefixreuse.HistoryView{Source: captureReaderAt{ctx: ctx, c: c}, Size: c.size, Spans: h.items, Present: true}, true
}
