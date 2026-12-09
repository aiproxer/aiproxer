package prefixreuse

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"unsafe"

	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

var ErrUnavailable = errors.New("prefix reuse: unverifiable history")

// HistoryView borrows the independent current capture for this synchronous
// operation only. The caller must complete the original full shape/limit scan
// and reject unsupported/ambiguous outer envelopes before constructing a view.
// Spans include every complete source item, including items omitted by decoding.
type HistoryView struct {
	Source  io.ReaderAt
	Size    int64
	Spans   []jsonshape.Span
	Present bool
}

type DecodeOutcome uint8

const (
	DecodedMessage DecodeOutcome = iota + 1
	OmittedEmptyAssistant
	OmittedMalformedHistory
)

// DecodedItem is codec-supplied coverage, not another semantic decoder. An
// omitted item must have a zero Message. Errors cannot be cached as successes.
type DecodedItem struct {
	SourceIndex int
	Outcome     DecodeOutcome
	Message     aipapi.Message
}

type historyItem struct {
	span    jsonshape.Span
	decoded DecodedItem
}

// VerifiedPrefix owns its backing independently of the lease and capture. It
// carries no envelope controls, session authority, retained handle or reader.
type VerifiedPrefix struct {
	Items               []DecodedItem
	SourceCount         int
	RetainedSourceCount int
	Present             bool
}

func (v HistoryView) valid() bool {
	if !v.Present || v.Source == nil || v.Size < 0 {
		return false
	}
	var end int64
	for _, span := range v.Spans {
		next, err := span.End()
		if err != nil || span.Offset < end || span.Length <= 0 || next > v.Size {
			return false
		}
		end = next
	}
	return true
}

// StageDecoded reserves every retained allocation before copying. No current
// capture, context, metadata map, blob or spare slice capacity is retained.
func (s *Store) StageDecoded(ctx context.Context, in ProbeInput, current HistoryView, decoded []DecodedItem) (*Candidate, bool) {
	if ctx.Err() != nil || !current.valid() || len(decoded) == 0 || len(decoded) != len(current.Spans) {
		return nil, false
	}
	rawBytes, ok := spanBytes(current.Spans)
	if !ok {
		return nil, false
	}
	n, ok := decodedBytes(decoded, 0)
	if !ok {
		return nil, false
	}
	n, ok = checkedAdd(n, rawBytes)
	if !ok {
		return nil, false
	}
	c, ok := s.stage(ctx, in, stageSpec{own: true, present: current.Present, rawBytes: rawBytes, dataBytes: n})
	if !ok {
		return nil, false
	}
	complete := false
	defer func() {
		if !complete {
			c.Discard()
		}
	}()
	e := c.entry
	seg := e.segs[0]
	seg.items = make([]historyItem, len(decoded))
	var offset int64
	for i, span := range current.Spans {
		if ctx.Err() != nil {
			return nil, false
		}
		dst := seg.raw[offset : offset+span.Length]
		if _, err := io.ReadFull(io.NewSectionReader(current.Source, span.Offset, span.Length), dst); err != nil {
			return nil, false
		}
		seg.items[i] = historyItem{span: jsonshape.Span{Offset: offset, Length: span.Length}, decoded: cloneItem(decoded[i])}
		offset += span.Length
	}
	if ctx.Err() != nil {
		return nil, false
	}
	complete = true
	return c, true
}

func decodedBytes(items []DecodedItem, first int) (int64, bool) {
	if int64(len(items)) > math.MaxInt64/int64(unsafe.Sizeof(historyItem{})) {
		return 0, false
	}
	o := valueOwner{bytes: int64(len(items)) * int64(unsafe.Sizeof(historyItem{})), ok: true}
	for i, item := range items {
		if item.SourceIndex != first+i {
			return 0, false
		}
		switch item.Outcome {
		case DecodedMessage:
			_ = o.message(item.Message)
		case OmittedEmptyAssistant, OmittedMalformedHistory:
			if item.Message.Role != "" || item.Message.Name != nil || item.Message.Parts != nil || item.Message.Metadata != nil {
				return 0, false
			}
		default:
			return 0, false
		}
	}
	return o.bytes, o.ok
}

func cloneItem(item DecodedItem) DecodedItem {
	o := valueOwner{clone: true, ok: true}
	item.Message = o.message(item.Message)
	return item
}

// CopyHistory is a guarded diagnostic raw copy, not permission to reuse decoded
// values. It cannot refresh idle lifetime. Call under current decode admission.
func (l *Lease) CopyHistory(ctx context.Context, in ProbeInput) []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.guard(ctx, in, false) {
		return nil
	}
	out := l.entry.cloneRaw()
	if !l.guard(ctx, in, false) {
		return nil
	}
	return out
}

