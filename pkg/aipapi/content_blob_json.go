package aipapi

import (
	"bytes"
	"errors"
	"slices"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

// MarshalCallJSON encodes c in the canonical JSON format. It preserves the
// standard encoder path for inline calls and only materializes payloads when
// the call contains spill-backed parts.
func MarshalCallJSON(c *Call) ([]byte, error) {
	data, err := jsoncodec.Marshal(c)
	if !errors.Is(err, ErrUnmaterializedContentBlob) {
		return data, err
	}

	// Copy only the containers holding blob fields. The remaining fields
	// are read-only and keep their original JSON presence.
	inline := *c
	inline.Instructions = cloneBlobMessageParts(c.Instructions)
	inline.Messages = cloneBlobMessageParts(c.Messages)
	inline.Items = slices.Clone(c.Items)
	for i, item := range c.Items {
		inline.Items[i].Content = slices.Clone(item.Content)
		if item.ToolResult != nil {
			result := *item.ToolResult
			result.Parts = slices.Clone(result.Parts)
			inline.Items[i].ToolResult = &result
		}
	}
	if err := inline.materializeBlobs(); err != nil {
		return nil, err
	}
	return jsoncodec.Marshal(&inline)
}

func cloneBlobMessageParts(messages []Message) []Message {
	out := slices.Clone(messages)
	for i, m := range messages {
		out[i].Parts = slices.Clone(m.Parts)
	}
	return out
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
