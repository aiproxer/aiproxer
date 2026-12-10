package canonicaljson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/internal/blobread"
	"github.com/aiproxer/aiproxer/internal/jsonshape"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// SortedJSON preserves the v1 conversation identity's encoding/json semantics.
func SortedJSON(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("canonical json decode error: %w", err)
	}
	return json.Marshal(v)
}

// WithSortedJSONBlob lends a canonical JSON writer for synchronous use during
// the callback. Quoted writes encode the canonical document as a JSON string;
// unquoted writes emit the document itself.
//
// Arrays and scalar values stream from range-readable sources (production
// spill extents) without allocating their payloads. Ordinary objects use
// compact range indexes; wide objects sort bounded pages of names and spans.
// The name budget admits an individually oversized key alone. Documents the
// raw scanner rejects and sources without range reads keep the legacy decoder
// for compatibility.
func WithSortedJSONBlob(blob *aipapi.ContentBlob, visit func(write func(io.Writer, bool) error) error) (err error) {
	if blob.Len() > int64(math.MaxInt) {
		return blobread.ErrLimit
	}
	r, err := blob.Open()
	if err != nil {
		return err
	}
	if at, ok := r.(io.ReaderAt); ok {
		defer func() {
			if closeErr := r.Close(); err == nil {
				err = closeErr
			}
		}()
		return withSortedJSON(at, blob.Len(), visit, func() ([]byte, error) { return blobread.Read(blob, math.MaxInt) })
	}
	if err := r.Close(); err != nil {
		return err
	}
	// Non-seekable synthetic or plugin sources retain the inline compatibility
	// boundary. Production spill files use ReadAt.
	return blobread.WithText(blob, math.MaxInt, func(_ string, raw []byte) error {
		return withSortedJSON(bytes.NewReader(raw), int64(len(raw)), visit, func() ([]byte, error) { return raw, nil })
	})
}

func withSortedJSON(at io.ReaderAt, size int64, visit func(write func(io.Writer, bool) error) error, compatibilityBytes func() ([]byte, error)) error {
	var tail [1]byte
	if n, err := at.ReadAt(tail[:], size); n != 0 || err != io.EOF {
		return aipapi.ErrContentBlobRead
	}
	if size == 0 {
		// The legacy decoder maps an absent document to an empty write, which
		// only the quoted form wraps in a JSON string.
		return visit(func(out io.Writer, quoted bool) error {
			return writeSortedJSON(out, quoted, func(w *identityJSON) error { return w.err })
		})
	}
	plan := &sortedJSONPlan{at: at, size: size}
	if err := plan.validate(); errors.Is(err, aipapi.ErrContentBlobRead) {
		return err
	} else if err != nil {
		// Documents outside the raw scanner's grammar keep the v1 decoder's exact
		// acceptance, digest, and error contract through one document-sized read.
		raw, err := compatibilityBytes()
		if err != nil {
			return err
		}
		data, err := SortedJSON(raw)
		if err != nil {
			return err
		}
		return visit(func(out io.Writer, quoted bool) error {
			return writeSortedJSON(out, quoted, func(identityJSON *identityJSON) error {
				writeJSONSpan(identityJSON, data)
				return identityJSON.err
			})
		})
	}
	return visit(func(out io.Writer, quoted bool) error {
		return writeSortedJSON(out, quoted, plan.write)
	})
}

// errSortedJSONDone stops a scan immediately after the root value completes, so
// trailing bytes keep the legacy Decoder semantics of being ignored.
var errSortedJSONDone = errors.New("canonicaljson: sorted JSON value complete")

// Objects wider than this are sized up front from the validation pass, so the
// member index is allocated once instead of through repeated growth.
const sortedJSONPreallocMembers = 64

// sortedJSONMember is one object member: a key range into the owning set's key
// arena and the value range in the source. set encodes the value shape: a
// non-negative object index, an indexed-array encoding, or a scalar/rescan
// sentinel below.
type sortedJSONMember struct {
	keyOff int64
	valOff int64
	valLen int64
	keyLen int32
	set    int32
}

const (
	sortedJSONMemberScalar       int32 = -1
	sortedJSONMemberString       int32 = -2
	sortedJSONMemberArray        int32 = -3
	sortedJSONMemberPending      int32 = -4
	sortedJSONMemberObject       int32 = -5
	sortedJSONMemberIndexedArray int32 = -6
)

// Arrays that are members of an object cannot stream while the object's member
// order is unknown, so their top-level element ranges are indexed when they are
// small. The index is capped per array and document-wide; larger arrays are
// rescanned once in source order, which streams their nested containers.
const (
	sortedJSONMaxIndexedArray  = 64
	sortedJSONArrayIndexBudget = 64 << 10
	// Deferred object indexes retain one 32-byte member range each. Beyond this
	// document-wide budget the child is rescanned once when its parent emits it,
	// which keeps the live index constant while deep chains stay fully indexed.
	sortedJSONObjectIndexBudget = 64 << 10
)

func sortedJSONIndexedArray(index int32) int32 { return sortedJSONMemberIndexedArray - index }

