package canonicaljson

import (
	"bytes"
	"io"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/jsonshape"
)

const (
	widePageMembers  = 16 << 10
	widePageKeyBytes = 1 << 20
)

type wideJSONMember struct {
	key  string
	span jsonshape.Span
	kind int32
}

// A max heap of the next lexicographic page. Once the page cannot fit another
// key, its upper boundary can only decrease. Later duplicates update the
// selected value, even if their earlier occurrence was near the scan's start.
type wideJSONPage struct {
	members                   []wideJSONMember
	positions                 map[string]int
	decoded                   []byte
	last                      string
	hasLast, sealed           bool
	keyBytes, selected, depth int
	base                      int64
}

func (p *wideJSONPage) reset(base int64) {
	clear(p.members)
	p.members = p.members[:0]
	clear(p.positions)
	p.sealed = false
	p.keyBytes, p.depth, p.selected = 0, 0, -1
	p.base = base
}

func (p *wideJSONPage) swap(i, j int) {
	p.members[i], p.members[j] = p.members[j], p.members[i]
	p.positions[p.members[i].key], p.positions[p.members[j].key] = i, j
}

func (p *wideJSONPage) removeLargest() {
	m := p.members[0]
	delete(p.positions, m.key)
	p.keyBytes -= len(m.key)
	last := len(p.members) - 1
	if last > 0 {
		p.members[0] = p.members[last]
		p.positions[p.members[0].key] = 0
	}
	p.members[last] = wideJSONMember{}
	p.members = p.members[:last]
	for i := 0; 2*i+1 < len(p.members); {
		child := 2*i + 1
		if child+1 < len(p.members) && p.members[child+1].key > p.members[child].key {
			child++
		}
		if p.members[i].key >= p.members[child].key {
			break
		}
		p.swap(i, child)
		i = child
	}
}

func (p *wideJSONPage) consider(raw []byte) int {
	p.decoded = appendDecodedKey(p.decoded[:0], raw)
	key := p.decoded
	if p.hasLast && bytes.Compare(key, []byte(p.last)) <= 0 {
		return -1
	}
	if idx, ok := p.positions[string(key)]; ok {
		return idx
	}
	if len(p.members) > 0 {
		larger := bytes.Compare(key, []byte(p.members[0].key)) > 0
		if p.sealed && larger {
			return -1
		}
		if len(p.members) >= widePageMembers || p.keyBytes+len(key) > widePageKeyBytes {
			p.sealed = true
			if larger {
				return -1
			}
			for len(p.members) > 0 && (len(p.members) >= widePageMembers || p.keyBytes+len(key) > widePageKeyBytes) {
				// Never evict a key that belongs before the candidate. If the
				// candidate still cannot fit, the next page will visit it.
				if bytes.Compare(key, []byte(p.members[0].key)) >= 0 {
					return -1
				}
				p.removeLargest()
			}
		}
	}
	// A single name can exceed the page's byte budget; admit it alone so a
	// valid legacy document is never rejected solely for its key length.
	if len(key) > widePageKeyBytes {
		p.sealed = true
	}
	name := string(key)
	p.keyBytes += len(name)
	idx := len(p.members)
	p.members = append(p.members, wideJSONMember{key: name})
	p.positions[name] = idx
	for idx > 0 {
		parent := (idx - 1) / 2
		if p.members[parent].key >= p.members[idx].key {
			break
		}
		p.swap(parent, idx)
		idx = parent
	}
	return idx
}

func (p *wideJSONPage) OnEvent(e jsonshape.Event) error {
	switch e.Type {
	case jsonshape.EventKey:
		if p.depth == 1 {
			p.selected = p.consider(e.KeyBytes)
		}
	case jsonshape.EventObjectStart, jsonshape.EventArrayStart:
		if p.depth == 1 && p.selected >= 0 {
			m := &p.members[p.selected]
			m.span = jsonshape.Span{Offset: p.base + e.Span.Offset, Length: e.Span.Length}
			if e.Type == jsonshape.EventObjectStart {
				m.kind = sortedJSONMemberObject
			} else {
				m.kind = sortedJSONMemberArray
			}
		}
		p.depth++
	case jsonshape.EventObjectEnd, jsonshape.EventArrayEnd:
		p.depth--
		if p.depth == 0 {
			return errSortedJSONDone
		}
	default:
		if p.depth == 1 && p.selected >= 0 {
			m := &p.members[p.selected]
			m.span = jsonshape.Span{Offset: p.base + e.Span.Offset, Length: e.Span.Length}
			m.kind = sortedJSONMemberScalar
			if e.Type == jsonshape.EventString {
				m.kind = sortedJSONMemberString
			}
		}
	}
	return nil
}

// emitWideObject selects a bounded run of sorted keys at a time. This path
// trades additional sequential range scans for a fixed live sorting index,
// without introducing scratch files or materializing the object values.
func (s *sortedJSONScan) emitWideObject(offset int64) error {
	page := wideJSONPage{positions: make(map[string]int, widePageMembers), members: make([]wideJSONMember, 0, widePageMembers)}
	buf := make([]byte, 4<<10)
	s.out.byte('{')
	first := true
	for {
		page.reset(offset)
		scan := jsonshape.NewRawValueScanner(jsonshape.WithEventHandler(&page), jsonshape.WithKeyBytes())
		complete, err := s.plan.feed(buf, offset, func(chunk []byte, _ int64) error { return scan.Feed(chunk) }, func() bool { return false })
		if err != nil {
			return err
		}
		if !complete {
			return io.ErrUnexpectedEOF
		}
		if len(page.members) == 0 {
			break
		}
		slices.SortFunc(page.members, func(a, b wideJSONMember) int { return strings.Compare(a.key, b.key) })
		for _, member := range page.members {
			if !first {
				s.out.byte(',')
			}
			first = false
			s.out.quoted(member.key)
			s.out.byte(':')
			if err := s.emitValue(member.span.Offset, member.span.Length, member.kind); err != nil {
				return err
			}
			if s.out.err != nil {
				return s.out.err
			}
		}
		if !page.sealed {
			break
		}
		page.last, page.hasLast = page.members[len(page.members)-1].key, true
	}
	s.out.byte('}')
	return s.out.err
}
