// Package appmetadata carries application metadata within a single wire protocol.
package appmetadata

import (
	"encoding/json"
	"strings"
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

func Capture(ext map[string]json.RawMessage, carrier string, metadata map[string]string) {
	if application := Filter(metadata); len(application) > 0 {
		raw, _ := json.Marshal(application)
		ext[carrier] = raw
	}
}

func Read(ext map[string]json.RawMessage, carrier string) map[string]string {
	var metadata map[string]string
	if raw := ext[carrier]; len(raw) > 0 && json.Unmarshal(raw, &metadata) == nil {
		return Filter(metadata)
	}
	return nil
}