func sortedJSONArrayIndex(set int32) (int32, bool) {
	if set <= sortedJSONMemberIndexedArray {
		return sortedJSONMemberIndexedArray - set, true
	}
	return 0, false
}

// sortedJSONSet is one object's member index. Keys are decoded and repaired at
// collection time so ordering and duplicate resolution never rescan the source.
type sortedJSONSet struct {
	keys    []byte
	members []sortedJSONMember
}

// sortedJSONElement is one indexed array element: a value range in the source and
// the same shape encoding as a member.
type sortedJSONElement struct {
	valOff int64
	valLen int64
	set    int32
}

type sortedJSONArray struct {
	elements []sortedJSONElement
}

type sortedJSONFrame struct {
	object     bool
	stream     bool
	skip       bool
	indexed    bool
	overflow   bool
	immediate  bool
	first      bool
	wide       bool
	wideOffset int64
	set        *sortedJSONSet
	array      *sortedJSONArray
	setIndex   int32
	arrayIndex int32
}

// sortedJSONScan is the reusable emission state of one nesting level. A level is
// active only while its value is being emitted; sibling subtrees recycle it.
// Arrays nested inside arrays stream in the same scan. Chunk buffers shrink with
// depth so a legal 10,000-level chain stays bounded instead of taking one 4 KiB
// buffer per level.
type sortedJSONScan struct {
	plan      *sortedJSONPlan
	level     int
	out       *identityJSON
	frames    []sortedJSONFrame
	transient sortedJSONSet
	base      int64
	done      bool
	// buf is the chunk currently being parsed, so scalar spans inside it are
	// emitted without another read. chunk feeds that parse; a level needs its
	// own buffer because a nested emission runs while the parent chunk is live.
	buf    []byte
	bufPos int64
	chunk  []byte
}

type sortedJSONPlan struct {
	at             io.ReaderAt
	size           int64
	wide           map[int64]sortedJSONObjectHint
	sets           []*sortedJSONSet
	free           []int32
	arrays         []*sortedJSONArray
	arrayFree      []int32
	arrayBudget    int
	objectBudget   int
	objectKeyBytes int
	scans          []*sortedJSONScan
	span           [4 << 10]byte
	// decoded holds one escaped string segment between flushes.
	decoded [512]byte
}

func sortedJSONChunkSize(level int) int {
	switch level {
	case 0:
		return 4 << 10
	case 1:
		return 2 << 10
	case 2:
		return 1 << 10
	case 3:
		return 512
	default:
		return 256
	}
}

// validate scans the whole document before any output is produced, so a rejected
// document keeps the legacy compatibility boundary without emitting a partial
// canonical form. It records the member count of objects wide enough to be
// allocated exactly, which keeps the range index to one compact slice.
func (p *sortedJSONPlan) validate() error {
	finder := &sortedJSONRootFinder{}
	scan := jsonshape.NewRawValueScanner(jsonshape.WithKeyBytes())
	scan.SetEventHandler(finder)
	buf := make([]byte, 4<<10)
	// The legacy identity accepts the first JSON value, but the rest of the
	// declared extent must still be readable before publishing its identity.
	consume := func(chunk []byte, _ int64) error {
		if finder.done {
			return nil
		}
		err := scan.Feed(chunk)
		if errors.Is(err, errSortedJSONDone) {
			return nil
		}
		return err
	}
	if _, err := p.feed(buf, 0, consume, func() bool { return false }); err != nil {
		return err
	}
	if !finder.done {
		if _, err := scan.Finish(); err != nil && !errors.Is(err, errSortedJSONDone) {
			return err
		}
		if !finder.done {
			return io.ErrUnexpectedEOF
		}
	}
	p.wide = finder.wide
	return nil
}

func (p *sortedJSONPlan) write(w *identityJSON) error {
	return p.emitValue(w, 0, 0)
}

// emitValue canonicalizes the single JSON value that starts at offset. The scan
// stops when that value completes; callers already validated the document.
func (p *sortedJSONPlan) emitValue(w *identityJSON, offset int64, level int) error {
	sc := p.scan(level)
	if sc.chunk == nil {
		sc.chunk = make([]byte, sortedJSONChunkSize(level))
	}
	sc.out = w
	sc.base = offset
	sc.frames = sc.frames[:0]
	sc.done = false
	sc.buf = nil
	scan := jsonshape.NewRawValueScanner(jsonshape.WithEventHandler(sc), jsonshape.WithKeyBytes())
	consume := func(chunk []byte, pos int64) error {
		sc.buf, sc.bufPos = chunk, pos
		err := scan.Feed(chunk)
		sc.buf = nil
		return err
	}
	complete, err := p.feed(sc.chunk, offset, consume, func() bool { return sc.done })
	if err != nil {
		return err
	}
	if !complete {
		if _, err := scan.Finish(); err != nil && !errors.Is(err, errSortedJSONDone) {
			return err
		}
	}
	if !sc.done {
		return io.ErrUnexpectedEOF
	}
	return w.err
}

func (p *sortedJSONPlan) scan(level int) *sortedJSONScan {
	for len(p.scans) <= level {
		p.scans = append(p.scans, &sortedJSONScan{plan: p, level: len(p.scans)})
	}
	return p.scans[level]
}

