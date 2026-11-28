package openaicontrols

import (
	"bytes"
	"encoding/json"
)

const (
	Logprobs    = "aip.openai.controls.logprobs"
	TopLogprobs = "aip.openai.controls.top_logprobs"
)

func CaptureLogprobs(body, extensions map[string]json.RawMessage, chat bool) {
	if present(body["top_logprobs"]) {
		extensions[TopLogprobs] = json.RawMessage("true")
	}
	if chat && present(body["logprobs"]) {
		extensions[Logprobs] = json.RawMessage("true")
	}
}

func present(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) != 0 && !bytes.Equal(raw, []byte("null"))
}
