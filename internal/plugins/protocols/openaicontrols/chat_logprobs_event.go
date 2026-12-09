package openaicontrols

import (
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const (
	chatLogprobsNamespace = "openai.chat"
	chatLogprobsType      = "logprobs.v1"
	chatRefusalType       = "refusal.v1"
)

func ChatLogprobsEvent(raw string) aipapi.Event {
	return chatMetadataEvent(chatLogprobsType, jsoncodec.RawMessage(raw))
}

func ChatRefusalEvent(text string) aipapi.Event {
	raw, _ := jsoncodec.Marshal(text)
	return chatMetadataEvent(chatRefusalType, raw)
}

func chatMetadataEvent(kind string, data jsoncodec.RawMessage) aipapi.Event {
	return aipapi.Event{
		Kind: aipapi.EventItem,
		Item: &aipapi.Item{
			Kind: aipapi.ItemKindExtension,
			Extension: &aipapi.OpaqueExtension{
				Namespace: chatLogprobsNamespace,
				Type:      kind,
				Direction: "response",
				Data:      data,
			},
		},
	}
}

func ChatLogprobsFromEvent(event aipapi.Event) jsoncodec.RawMessage {
	return chatMetadataFromEvent(event, chatLogprobsType)
}

func ChatRefusalFromEvent(event aipapi.Event) (string, error) {
	var text string
	if raw := chatMetadataFromEvent(event, chatRefusalType); len(raw) != 0 {
		if err := jsoncodec.Unmarshal(raw, &text); err != nil {
			return "", err
		}
	}
	return text, nil
}

func chatMetadataFromEvent(event aipapi.Event, kind string) jsoncodec.RawMessage {
	if event.Kind != aipapi.EventItem || event.Item == nil || event.Item.Kind != aipapi.ItemKindExtension {
		return nil
	}
	ext := event.Item.Extension
	if ext == nil || ext.Namespace != chatLogprobsNamespace || ext.Type != kind || ext.Direction != "response" {
		return nil
	}
	return ext.Data
}