// feed streams bytes from offset through fed until the root value completes or
// the source ends. It reports whether the value completed.
func (p *sortedJSONPlan) feed(buf []byte, offset int64, fed func(chunk []byte, pos int64) error, done func() bool) (bool, error) {
	for pos := offset; pos < p.size; {
		want := min(int64(len(buf)), p.size-pos)
		read, err := p.at.ReadAt(buf[:int(want)], pos)
		if int64(read) != want || (err != nil && err != io.EOF) {
			return false, aipapi.ErrContentBlobRead
		}
		if err := fed(buf[:read], pos); err != nil {
			if errors.Is(err, errSortedJSONDone) {
				return true, nil
			}
			return false, err
		}
		pos += int64(read)
		if done() {
			return true, nil
		}
	}
	return false, nil
}

func (p *sortedJSONPlan) wideHint(offset int64) int32 {
	return p.wide[offset].members
}

func (p *sortedJSONPlan) requiresPage(offset int64) bool {
	return p.wide[offset].paged
}

func (p *sortedJSONPlan) acquireSet(capacity int32) (int32, *sortedJSONSet, bool) {
	need := capacity
	if need <= 0 {
		need = sortedJSONPreallocMembers
	}
	if p.objectBudget+int(need) > sortedJSONObjectIndexBudget {
		return 0, nil, false
	}
	if n := len(p.free); n > 0 {
		index := p.free[n-1]
		p.free = p.free[:n-1]
		set := p.sets[index]
		set.reset()
		return index, set, true
	}
	set := &sortedJSONSet{}
	index := int32(len(p.sets))
	p.sets = append(p.sets, set)
	if capacity > 0 {
		set.members = make([]sortedJSONMember, 0, capacity)
	}
	return index, set, true
}

func (p *sortedJSONPlan) releaseSet(index int32) {
	set := p.sets[index]
	p.objectBudget -= len(set.members)
	p.objectKeyBytes -= len(set.keys)
	set.reset()
	p.free = append(p.free, index)
}

func (p *sortedJSONPlan) discardSet(index int32) {
	set := p.sets[index]
	for _, member := range set.members {
		p.releaseValue(member.set)
	}
	p.releaseSet(index)
}

func (p *sortedJSONPlan) releaseMember(member sortedJSONMember) {
	p.releaseValue(member.set)
}

func (p *sortedJSONPlan) acquireArray() (int32, *sortedJSONArray, bool) {
	if p.arrayBudget >= sortedJSONArrayIndexBudget {
		return 0, nil, false
	}
	if n := len(p.arrayFree); n > 0 {
		index := p.arrayFree[n-1]
		p.arrayFree = p.arrayFree[:n-1]
		array := p.arrays[index]
		array.elements = array.elements[:0]
		return index, array, true
	}
	array := &sortedJSONArray{}
	index := int32(len(p.arrays))
	p.arrays = append(p.arrays, array)
	return index, array, true
}

func (p *sortedJSONPlan) releaseArray(index int32) {
	array := p.arrays[index]
	p.arrayBudget -= len(array.elements)
	array.elements = array.elements[:0]
	p.arrayFree = append(p.arrayFree, index)
}

// discardArray releases an index that will not be emitted, including the values
// it retained before an overflow or a discarded ancestor.
func (p *sortedJSONPlan) discardArray(index int32) {
	array := p.arrays[index]
	for _, element := range array.elements {
		p.releaseValue(element.set)
	}
	p.releaseArray(index)
}

func (p *sortedJSONPlan) releaseValue(set int32) {
	switch {
	case set >= 0:
		p.discardSet(set)
	case set <= sortedJSONMemberIndexedArray:
		if index, ok := sortedJSONArrayIndex(set); ok {
			p.discardArray(index)
		}
	}
}

func (s *sortedJSONSet) reset() {
	s.keys = s.keys[:0]
	s.members = s.members[:0]
}

// sortStable orders members by their decoded key names. Equal names keep source
// order so dedupe can retain the last member, matching encoding/json maps.
func (s *sortedJSONSet) sortStable() {
	slices.SortStableFunc(s.members, func(a, b sortedJSONMember) int {
		return bytes.Compare(s.key(a), s.key(b))
	})
}

func (s *sortedJSONSet) key(member sortedJSONMember) []byte {
	return s.keys[member.keyOff : member.keyOff+int64(member.keyLen)]
}

// dedupe drops every member but the last source-order occurrence of a name and
// releases the range indexes of discarded object members.
func (p *sortedJSONPlan) dedupe(set *sortedJSONSet, charged bool) {
	unique := set.members[:0]
	for _, member := range set.members {
		if n := len(unique); n > 0 && bytes.Equal(set.key(unique[n-1]), set.key(member)) {
			p.releaseMember(unique[n-1])
			unique[n-1] = member
			continue
		}
		unique = append(unique, member)
	}
	if removed := len(set.members) - len(unique); charged && removed > 0 {
		p.objectBudget -= removed
	}
	set.members = unique
}

