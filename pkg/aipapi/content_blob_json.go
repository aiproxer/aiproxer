package aipapi

import (
	"bytes"
	"slices"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// MarshalCallJSON encodes c in the canonical JSON format. It preserves the
// standard encoder path for inline calls and only materializes payloads when
// the call contains spill-backed parts.
func MarshalCallJSON(c *Call) ([]byte, error) {
	if c == nil || !HasContentBlobs(*c) {
		return jsoncodec.Marshal(c)
	}

	// Every non-nil ContentBlob is encoder-visible and its MarshalJSON
	// always fails with ErrUnmaterializedContentBlob, so the previous
	// encode-first flow's initial marshal was guaranteed-wasted work
	// proportional to everything before the first blob. Materialize
	// directly; encode errors in blob-free fields still surface from
	// the final marshal below.
	//
	// Copy only the containers holding blob fields: materializeBlobs
	// writes exclusively at non-nil blob slots (WalkBlobSlots), so
	// blob-free containers shared with the caller's original are
	// never written, and the original is never mutated.
	inline := *c
	inline.Instructions = cloneBlobMessageParts(c.Instructions)
	inline.Items = cloneBlobItems(c.Items)
	if err := inline.materializeBlobs(); err != nil {
		return nil, err
	}
	return jsoncodec.Marshal(&inline)
}

func cloneBlobItems(items []Item) []Item {
	needsClone := false
	for i := range items {
		if hasContentPartBlob(items[i].Content) || toolResultHasBlob(items[i].ToolResult) {
			needsClone = true
			break
		}
	}
	if !needsClone {
		return items
	}
	out := slices.Clone(items)
	for i, item := range items {
		if hasContentPartBlob(item.Content) {
			out[i].Content = slices.Clone(item.Content)
		}
		if toolResultHasBlob(item.ToolResult) {
			result := *item.ToolResult
			if hasContentPartBlob(result.Parts) {
				result.Parts = slices.Clone(result.Parts)
			}
			out[i].ToolResult = &result
		}
	}
	return out
}

func toolResultHasBlob(tr *ToolResultItem) bool {
	return tr != nil && (tr.OutputBlob != nil || tr.CustomOutputBlob != nil || hasContentPartBlob(tr.Parts))
}

func cloneBlobMessageParts(messages []Message) []Message {
	needsClone := false
	for i := range messages {
		if hasPartBlob(messages[i].Parts) {
			needsClone = true
			break
		}
	}
	if !needsClone {
		return messages
	}
	out := slices.Clone(messages)
	for i, m := range messages {
		if hasPartBlob(m.Parts) {
			out[i].Parts = slices.Clone(m.Parts)
		}
	}
	return out
}

func hasPartBlob(parts []Part) bool {
	for i := range parts {
		if parts[i].TextBlob != nil || parts[i].ContentBlob != nil {
			return true
		}
	}
	return false
}

type blobPayloadJSON[T string | jsoncodec.RawMessage] struct {
	inline *T
	handle **ContentBlob
}

func (p blobPayloadJSON[T]) UnmarshalJSON(data []byte) error {
	if _, isString := any(p.inline).(*string); isString && bytes.Equal(data, []byte("null")) {
		return nil
	}
	if err := jsoncodec.Unmarshal(data, p.inline); err != nil {
		return err
	}
	*p.handle = nil
	return nil
}

// These fields are decode-only shadows for the encoder's spill guards.
type ignoreBlobJSON struct{}

func (ignoreBlobJSON) UnmarshalJSON([]byte) error { return nil }

// UnmarshalJSON restores inline payloads and clears handles for replaced fields.
func (p *Part) UnmarshalJSON(data []byte) error {
	type wire Part
	return jsoncodec.Unmarshal(data, &struct {
		*wire
		Text       blobPayloadJSON[string]               `json:"Text"`
		Content    blobPayloadJSON[jsoncodec.RawMessage] `json:"Content"`
		IgnoreText ignoreBlobJSON                        `json:"-blob-text"`
		IgnoreRaw  ignoreBlobJSON                        `json:"-blob-content"`
	}{
		wire:    (*wire)(p),
		Text:    blobPayloadJSON[string]{&p.Text, &p.TextBlob},
		Content: blobPayloadJSON[jsoncodec.RawMessage]{&p.Content, &p.ContentBlob},
	})
}

// UnmarshalJSON restores inline payloads and clears handles for replaced fields.
func (cp *ContentPart) UnmarshalJSON(data []byte) error {
	type wire ContentPart
	return jsoncodec.Unmarshal(data, &struct {
		*wire
		Text       blobPayloadJSON[string] `json:"text"`
		Refusal    blobPayloadJSON[string] `json:"refusal"`
		FileData   blobPayloadJSON[string] `json:"file_data"`
		IgnoreText ignoreBlobJSON          `json:"-blob-text"`
		IgnoreRef  ignoreBlobJSON          `json:"-blob-refusal"`
		IgnoreFile ignoreBlobJSON          `json:"-blob-file_data"`
	}{
		wire:     (*wire)(cp),
		Text:     blobPayloadJSON[string]{&cp.Text, &cp.TextBlob},
		Refusal:  blobPayloadJSON[string]{&cp.Refusal, &cp.RefusalBlob},
		FileData: blobPayloadJSON[string]{&cp.FileData, &cp.FileDataBlob},
	})
}

// UnmarshalJSON restores inline payloads and clears handles for replaced fields.
func (tr *ToolResultItem) UnmarshalJSON(data []byte) error {
	type wire ToolResultItem
	return jsoncodec.Unmarshal(data, &struct {
		*wire
		Output       blobPayloadJSON[string]               `json:"output"`
		CustomOutput blobPayloadJSON[jsoncodec.RawMessage] `json:"custom_output"`
		IgnoreOutput ignoreBlobJSON                        `json:"-blob-output"`
		IgnoreCustom ignoreBlobJSON                        `json:"-blob-custom_output"`
	}{
		wire:         (*wire)(tr),
		Output:       blobPayloadJSON[string]{&tr.Output, &tr.OutputBlob},
		CustomOutput: blobPayloadJSON[jsoncodec.RawMessage]{&tr.CustomOutput, &tr.CustomOutputBlob},
	})
}
