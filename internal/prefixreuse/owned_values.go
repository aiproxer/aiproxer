package prefixreuse

import (
	"encoding/json"
	"math"
	"strings"
	"unsafe"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// One fixed traversal counts without allocating, then clones the mutable
// graph (slices, pointed-to structs, []byte fields) after reservation.
// Staging additionally clones strings (cloneText): a producer string can
// be a substring of a much larger allocation (for example TrimSpace of a
// padded ID), and charges cover string capacities, so the retained entry
// must own compact copies. Verified egress shares the entry's strings
// instead: they are already compact and strings are immutable. This
// deliberately does not retain maps, interfaces or blob-backed content.
type valueOwner struct {
	bytes     int64
	ok        bool
	clone     bool
	cloneText bool
}

func (o *valueOwner) add(n int64) {
	var ok bool
	o.bytes, ok = checkedAdd(o.bytes, n)
	o.ok = o.ok && ok
}

func (o *valueOwner) text(s string) string {
	o.add(int64(len(s)))
	if o.cloneText {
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
	p.Reasoning = o.reasoning(p.Reasoning)
	return p
}

func (o *valueOwner) reasoning(r *aipapi.ReasoningPart) *aipapi.ReasoningPart {
	if r == nil {
		return nil
	}
	o.add(int64(unsafe.Sizeof(aipapi.ReasoningPart{})))
	out := *r
	out.ID = o.text(out.ID)
	out.Dialect = aipapi.ReasoningDialect(o.text(string(out.Dialect)))
	out.Status = aipapi.ItemStatus(o.text(string(out.Status)))
	out.Text = o.text(out.Text)
	out.Signature = o.text(out.Signature)
	out.Opaque = o.raw(out.Opaque)
	out.Summary = o.raw(out.Summary)
	out.Content = o.raw(out.Content)
	out.EncryptedContent = o.raw(out.EncryptedContent)
	if o.clone {
		return &out
	}
	return r
}

func (o *valueOwner) contentParts(parts []aipapi.ContentPart) []aipapi.ContentPart {
	if int64(len(parts)) > math.MaxInt64/int64(unsafe.Sizeof(aipapi.ContentPart{})) {
		o.ok = false
		return nil
	}
	o.add(int64(len(parts)) * int64(unsafe.Sizeof(aipapi.ContentPart{})))
	out := parts
	if o.clone && parts != nil {
		out = make([]aipapi.ContentPart, len(parts))
	}
	for i, cp := range parts {
		cp = o.contentPart(cp)
		if o.clone {
			out[i] = cp
		}
	}
	return out
}

func (o *valueOwner) contentPart(cp aipapi.ContentPart) aipapi.ContentPart {
	if cp.TextBlob != nil || cp.FileDataBlob != nil || cp.RefusalBlob != nil {
		o.ok = false
		return aipapi.ContentPart{}
	}
	cp.Kind = aipapi.ContentPartKind(o.text(string(cp.Kind)))
	cp.Text = o.text(cp.Text)
	cp.ImageRef = o.text(cp.ImageRef)
	cp.ImageMIME = o.text(cp.ImageMIME)
	cp.FileRef = o.text(cp.FileRef)
	cp.FileData = o.text(cp.FileData)
	cp.FileMIME = o.text(cp.FileMIME)
	cp.FileName = o.text(cp.FileName)
	cp.VideoRef = o.text(cp.VideoRef)
	cp.VideoMIME = o.text(cp.VideoMIME)
	cp.Refusal = o.text(cp.Refusal)
	cp.ChatRefusalContent = aipapi.ChatRefusalContent(o.text(string(cp.ChatRefusalContent)))
	cp.Reasoning = o.reasoning(cp.Reasoning)
	cp.Summary = o.text(cp.Summary)
	if cp.Annotation != nil {
		o.add(int64(unsafe.Sizeof(aipapi.AnnotationPart{})))
		a := *cp.Annotation
		a.Type = o.text(a.Type)
		a.Data = o.raw(a.Data)
		if o.clone {
			cp.Annotation = &a
		}
	}
	cp.AssistantRef = o.text(cp.AssistantRef)
	if cp.Extension != nil {
		o.add(int64(unsafe.Sizeof(aipapi.ExtensionContentPart{})))
		e := *cp.Extension
		e.Namespace = o.text(e.Namespace)
		e.Type = o.text(e.Type)
		e.Implementor = o.text(e.Implementor)
		e.Data = o.raw(e.Data)
		if o.clone {
			cp.Extension = &e
		}
	}
	return cp
}

func (o *valueOwner) item(it aipapi.Item) aipapi.Item {
	o.add(int64(unsafe.Sizeof(aipapi.Item{})))
	it.Kind = aipapi.ItemKind(o.text(string(it.Kind)))
	it.ID = o.text(it.ID)
	it.Status = aipapi.ItemStatus(o.text(string(it.Status)))
	it.Role = aipapi.Role(o.text(string(it.Role)))
	it.Phase = aipapi.AssistantPhase(o.text(string(it.Phase)))
	it.Content = o.contentParts(it.Content)
	if it.Reference != nil {
		o.add(int64(unsafe.Sizeof(aipapi.ItemReference{})))
		r := *it.Reference
		r.ID = o.text(r.ID)
		if o.clone {
			it.Reference = &r
		}
	}
	if it.ToolCall != nil {
		o.add(int64(unsafe.Sizeof(aipapi.ToolCallItem{})))
		tc := *it.ToolCall
		tc.CallID = o.text(tc.CallID)
		tc.Name = o.text(tc.Name)
		tc.Arguments = o.text(tc.Arguments)
		tc.CustomArgumentJSON = o.text(tc.CustomArgumentJSON)
		tc.ProviderItemID = o.text(tc.ProviderItemID)
		if o.clone {
			it.ToolCall = &tc
		}
	}
	if it.ToolResult != nil {
		if it.ToolResult.OutputBlob != nil || it.ToolResult.CustomOutputBlob != nil {
			o.ok = false
			return aipapi.Item{}
		}
		o.add(int64(unsafe.Sizeof(aipapi.ToolResultItem{})))
		tr := *it.ToolResult
		tr.CallID = o.text(tr.CallID)
		tr.Name = o.text(tr.Name)
		tr.Output = o.text(tr.Output)
		tr.CustomOutput = o.raw(tr.CustomOutput)
		tr.Parts = o.contentParts(tr.Parts)
		tr.ProviderItemID = o.text(tr.ProviderItemID)
		if o.clone {
			it.ToolResult = &tr
		}
	}
	if it.Reasoning != nil {
		o.add(int64(unsafe.Sizeof(aipapi.ReasoningItem{})))
		r := *it.Reasoning
		r.Reasoning = o.reasoning(r.Reasoning)
		if o.clone {
			it.Reasoning = &r
		}
	}
	if it.Compaction != nil {
		o.add(int64(unsafe.Sizeof(aipapi.CompactionItem{})))
		c := *it.Compaction
		c.EncapsulatedID = o.text(c.EncapsulatedID)
		c.Dialect = o.text(c.Dialect)
		c.Implementor = o.text(c.Implementor)
		c.EncryptedContent = o.text(c.EncryptedContent)
		c.Opaque = o.raw(c.Opaque)
		if o.clone {
			it.Compaction = &c
		}
	}
	if it.MessageEnvelope != nil {
		envelope := *it.MessageEnvelope
		if envelope.Metadata != nil {
			o.ok = false
			return aipapi.Item{}
		}
		o.add(int64(unsafe.Sizeof(aipapi.MessageEnvelope{})))
		envelope.GroupID = o.text(envelope.GroupID)
		envelope.Origin = aipapi.MessageOrigin(o.text(string(envelope.Origin)))
		envelope.Role = aipapi.Role(o.text(string(envelope.Role)))
		if envelope.Name != nil {
			o.add(int64(unsafe.Sizeof(string(""))))
			name := o.text(*envelope.Name)
			if o.clone {
				envelope.Name = &name
			}
		}
		if o.clone {
			it.MessageEnvelope = &envelope
		}
	}
	if it.Extension != nil {
		o.add(int64(unsafe.Sizeof(aipapi.OpaqueExtension{})))
		e := *it.Extension
		e.Namespace = o.text(e.Namespace)
		e.Type = o.text(e.Type)
		e.Implementor = o.text(e.Implementor)
		e.Direction = o.text(e.Direction)
		e.Data = o.raw(e.Data)
		if o.clone {
			it.Extension = &e
		}
	}
	return it
}