// OnEvent implements jsonshape.EventHandler for one value scan.
func (s *sortedJSONScan) OnEvent(e jsonshape.Event) error {
	if s.out.err != nil {
		return s.out.err
	}
	// Scanner offsets are relative to this scan's start.
	e.Offset += s.base
	e.Span.Offset += s.base
	switch e.Type {
	case jsonshape.EventKey:
		return s.startMember(e)
	case jsonshape.EventObjectStart:
		s.startValue(e)
		s.startObject(e)
	case jsonshape.EventArrayStart:
		s.startValue(e)
		s.startArray()
	case jsonshape.EventObjectEnd:
		return s.endObject()
	case jsonshape.EventArrayEnd:
		return s.endArray()
	default:
		s.startValue(e)
		return s.startScalar(e)
	}
	if s.out.err != nil {
		return s.out.err
	}
	return nil
}

func (s *sortedJSONScan) top() *sortedJSONFrame {
	if n := len(s.frames); n > 0 {
		return &s.frames[n-1]
	}
	return nil
}

// startMember records an object member name. Skipped arrays and deferred objects
// that will be rescanned never contribute members here.
func (s *sortedJSONScan) startMember(e jsonshape.Event) error {
	frame := s.top()
	if frame == nil || !frame.object || frame.skip {
		return nil
	}
	set := frame.set
	charged := set != &s.transient
	if charged {
		needed := decodedKeyBound(e.KeyBytes)
		if s.plan.objectBudget >= sortedJSONObjectIndexBudget || needed > int64(widePageKeyBytes-s.plan.objectKeyBytes) {
			s.plan.discardSet(frame.setIndex)
			frame.skip = true
			return nil
		}
	}
	offset := int64(len(set.keys))
	set.keys = appendDecodedKey(set.keys, e.KeyBytes)
	length := int64(len(set.keys)) - offset
	if length > math.MaxInt32 {
		// A single member name above 2 GiB is outside the supported canonical
		// envelope; refuse explicitly instead of truncating the index.
		return blobread.ErrLimit
	}
	if charged {
		s.plan.objectBudget++
		s.plan.objectKeyBytes += int(length)
	}
	set.members = append(set.members, sortedJSONMember{keyOff: offset, keyLen: int32(length), set: sortedJSONMemberPending})
	return nil
}

// startValue records the value that begins in the enclosing container and emits
// the separator when that container streams children in source order.
func (s *sortedJSONScan) startValue(e jsonshape.Event) {
	frame := s.top()
	if frame == nil || frame.skip {
		return
	}
	switch {
	case frame.object:
		set := frame.set
		if n := len(set.members); n > 0 {
			member := &set.members[n-1]
			member.valOff, member.valLen = e.Span.Offset, e.Span.Length
			switch e.Type {
			case jsonshape.EventObjectStart, jsonshape.EventArrayStart:
				member.set = sortedJSONMemberPending
			case jsonshape.EventString:
				member.set = sortedJSONMemberString
			default:
				member.set = sortedJSONMemberScalar
			}
		}
	case frame.indexed:
		s.appendElement(frame, e)
	case frame.stream:
		if !frame.first {
			s.out.byte(',')
		}
		frame.first = false
	}
}

// appendElement records one indexed array element. Exceeding the per-array or
// document-wide budget abandons the index so the array is rescanned in order.
func (s *sortedJSONScan) appendElement(frame *sortedJSONFrame, e jsonshape.Event) {
	if frame.overflow {
		return
	}
	if len(frame.array.elements) >= sortedJSONMaxIndexedArray || s.plan.arrayBudget >= sortedJSONArrayIndexBudget {
		frame.overflow = true
		return
	}
	set := sortedJSONMemberScalar
	switch e.Type {
	case jsonshape.EventObjectStart, jsonshape.EventArrayStart:
		set = sortedJSONMemberPending
	case jsonshape.EventString:
		set = sortedJSONMemberString
	}
	s.plan.arrayBudget++
	frame.array.elements = append(frame.array.elements, sortedJSONElement{valOff: e.Span.Offset, valLen: e.Span.Length, set: set})
}

func (s *sortedJSONScan) startObject(e jsonshape.Event) {
	parent := s.top()
	switch {
	case parent != nil && parent.skip:
		s.frames = append(s.frames, sortedJSONFrame{object: true, skip: true})
	case parent != nil && (parent.object || parent.indexed):
		if s.plan.requiresPage(e.Offset) {
			s.frames = append(s.frames, sortedJSONFrame{object: true, skip: true})
			return
		}
		index, set, ok := s.plan.acquireSet(s.plan.wideHint(e.Offset))
		if !ok {
			// The index budget is spent: keep the object unindexed and rescan it
			// once when its parent writes this member.
			s.frames = append(s.frames, sortedJSONFrame{object: true, skip: true})
			return
		}
		s.frames = append(s.frames, sortedJSONFrame{object: true, set: set, setIndex: index})
	default:
		if s.plan.requiresPage(e.Offset) {
			s.frames = append(s.frames, sortedJSONFrame{object: true, skip: true, wide: true, wideOffset: e.Offset})
			return
		}
		// Root value or an element of a streaming array: this object is emitted
		// as soon as it closes, so its index can reuse the level's transient set.
		set := &s.transient
		set.reset()
		if hint := s.plan.wideHint(e.Offset); int(hint) > cap(set.members) {
			set.members = make([]sortedJSONMember, 0, hint)
		}
		s.frames = append(s.frames, sortedJSONFrame{object: true, immediate: true, set: set})
	}
}

