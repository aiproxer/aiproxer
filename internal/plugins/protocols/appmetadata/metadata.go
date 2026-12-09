// Package appmetadata carries application metadata within a single wire protocol.
package appmetadata

import (
	"strings"

	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const (
	Responses       = "aip.wire.responses_metadata"
	ChatCompletions = "aip.wire.chat_completions_metadata"
	Anthropic       = "aip.wire.anthropic_metadata"
)

func HasReserved(metadata map[string]string) bool {
	for key := range metadata {
		if strings.HasPrefix(key, "aip_") {
			return true
		}
	}
	return false
}

func Filter(metadata map[string]string) map[string]string {
	var application map[string]string
	for key, value := range metadata {
		if strings.HasPrefix(key, "aip_") {
			continue
		}
		if application == nil {
			application = make(map[string]string)
		}
		application[key] = value
	}
	return application
}

func Capture(ext map[string]jsoncodec.RawMessage, carrier string, metadata map[string]string) {
	if application := Filter(metadata); len(application) > 0 {
		raw, _ := jsoncodec.Marshal(application)
		ext[carrier] = raw
	}
}

func Read(ext map[string]jsoncodec.RawMessage, carrier string) map[string]string {
	var metadata map[string]string
	if raw := ext[carrier]; len(raw) > 0 && jsoncodec.Unmarshal(raw, &metadata) == nil {
		return Filter(metadata)
	}
	return nil
}