// Verify compares original complete items outside the store lock, then copies
// only the exact prefix. Any read/proof failure discards the entire result.
// The lease pins the entry and every entry pins its segments, so immutable
// segment bytes may be read without the store lock: a segment is written only
// when its last reference is dropped, which a pinned entry prevents.
// Current-request allocations belong to the caller's existing decode admission.
func (l *Lease) Verify(ctx context.Context, in ProbeInput, current HistoryView) (VerifiedPrefix, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.matched, l.viewSize, l.viewSpan = 0, 0, 0
	if !current.valid() || !l.guard(ctx, in, false) {
		return VerifiedPrefix{}, ErrUnavailable
	}
	e := l.entry
	if !e.historyPresent || e.itemCount() == 0 {
		return VerifiedPrefix{}, ErrUnavailable
	}
	matched := 0
	var scratch [4096]byte
scan:
	for _, seg := range e.segs {
		for _, item := range seg.items {
			if matched >= len(current.Spans) {
				break scan
			}
			now := current.Spans[matched]
			start := item.span.Offset - seg.base
			if item.span.Length != now.Length || start < 0 || start+item.span.Length > int64(len(seg.raw)) {
				break scan
			}
			equal, err := equalItem(ctx, current.Source, now, seg.raw[start:start+item.span.Length], scratch[:])
			if err != nil {
				return VerifiedPrefix{}, err
			}
			if !equal {
				break scan
			}
			matched++
		}
	}
	out := VerifiedPrefix{Items: make([]DecodedItem, matched), SourceCount: len(current.Spans), RetainedSourceCount: e.itemCount(), Present: current.Present}
	i := 0
clone:
	for _, seg := range e.segs {
		for _, item := range seg.items {
			if i >= matched {
				break clone
			}
			out.Items[i] = cloneItem(item.decoded)
			i++
		}
	}
	if !l.guard(ctx, in, matched > 0) {
		return VerifiedPrefix{}, ErrUnavailable
	}
	l.matched, l.viewSize, l.viewSpan = matched, current.Size, len(current.Spans)
	return out, nil
}

// Base pins the leading complete segments of a successful verification for one
// staging call. It owns segment references rather than entry or lease
// references, so the source entry stays evictable and replaceable while the
// candidate is built. Callers must Release it; it carries no authority.
func (l *Lease) Base() (*VerifiedBase, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.store
	if s == nil || l.matched == 0 || l.entry == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || s.closed {
		return nil, false
	}
	e := l.entry
	n, items, raw := e.leadingPrefix(l.matched)
	if n == 0 || items == 0 || !s.reserve(verifiedBaseBytes, 0, s.cfg.Now()) {
		return nil, false
	}
	segs := make([]*segment, 0, n)
	var dataBytes int64
	for _, seg := range e.segs[:n] {
		seg.refs++
		segs = append(segs, seg)
		dataBytes += seg.bytes
	}
	return &VerifiedBase{
		store: s, segs: segs, items: items, raw: raw, dataBytes: dataBytes, request: l.request,
		size: l.viewSize, spans: l.viewSpan, present: e.historyPresent,
	}, true
}

// StageDecodedFrom stages the current decoded history using the immutable
// verified prefix as a base, so only the appended suffix is copied from the
// current capture. A mismatch, partial segment, exceeded chain depth or refused
// reservation returns false; the caller stages the ordinary full copy.
func (s *Store) StageDecodedFrom(ctx context.Context, in ProbeInput, current HistoryView, decoded []DecodedItem, base *VerifiedBase) (*Candidate, bool) {
	if ctx.Err() != nil || base == nil || base.store != s || in.Request != base.request ||
		!current.valid() || len(decoded) == 0 || len(decoded) != len(current.Spans) ||
		len(base.segs) == 0 || base.items > len(decoded) || base.present != current.Present ||
		current.Size != base.size || len(current.Spans) != base.spans {
		return nil, false
	}
	reuse := base.items
	for i := 0; i < reuse; i++ {
		item, ok := base.itemAt(i)
		if !ok || decoded[i].SourceIndex != i || decoded[i].Outcome != item.decoded.Outcome {
			return nil, false
		}
	}
	if reuse == len(decoded) {
		return s.stage(ctx, in, stageSpec{base: base, present: current.Present})
	}
	rawBytes, ok := spanBytes(current.Spans[reuse:])
	if !ok {
		return nil, false
	}
	dataBytes, ok := decodedBytes(decoded[reuse:], reuse)
	if !ok {
		return nil, false
	}
	dataBytes, ok = checkedAdd(dataBytes, rawBytes)
	if !ok {
		return nil, false
	}
	if len(base.segs) >= maxSegments {
		return s.flattenStaged(ctx, in, current, decoded, base, rawBytes, dataBytes)
	}
	return s.shareStaged(ctx, in, current, decoded, base, rawBytes, dataBytes)
}

