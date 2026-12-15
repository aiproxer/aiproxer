package aipapi_test

import (
	"encoding/json"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestIsInternalExtensionKey(t *testing.T) {
	t.Parallel()
	internal := []string{
		"aip.openairesponses.store",
		"aip.wire.responses_metadata",
		"openrouter.include",
		"openrouter.provider",
		"nvidia.extra_body.foo",
		"openairesponses.model",
		"openailegacy.model",
		"openailegacy.stream_options",
		"gemini.model",
		"anthropic.model",
		" aip.openai.controls.logprobs ",
	}
	for _, key := range internal {
		if !aipapi.IsInternalExtensionKey(key) {
			t.Errorf("IsInternalExtensionKey(%q) = false, want true", key)
		}
	}
	passthrough := []string{
		"",
		"valid_ext",
		"acme:extension_key",
		"vendor:token",
		"include",
		"model",
	}
	for _, key := range passthrough {
		if aipapi.IsInternalExtensionKey(key) {
			t.Errorf("IsInternalExtensionKey(%q) = true, want false", key)
		}
	}
}

func TestDeriveProtocolRequirements_ignoresFrontendWireMetadataExtensions(t *testing.T) {
	t.Parallel()

	call := aipapi.Call{
		Extensions: map[string]json.RawMessage{
			"openairesponses.model":      json.RawMessage(`"gpt-4o-mini"`),
			"openrouter.upstream_flavor": json.RawMessage(`"responses"`),
		},
		Items: []aipapi.Item{{
			Kind:    aipapi.ItemKindMessage,
			Role:    aipapi.RoleUser,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}},
		}},
	}
	req := aipapi.DeriveProtocolRequirements(call)
	for _, c := range req.Capabilities {
		if c == aipapi.CapabilityOpaqueExtensions {
			t.Fatalf("wire metadata must not require opaque extensions: %#v", req)
		}
	}
	if len(req.ExtensionTypes) != 0 {
		t.Fatalf("extension types=%#v", req.ExtensionTypes)
	}
}