func (s *sortedJSONScan) startArray() {
	frame := sortedJSONFrame{first: true}
	switch parent := s.top(); {
	case parent == nil:
		frame.stream = true
	case parent.skip, parent.overflow:
		frame.skip = true
	case parent.object, parent.indexed:
		// Non-streaming arrays are emitted later from their parent's order, so
		// retain top-level element ranges while they stay small. An overflowed
		// index falls back to one ordered rescan.
		if index, array, ok := s.plan.acquireArray(); ok {
			frame.indexed = true
			frame.array = array
			frame.arrayIndex = index
		} else {
			frame.skip = true
		}
	default:
		frame.stream = true
	}
	s.frames = append(s.frames, frame)
	if frame.stream {
		s.out.byte('[')
	}
}

func (s *sortedJSONScan) startScalar(e jsonshape.Event) error {
	frame := s.top()
	switch {
	case frame == nil:
		if err := s.writeValue(e); err != nil {
			return err
		}
		s.done = true
		return errSortedJSONDone
	case frame.skip, frame.object, frame.indexed:
		return nil
	default:
		return s.writeValue(e)
	}
}

func (s *sortedJSONScan) endObject() error {
	if len(s.frames) == 0 {
		return io.ErrUnexpectedEOF
	}
	frame := s.frames[len(s.frames)-1]
	s.frames = s.frames[:len(s.frames)-1]
	if frame.wide {
		if err := s.emitWideObject(frame.wideOffset); err != nil {
			return err
		}
		return s.completed()
	}
	if frame.skip {
		if _, err := s.attachValue(sortedJSONMemberObject); err != nil {
			return err
		}
		return s.completed()
	}
	set := frame.set
	set.sortStable()
	s.plan.dedupe(set, !frame.immediate)
	if frame.immediate {
		if err := s.emitObject(set); err != nil {
			return err
		}
		return s.completed()
	}
	attached, err := s.attachValue(frame.setIndex)
	if err != nil {
		return err
	}
	if !attached {
		s.plan.discardSet(frame.setIndex)
	}
	return s.completed()
}

// attachValue records a completed container value in its non-streaming parent.
// It reports false when the parent index was abandoned and the caller owns the
// value's release.
func (s *sortedJSONScan) attachValue(set int32) (bool, error) {
	parent := s.top()
	switch {
	case parent == nil || parent.skip:
		return false, nil
	case parent.object:
		if len(parent.set.members) == 0 {
			return false, io.ErrUnexpectedEOF
		}
		member := &parent.set.members[len(parent.set.members)-1]
		if member.set != sortedJSONMemberPending {
			return false, io.ErrUnexpectedEOF
		}
		member.set = set
		return true, nil
	case parent.indexed:
		if parent.overflow {
			return false, nil
		}
		if len(parent.array.elements) == 0 {
			return false, io.ErrUnexpectedEOF
		}
		element := &parent.array.elements[len(parent.array.elements)-1]
		if element.set != sortedJSONMemberPending {
			return false, io.ErrUnexpectedEOF
		}
		element.set = set
		return true, nil
	}
	return false, io.ErrUnexpectedEOF
}

func (s *sortedJSONScan) endArray() error {
	if len(s.frames) == 0 {
		return io.ErrUnexpectedEOF
	}
	frame := s.frames[len(s.frames)-1]
	s.frames = s.frames[:len(s.frames)-1]
	switch {
	case frame.stream:
		s.out.byte(']')
	case frame.indexed && !frame.overflow:
		attached, err := s.attachValue(sortedJSONIndexedArray(frame.arrayIndex))
		if err != nil {
			return err
		}
		if !attached {
			s.plan.discardArray(frame.arrayIndex)
		}
	default:
		if frame.overflow {
			s.plan.discardArray(frame.arrayIndex)
		}
		if _, err := s.attachValue(sortedJSONMemberArray); err != nil {
			return err
		}
	}
	return s.completed()
}

func (s *sortedJSONScan) completed() error {
	if len(s.frames) != 0 {
		return nil
	}
	s.done = true
	return errSortedJSONDone
}

// emitObject writes one sorted object from its range index. Nested object
// indexes are emitted in place; member arrays are the only containers that need
// a rescan, and their nested arrays stream within that single scan.
func (s *sortedJSONScan) emitObject(set *sortedJSONSet) error {
	s.out.byte('{')
	for i, member := range set.members {
		if i != 0 {
			s.out.byte(',')
		}
		s.out.byte('"')
		writeJSONString(s.out, set.key(member))
		s.out.byte('"')
		s.out.byte(':')
		if err := s.emitValue(member.valOff, member.valLen, member.set); err != nil {
			return err
		}
		if s.out.err != nil {
			return s.out.err
		}
	}
	s.out.byte('}')
	return s.out.err
}