func (s *Store) shareStaged(ctx context.Context, in ProbeInput, current HistoryView, decoded []DecodedItem, base *VerifiedBase, rawBytes, dataBytes int64) (*Candidate, bool) {
	c, ok := s.stage(ctx, in, stageSpec{base: base, own: true, present: current.Present, rawBytes: rawBytes, dataBytes: dataBytes})
	if !ok {
		return nil, false
	}
	complete := false
	defer func() {
		if !complete {
			c.Discard()
		}
	}()
	seg := c.entry.segs[len(c.entry.segs)-1]
	if !fillSuffix(ctx, seg, seg.base, current, current.Spans[base.items:], decoded[base.items:], 0) {
		return nil, false
	}
	if ctx.Err() != nil {
		return nil, false
	}
	complete = true
	return c, true
}

// flattenStaged copies the verified prefix in memory instead of reading it
// again from the current capture, then appends the suffix. The copy is charged
// as one segment so the retained chain never exceeds maxSegments.
func (s *Store) flattenStaged(ctx context.Context, in ProbeInput, current HistoryView, decoded []DecodedItem, base *VerifiedBase, rawBytes, dataBytes int64) (*Candidate, bool) {
	totalRaw, ok := checkedAdd(base.raw, rawBytes)
	if !ok {
		return nil, false
	}
	totalData, ok := checkedAdd(base.dataBytes, dataBytes)
	if !ok {
		return nil, false
	}
	c, ok := s.stage(ctx, in, stageSpec{own: true, present: current.Present, rawBytes: totalRaw, dataBytes: totalData})
	if !ok {
		return nil, false
	}
	complete := false
	defer func() {
		if !complete {
			c.Discard()
		}
	}()
	e := c.entry
	seg := e.segs[0]
	items := 0
	for _, source := range base.segs {
		items += len(source.items)
	}
	reserved := make([]historyItem, 0, items+len(current.Spans)-base.items)
	for _, source := range base.segs {
		copy(seg.raw[source.base:], source.raw)
		reserved = append(reserved, source.items...)
	}
	seg.items = reserved
	if !fillSuffix(ctx, seg, base.raw, current, current.Spans[base.items:], decoded[base.items:], len(reserved)) {
		return nil, false
	}
	if ctx.Err() != nil {
		return nil, false
	}
	complete = true
	return c, true
}

// Release withdraws the staging pin and its reservation. The prefix stays
// charged until the last referencing entry or pin drops it.
func (b *VerifiedBase) Release() {
	if b == nil || b.store == nil {
		return
	}
	s := b.store
	b.store = nil
	s.mu.Lock()
	defer s.mu.Unlock()
	freed := verifiedBaseBytes + dropRefs(b.segs)
	b.segs = nil
	s.release(freed, 0)
}

// fillSuffix reads only the current suffix spans into seg and records their
// exact entry-relative offsets. Callers reserve the memory before allocation.
func fillSuffix(ctx context.Context, seg *segment, offset int64, current HistoryView, spans []jsonshape.Span, decoded []DecodedItem, at int) bool {
	seg.items = seg.items[:at]
	for i, span := range spans {
		if ctx.Err() != nil {
			return false
		}
		end := offset + span.Length
		start := offset - seg.base
		if start < 0 || end > seg.base+int64(len(seg.raw)) {
			return false
		}
		if _, err := io.ReadFull(io.NewSectionReader(current.Source, span.Offset, span.Length), seg.raw[start:start+span.Length]); err != nil {
			return false
		}
		seg.items = append(seg.items, historyItem{span: jsonshape.Span{Offset: offset, Length: span.Length}, decoded: cloneItem(decoded[i])})
		offset = end
	}
	return true
}

func equalItem(ctx context.Context, src io.ReaderAt, span jsonshape.Span, old, scratch []byte) (bool, error) {
	for offset := int64(0); offset < span.Length; {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n := min(int64(len(scratch)), span.Length-offset)
		buf := scratch[:n]
		if _, err := io.ReadFull(io.NewSectionReader(src, span.Offset+offset, n), buf); err != nil {
			return false, err
		}
		if !bytes.Equal(buf, old[offset:offset+n]) {
			return false, nil
		}
		offset += n
	}
	return true, nil
}

// l.mu pins entry/backing throughout; host calls and capture I/O never hold s.mu.
func (l *Lease) guard(ctx context.Context, in ProbeInput, refresh bool) bool {
	s := l.store
	if s == nil || in.Request != l.request || ctx.Err() != nil {
		return false
	}
	s.mu.Lock()
	if !s.active || s.closed {
		s.mu.Unlock()
		return false
	}
	probe, epoch := s.probe, s.retirement
	s.mu.Unlock()
	proof, ok := s.probeScope(ctx, in, probe)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || s.closed || !ok || ctx.Err() != nil || epoch != s.retirement {
		return false
	}
	now := s.cfg.Now()
	if proof.Request != l.request || proof.Generation != s.cfg.Generation || proof.Scope != l.entry.scope || !before(now, proof.Deadline) || !before(now, l.deadline) || l.entry.stale || !s.fresh(l.entry, now) {
		return false
	}
	if refresh && l.entry.indexed {
		l.entry.used = now
	}
	return true
}
