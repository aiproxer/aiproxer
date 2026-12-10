package openaicontrols

import (
	"bytes"

	"github.com/aiproxer/aiproxer/internal/capabilityfacts"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const (
	Logprobs    = capabilityfacts.ChatLogprobs
	TopLogprobs = capabilityfacts.ChatTopLogprobs
)

func CaptureLogprobs(body, extensions map[string]jsoncodec.RawMessage, chat bool) {
	if raw := body["top_logprobs"]; present(raw) {
		if !chat {
			raw = jsoncodec.RawMessage("true")
		}
		extensions[TopLogprobs] = raw
	}
	if raw := body["logprobs"]; chat && present(raw) {
		extensions[Logprobs] = raw
	}
}

func present(raw jsoncodec.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) != 0 && !bytes.Equal(raw, []byte("null"))
}