// emitArray writes one indexed array in source order, releasing each retained
// child as it is emitted.
func (s *sortedJSONScan) emitArray(index int32) error {
	array := s.plan.arrays[index]
	s.out.byte('[')
	for i, element := range array.elements {
		if i != 0 {
			s.out.byte(',')
		}
		if err := s.emitValue(element.valOff, element.valLen, element.set); err != nil {
			return err
		}
		if s.out.err != nil {
			return s.out.err
		}
	}
	s.out.byte(']')
	s.plan.releaseArray(index)
	return s.out.err
}

// emitValue writes one recorded value: a scalar range, a retained object or array
// index, or an ordered rescan for containers without an index.
func (s *sortedJSONScan) emitValue(offset, length int64, set int32) error {
	switch {
	case set >= 0:
		child := s.plan.sets[set]
		if err := s.emitObject(child); err != nil {
			return err
		}
		s.plan.releaseSet(set)
		return nil
	case set == sortedJSONMemberString:
		return s.writeString(s.out, jsonshape.Span{Offset: offset, Length: length})
	case set == sortedJSONMemberScalar:
		return s.copySpan(s.out, jsonshape.Span{Offset: offset, Length: length})
	case set == sortedJSONMemberArray, set == sortedJSONMemberObject:
		return s.plan.emitValue(s.out, offset, s.level+1)
	default:
		index, ok := sortedJSONArrayIndex(set)
		if !ok {
			return io.ErrUnexpectedEOF
		}
		return s.emitArray(index)
	}
}

func (s *sortedJSONScan) writeValue(e jsonshape.Event) error {
	if e.Type == jsonshape.EventString {
		return s.writeString(s.out, e.Span)
	}
	return s.copySpan(s.out, e.Span)
}

func (s *sortedJSONScan) copySpan(w *identityJSON, span jsonshape.Span) error {
	if data, ok := s.buffered(span); ok {
		writeJSONSpan(w, data)
		return w.err
	}
	buf := s.plan.span[:]
	for pos := span.Offset; pos < span.Offset+span.Length; {
		want := min(int64(len(buf)), span.Offset+span.Length-pos)
		read, err := s.plan.at.ReadAt(buf[:int(want)], pos)
		if int64(read) != want || (err != nil && err != io.EOF) {
			return aipapi.ErrContentBlobRead
		}
		writeJSONSpan(w, buf[:read])
		if w.err != nil {
			return w.err
		}
		pos += int64(read)
	}
	return nil
}

// writeString streams a JSON string token as encoding/json re-encodes the decoded
// value: escapes resolved, each invalid UTF-8 byte replaced with U+FFFD, and the
// canonical escape set applied by writeJSONString.
func (s *sortedJSONScan) writeString(w *identityJSON, span jsonshape.Span) error {
	if span.Length < 2 {
		return aipapi.ErrContentBlobRead
	}
	body := jsonshape.Span{Offset: span.Offset + 1, Length: span.Length - 2}
	reader := &sortedJSONReader{plan: s.plan, pos: body.Offset, end: body.Offset + body.Length}
	if data, ok := s.buffered(body); ok {
		reader.buf, reader.n = data, len(data)
	} else {
		reader.buf = s.plan.span[:]
	}
	decoded := &s.plan.decoded
	n := 0
	flush := func() error {
		if n != 0 {
			writeJSONString(w, decoded[:n])
			n = 0
		}
		return w.err
	}
	appendRune := func(r rune) error {
		if n > len(decoded)-utf8.UTFMax {
			if err := flush(); err != nil {
				return err
			}
		}
		n = len(utf8.AppendRune(decoded[:n], r))
		return nil
	}
	appendByte := func(b byte) error {
		if n == len(decoded) {
			if err := flush(); err != nil {
				return err
			}
		}
		decoded[n] = b
		n++
		return nil
	}
	appendPlain := func(p []byte) error {
		if len(p) == 0 {
			return nil
		}
		if err := flush(); err != nil {
			return err
		}
		if utf8.Valid(p) {
			writeJSONString(w, p)
			return w.err
		}
		for i := 0; i < len(p); {
			r, size := utf8.DecodeRune(p[i:])
			if r == utf8.RuneError && size == 1 {
				r = utf8.RuneError
			}
			if err := appendRune(r); err != nil {
				return err
			}
			i += size
		}
		return nil
	}
	w.byte('"')
	for {
		plain, err := reader.plain()
		if err != nil {
			return err
		}
		if err := appendPlain(plain); err != nil {
			return err
		}
		head, ok, err := reader.peek()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		if head != '\\' {
			// plain holds back a rune that continues in the next chunk.
			r, ok, err := reader.rune()
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if err := appendRune(r); err != nil {
				return err
			}
			continue
		}
		reader.skip(1)
		escape, ok, err := reader.next()
		if err != nil {
			return err
		}
		if !ok {
			return aipapi.ErrContentBlobRead
		}
		var literal byte
		switch escape {
		case '"', '\\', '/':
			literal = escape
		case 'b':
			literal = '\b'
		case 'f':
			literal = '\f'
		case 'n':
			literal = '\n'
		case 'r':
			literal = '\r'
		case 't':
			literal = '\t'
		case 'u':
			r, err := reader.escapedRune()
			if err != nil {
				return err
			}
			if err := appendRune(r); err != nil {
				return err
			}
			continue
		default:
			return aipapi.ErrContentBlobRead
		}
		if err := appendByte(literal); err != nil {
			return err
		}
	}
	if err := flush(); err != nil {
		return err
	}
	w.byte('"')
	return w.err
}

