package aipapi

import (
	"maps"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// cloneSlice copies a slice so the clone owns no part of the original backing
// array: nil stays nil, an empty slice becomes a fresh S{} with no reference
// to the original array, and anything else is copied element-wise.
func cloneSlice[S ~[]E, E any](s S) S {
	if s == nil {
		return nil
	}
	if len(s) == 0 {
		return S{}
	}
	return append(S(nil), s...)
}

// CloneCall returns an isolated copy of c, preserving nil and empty containers.
// Immutable ContentBlob handles are shared, not opened or copied.
func CloneCall(c Call) Call {
	out := c
	out.Instructions = cloneMessages(c.Instructions)
	out.Messages = cloneMessages(c.Messages)
	out.Items = cloneItems(c.Items)
	out.Decision = cloneDecisionRequest(c.Decision)
	out.Tools = cloneTools(c.Tools)
	out.Options = CloneGenerationOptions(c.Options)
	out.ToolChoice.AllowedTools = cloneSlice(c.ToolChoice.AllowedTools)
	if c.Extensions != nil {
		out.Extensions = make(map[string]jsoncodec.RawMessage, len(c.Extensions))
		for k, v := range c.Extensions {
			out.Extensions[k] = cloneSlice(v)
		}
	}
	out.SemanticExtensions = cloneSlice(c.SemanticExtensions)
	for i := range out.SemanticExtensions {
		out.SemanticExtensions[i].Data = cloneSlice(out.SemanticExtensions[i].Data)
	}
	out.Session.Metadata = maps.Clone(c.Session.Metadata)
	return out
}

func cloneDecisionRequest(in *DecisionRequest) *DecisionRequest {
	if in == nil {
		return nil
	}
	out := *in
	out.Evidence = cloneSlice(in.Evidence)
	out.Questions = cloneSlice(in.Questions)
	for i := range out.Questions {
		q := &out.Questions[i]
		q.Instructions = cloneSlice(q.Instructions)
		q.TrueCriteria = cloneSlice(q.TrueCriteria)
		q.FalseCriteria = cloneSlice(q.FalseCriteria)
		q.Options = cloneSlice(q.Options)
		for j := range q.Options {
			q.Options[j].Description = cloneSlice(q.Options[j].Description)
		}
		q.Levels = cloneSlice(q.Levels)
		for j := range q.Levels {
			q.Levels[j] = cloneSlice(q.Levels[j])
		}
	}
	return &out
}

// CloneGenerationOptions returns a copy with independent pointer fields.
func CloneGenerationOptions(o GenerationOptions) GenerationOptions {
	out := o
	if o.Temperature != nil {
		t := *o.Temperature
		out.Temperature = &t
	}
	if o.MaxOutputTokens != nil {
		n := *o.MaxOutputTokens
		out.MaxOutputTokens = &n
	}
	if o.TopP != nil {
		p := *o.TopP
		out.TopP = &p
	}
	if o.TopK != nil {
		k := *o.TopK
		out.TopK = &k
	}
	out.StopSequences = cloneSlice(o.StopSequences)
	if o.Seed != nil {
		out.Seed = new(*o.Seed)
	}
	if o.PresencePenalty != nil {
		out.PresencePenalty = new(*o.PresencePenalty)
	}
	if o.FrequencyPenalty != nil {
		out.FrequencyPenalty = new(*o.FrequencyPenalty)
	}
	if o.LogitBias != nil {
		out.LogitBias = new(maps.Clone(*o.LogitBias))
	}
	if o.Suffix != nil {
		out.Suffix = new(*o.Suffix)
	}
	if o.Thinking != nil {
		thinking := *o.Thinking
		out.Thinking = &thinking
	}
	if o.ParallelToolCalls != nil {
		b := *o.ParallelToolCalls
		out.ParallelToolCalls = &b
	}
	return out
}

func cloneMessages(in []Message) []Message {
	out := cloneSlice(in)
	for i := range out {
		if in[i].Name != nil {
			out[i].Name = new(*in[i].Name)
		}
		out[i].Parts = cloneParts(in[i].Parts)
		out[i].Metadata = maps.Clone(in[i].Metadata)
	}
	return out
}

func cloneParts(in []Part) []Part {
	out := cloneSlice(in)
	for i := range out {
		out[i].Content = cloneSlice(in[i].Content)
		out[i].Reasoning = cloneReasoningPart(in[i].Reasoning)
	}
	return out
}

func cloneReasoningPart(in *ReasoningPart) *ReasoningPart {
	if in == nil {
		return nil
	}
	out := *in
	out.Opaque = cloneSlice(in.Opaque)
	out.Summary = cloneSlice(in.Summary)
	out.Content = cloneSlice(in.Content)
	out.EncryptedContent = cloneSlice(in.EncryptedContent)
	return &out
}

func cloneTools(in []ToolDef) []ToolDef {
	out := cloneSlice(in)
	for i := range out {
		if in[i].Custom != nil {
			out[i].Custom = new(*in[i].Custom)
		}
		out[i].Parameters = cloneSlice(in[i].Parameters)
	}
	return out
}

func cloneItems(in []Item) []Item {
	out := cloneSlice(in)
	for i := range in {
		out[i] = cloneItemValue(in[i])
	}
	return out
}

// cloneItemValue returns a deep copy of one canonical item. It is the shared
// single-item clone used by call cloning and by event carriers that retain an
// item (EventItem).
func cloneItemValue(in Item) Item {
	out := in
	out.MessageEnvelope = cloneMessageEnvelope(in.MessageEnvelope)
	out.Content = cloneContentParts(in.Content)
	if in.Reference != nil {
		ref := *in.Reference
		out.Reference = &ref
	}
	if in.ToolCall != nil {
		tc := *in.ToolCall
		out.ToolCall = &tc
	}
	if in.ToolResult != nil {
		tr := *in.ToolResult
		tr.CustomOutput = cloneSlice(in.ToolResult.CustomOutput)
		tr.Parts = cloneContentParts(in.ToolResult.Parts)
		out.ToolResult = &tr
	}
	if in.Reasoning != nil {
		ri := *in.Reasoning
		if in.Reasoning.Reasoning != nil {
			ri.Reasoning = cloneReasoningPart(in.Reasoning.Reasoning)
		}
		out.Reasoning = &ri
	}
	if in.Compaction != nil {
		ci := *in.Compaction
		ci.Opaque = cloneSlice(in.Compaction.Opaque)
		out.Compaction = &ci
	}
	if in.Extension != nil {
		ext := *in.Extension
		ext.Data = cloneSlice(in.Extension.Data)
		out.Extension = &ext
	}
	return out
}

func cloneContentParts(in []ContentPart) []ContentPart {
	out := cloneSlice(in)
	for i := range out {
		out[i].Reasoning = cloneReasoningPart(in[i].Reasoning)
		if in[i].Annotation != nil {
			ann := *in[i].Annotation
			ann.Data = cloneSlice(in[i].Annotation.Data)
			out[i].Annotation = &ann
		}
		if in[i].Extension != nil {
			ext := *in[i].Extension
			ext.Data = cloneSlice(in[i].Extension.Data)
			out[i].Extension = &ext
		}
	}
	return out
}
