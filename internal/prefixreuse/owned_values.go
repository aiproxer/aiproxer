package prefixreuse

import (
	"encoding/json"
	"math"
	"strings"
	"unsafe"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// One fixed traversal counts without allocating, then clones after reservation.
// This deliberately does not retain maps, interfaces or blob-backed content.
type valueOwner struct {
	bytes int64
	ok    bool
	clone bool
}

func (o *valueOwner) add(n int64) {
	var ok bool
	o.bytes, ok = checkedAdd(o.bytes, n)
	o.ok = o.ok && ok
}

func (o *valueOwner) text(s string) string {
	o.add(int64(len(s)))
	if o.clone {
		return strings.Clone(s)
	}
	return s
}

func (o *valueOwner) raw(b json.RawMessage) json.RawMessage {
	o.add(int64(len(b)))
	if !o.clone || b == nil {
		return b
	}
	out := make(json.RawMessage, len(b))
	copy(out, b)
	return out
}

func (o *valueOwner) message(m aipapi.Message) aipapi.Message {
	if m.Metadata != nil {
		o.ok = false
		return aipapi.Message{}
	}
	m.Role = aipapi.Role(o.text(string(m.Role)))
	if m.Name != nil {
		o.add(int64(unsafe.Sizeof(string(""))))
		name := o.text(*m.Name)
		if o.clone {
			m.Name = &name
		}
	}
	if int64(len(m.Parts)) > math.MaxInt64/int64(unsafe.Sizeof(aipapi.Part{})) {
		o.ok = false
		return aipapi.Message{}
	}
	o.add(int64(len(m.Parts)) * int64(unsafe.Sizeof(aipapi.Part{})))
	parts := m.Parts
	if o.clone && parts != nil {
		m.Parts = make([]aipapi.Part, len(parts))
	}
	for i, p := range parts {
		p = o.part(p)
		if o.clone {
			m.Parts[i] = p
		}
	}
	return m
}

func (o *valueOwner) part(p aipapi.Part) aipapi.Part {
	if p.TextBlob != nil || p.ContentBlob != nil {
		o.ok = false
		return aipapi.Part{}
	}
	p.Kind = aipapi.PartKind(o.text(string(p.Kind)))
	p.Text = o.text(p.Text)
	p.ChatRefusalContent = aipapi.ChatRefusalContent(o.text(string(p.ChatRefusalContent)))
	p.ImageRef = o.text(p.ImageRef)
	p.ImageMIME = o.text(p.ImageMIME)
	p.FileRef = o.text(p.FileRef)
	p.FileMIME = o.text(p.FileMIME)
	p.FileName = o.text(p.FileName)
	p.ToolCallID = o.text(p.ToolCallID)
	p.ToolName = o.text(p.ToolName)
	p.Content = o.raw(p.Content)
	p.ProviderToolItemID = o.text(p.ProviderToolItemID)
	if p.Reasoning != nil {
		o.add(int64(unsafe.Sizeof(aipapi.ReasoningPart{})))
		r := *p.Reasoning
		r.Dialect = aipapi.ReasoningDialect(o.text(string(r.Dialect)))
		r.Text = o.text(r.Text)
		r.Signature = o.text(r.Signature)
		r.Opaque = o.raw(r.Opaque)
		r.Summary = o.raw(r.Summary)
		r.Content = o.raw(r.Content)
		r.EncryptedContent = o.raw(r.EncryptedContent)
		if o.clone {
			p.Reasoning = &r
		}
	}
	return p
}