// escapedRune decodes the hex digits and surrogate pairing of one \u escape.
func (r *sortedJSONReader) escapedRune() (rune, error) {
	digits, err := r.lookahead(4)
	if err != nil {
		return 0, err
	}
	if len(digits) < 4 {
		return 0, aipapi.ErrContentBlobRead
	}
	first, ok := sortedJSONHex4(digits)
	if !ok {
		return 0, aipapi.ErrContentBlobRead
	}
	r.skip(4)
	if first < 0xD800 || first > 0xDBFF {
		if first >= 0xDC00 && first <= 0xDFFF {
			return utf8.RuneError, nil
		}
		return first, nil
	}
	pair, ok, err := r.lowSurrogate()
	if err != nil {
		return 0, err
	}
	if !ok {
		return utf8.RuneError, nil
	}
	return utf16.DecodeRune(first, pair), nil
}

// lowSurrogate consumes an immediately following low-surrogate escape.
func (r *sortedJSONReader) lowSurrogate() (rune, bool, error) {
	sequence, err := r.lookahead(6)
	if err != nil {
		return 0, false, err
	}
	if len(sequence) < 6 || sequence[0] != '\\' || sequence[1] != 'u' {
		return 0, false, nil
	}
	second, ok := sortedJSONHex4(sequence[2:])
	if !ok || second < 0xDC00 || second > 0xDFFF {
		return 0, false, nil
	}
	r.skip(6)
	return second, true, nil
}

