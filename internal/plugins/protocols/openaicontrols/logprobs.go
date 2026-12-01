package openaicontrols

import (
	"bytes"
	"encoding/json"

	"github.com/aiproxer/aiproxer/internal/capabilityfacts"
)

const (
	Logprobs    = capabilityfacts.ChatLogprobs
	TopLogprobs = capabilityfacts.ChatTopLogprobs
)

func CaptureLogprobs(body, extensions map[string]json.RawMessage, chat bool) {
	if raw := body["top_logprobs"]; present(raw) {
		if !chat {
			raw = json.RawMessage("true")
		}
		extensions[TopLogprobs] = raw
	}
	if raw := body["logprobs"]; chat && present(raw) {
		extensions[Logprobs] = raw
	}
}

func present(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) != 0 && !bytes.Equal(raw, []byte("null"))
}