func sortedJSONHex4(digits []byte) (rune, bool) {
	var value rune
	for _, c := range digits[:4] {
		switch {
		case '0' <= c && c <= '9':
			value = value<<4 | rune(c-'0')
		case 'a' <= c && c <= 'f':
			value = value<<4 | rune(c-'a'+10)
		case 'A' <= c && c <= 'F':
			value = value<<4 | rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	return value, true
}

func decodedKeyBound(key []byte) int64 {
	n := int64(len(key))
	if !utf8.Valid(key) {
		n *= int64(utf8.RuneLen(utf8.RuneError))
	}
	return n
}

// Match encoding/json's replacement rune for each invalid UTF-8 byte.
func appendDecodedKey(dst, key []byte) []byte {
	if utf8.Valid(key) {
		dst = growDecodedKey(dst, len(key))
		return append(dst, key...)
	}
	for len(key) > 0 {
		r, size := utf8.DecodeRune(key)
		dst = growDecodedKey(dst, utf8.UTFMax)
		dst = utf8.AppendRune(dst, r)
		key = key[size:]
	}
	return dst
}

func growDecodedKey(dst []byte, extra int) []byte {
	if len(dst)+extra <= cap(dst) {
		return dst
	}
	capacity := max(2*cap(dst), len(dst)+extra)
	grown := make([]byte, len(dst), capacity)
	copy(grown, dst)
	return grown
}

// buffered returns span bytes that still live in the chunk being parsed.
func (s *sortedJSONScan) buffered(span jsonshape.Span) ([]byte, bool) {
	if s.buf == nil || span.Length == 0 || span.Offset < s.bufPos {
		return nil, false
	}
	end := span.Offset + span.Length
	if end > s.bufPos+int64(len(s.buf)) {
		return nil, false
	}
	return s.buf[span.Offset-s.bufPos : end-s.bufPos], true
}

// sortedJSONRootFinder records where the root value ends, stops the scan, and
// sizes objects wide enough that preallocating their member index avoids
// repeated growth. It runs before any output so rejection never emits bytes.
type sortedJSONRootFinder struct {
	depth  int
	done   bool
	frames []sortedJSONCountFrame
	wide   map[int64]sortedJSONObjectHint
}

type sortedJSONObjectHint struct {
	members int32
	paged   bool
}

type sortedJSONCountFrame struct {
	offset   int64
	keyBytes int64
	count    int32
	object   bool
}

func (f *sortedJSONRootFinder) OnEvent(e jsonshape.Event) error {
	switch e.Type {
	case jsonshape.EventKey:
		if len(f.frames) == 0 {
			return io.ErrUnexpectedEOF
		}
		f.frames[len(f.frames)-1].keyBytes += decodedKeyBound(e.KeyBytes)
	case jsonshape.EventObjectStart, jsonshape.EventArrayStart:
		if len(f.frames) > 0 {
			f.frames[len(f.frames)-1].count++
		}
		f.frames = append(f.frames, sortedJSONCountFrame{offset: e.Offset, object: e.Type == jsonshape.EventObjectStart})
		f.depth++
	case jsonshape.EventObjectEnd, jsonshape.EventArrayEnd:
		if len(f.frames) == 0 {
			return io.ErrUnexpectedEOF
		}
		frame := f.frames[len(f.frames)-1]
		f.frames = f.frames[:len(f.frames)-1]
		f.depth--
		paged := frame.count > widePageMembers || frame.keyBytes > widePageKeyBytes
		if frame.object && (frame.count > sortedJSONPreallocMembers || paged) {
			if f.wide == nil {
				f.wide = make(map[int64]sortedJSONObjectHint)
			}
			f.wide[frame.offset] = sortedJSONObjectHint{members: frame.count, paged: paged}
		}
		if f.depth == 0 {
			f.done = true
			return errSortedJSONDone
		}
	default:
		if len(f.frames) == 0 {
			f.done = true
			return errSortedJSONDone
		}
		f.frames[len(f.frames)-1].count++
	}
	return nil
}

// sortedJSONReader is a bounded lookahead cursor over one string token body.
type sortedJSONReader struct {
	plan *sortedJSONPlan
	buf  []byte
	n    int
	i    int
	pos  int64
	end  int64
}

func (r *sortedJSONReader) ensure(k int) error {
	for r.n-r.i < k && r.pos+int64(r.n) < r.end {
		if r.i > 0 {
			r.pos += int64(r.i)
			r.n = copy(r.buf, r.buf[r.i:r.n])
			r.i = 0
		}
		want := min(int64(len(r.buf)-r.n), r.end-(r.pos+int64(r.n)))
		if want <= 0 {
			break
		}
		read, err := r.plan.at.ReadAt(r.buf[r.n:r.n+int(want)], r.pos+int64(r.n))
		if int64(read) != want || (err != nil && err != io.EOF) {
			return aipapi.ErrContentBlobRead
		}
		r.n += read
	}
	if r.n-r.i < k && r.pos+int64(r.n) < r.end {
		return aipapi.ErrContentBlobRead
	}
	return nil
}

func (r *sortedJSONReader) peek() (byte, bool, error) {
	if err := r.ensure(1); err != nil {
		return 0, false, err
	}
	if r.i >= r.n {
		return 0, false, nil
	}
	return r.buf[r.i], true, nil
}

// rune consumes one rune, replacing each invalid byte with one U+FFFD like
// encoding/json's decoder, and refills across a chunk boundary.
func (r *sortedJSONReader) rune() (rune, bool, error) {
	if err := r.ensure(utf8.UTFMax); err != nil {
		return 0, false, err
	}
	if r.i >= r.n {
		return 0, false, nil
	}
	decoded, size := utf8.DecodeRune(r.buf[r.i:r.n])
	if decoded == utf8.RuneError && size == 1 {
		r.i++
		return utf8.RuneError, true, nil
	}
	r.i += size
	return decoded, true, nil
}

// plain consumes buffered bytes up to the next escape, without splitting a rune
// that continues in the next chunk.
func (r *sortedJSONReader) plain() ([]byte, error) {
	if err := r.ensure(1); err != nil {
		return nil, err
	}
	if r.i >= r.n {
		return nil, nil
	}
	rest := r.buf[r.i:r.n]
	if escape := bytes.IndexByte(rest, '\\'); escape >= 0 {
		rest = rest[:escape]
	} else if r.pos+int64(r.n) < r.end {
		rest = rest[:completeUTF8Prefix(rest)]
	}
	r.i += len(rest)
	return rest, nil
}

func (r *sortedJSONReader) next() (byte, bool, error) {
	if err := r.ensure(1); err != nil {
		return 0, false, err
	}
	if r.i >= r.n {
		return 0, false, nil
	}
	b := r.buf[r.i]
	r.i++
	return b, true, nil
}

func (r *sortedJSONReader) lookahead(k int) ([]byte, error) {
	if err := r.ensure(k); err != nil {
		return nil, err
	}
	return r.buf[r.i:min(r.i+k, r.n)], nil
}

func (r *sortedJSONReader) skip(k int) { r.i += k }

func writeSortedJSON(out io.Writer, quoted bool, write func(*identityJSON) error) error {
	if !quoted {
		w := identityJSON{out: out}
		if err := write(&w); err != nil {
			return err
		}
		w.flush()
		return w.err
	}
	outer := identityJSON{out: out}
	outer.byte('"')
	escaper := sortedQuoteWriter{out: &outer}
	inner := identityJSON{out: &escaper}
	if err := write(&inner); err != nil {
		return err
	}
	inner.flush()
	if inner.err != nil {
		return inner.err
	}
	writeJSONString(&outer, escaper.pending[:escaper.n])
	outer.byte('"')
	outer.flush()
	return outer.err
}

// sortedQuoteWriter escapes canonical bytes into the outer JSON string without
// assuming the inner hash buffer flushes on a UTF-8 boundary.
type sortedQuoteWriter struct {
	out     *identityJSON
	pending [4]byte
	n       int
}

func (w *sortedQuoteWriter) Write(p []byte) (int, error) {
	length := len(p)
	if w.n != 0 {
		for len(p) != 0 && w.n < len(w.pending) {
			w.pending[w.n] = p[0]
			w.n++
			p = p[1:]
			end := completeUTF8Prefix(w.pending[:w.n])
			if end == w.n {
				writeJSONString(w.out, w.pending[:w.n])
				w.n = 0
				break
			}
		}
	}
	if w.n == 0 {
		end := completeUTF8Prefix(p)
		writeJSONString(w.out, p[:end])
		w.n = copy(w.pending[:], p[end:])
	}
	return length, w.out.err
}
