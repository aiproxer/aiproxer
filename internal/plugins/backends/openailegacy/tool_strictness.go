package openailegacy

import (
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/capabilityfacts"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func requestedMessagesToolStrictness(call aipapi.Call) []string {
	if raw := call.Extensions[capabilityfacts.AnthropicStrictTools]; call.Invocation.Operation == aipapi.OperationAnthropicMessages && len(raw) != 0 {
		var tools []string
		if jsoncodec.Unmarshal(raw, &tools) == nil {
			return tools
		}
	}
	return nil
}

func MessagesToolStrictnessLoss(call aipapi.Call, model string) bool {
	requested := requestedMessagesToolStrictness(call)
	if len(requested) == 0 {
		return false
	}
	for _, tool := range call.Tools {
		if !slices.Contains(requested, tool.Name) {
			continue
		}
		var schema map[string]any
		if jsoncodec.Unmarshal(tool.Parameters, &schema) != nil || !chatStrictToolSchema(schema, model) {
			return true
		}
	}
	return false
}

// https://developers.openai.com/api/docs/guides/structured-outputs#supported-schemas
func chatStrictToolSchema(schema map[string]any, model string) bool {
	_, rootAnyOf := schema["anyOf"]
	budget := chatStrictSchemaBudget{formats: !strings.HasPrefix(model, "ft:")}
	return !rootAnyOf && schema["type"] == "object" && budget.check(schema, 1)
}

type chatStrictSchemaBudget struct {
	formats                bool
	properties, enumValues int
	textBytes              int
}

func (b *chatStrictSchemaBudget) check(schema map[string]any, depth int) bool {
	if depth > 10 || len(schema) == 0 {
		return false
	}
	for keyword, value := range schema {
		switch keyword {
		case "type", "title", "description", "properties", "required", "additionalProperties", "items", "anyOf":
		case "format":
			format, ok := value.(string)
			if !b.formats || !ok || !chatStrictStringFormat(format) || !chatStrictSchemaHasType(schema, "string") {
				return false
			}
		case "enum":
			values, ok := value.([]any)
			if !ok || len(values) == 0 || !b.addEnum(values) {
				return false
			}
		case "const":
			if text, ok := value.(string); ok {
				b.textBytes += len(text)
			}
		default:
			return false
		}
	}
	if raw, present := schema["anyOf"]; present {
		variants, ok := raw.([]any)
		if !ok || len(variants) == 0 {
			return false
		}
		for _, variant := range variants {
			child, ok := variant.(map[string]any)
			if !ok || !b.check(child, depth+1) {
				return false
			}
		}
	}
	if raw, present := schema["items"]; present {
		child, ok := raw.(map[string]any)
		if !ok || !b.check(child, depth+1) {
			return false
		}
	}
	_, hasProperties := schema["properties"]
	if !chatStrictSchemaHasType(schema, "object") && !hasProperties {
		return b.textBytes <= 120000
	}
	props, validProperties := schema["properties"].(map[string]any)
	required, validRequired := schema["required"].([]any)
	if (hasProperties && !validProperties) || !validRequired || schema["additionalProperties"] != false || len(required) != len(props) {
		return false
	}
	b.properties += len(props)
	if b.properties > 5000 {
		return false
	}
	for name, value := range props {
		b.textBytes += len(name)
		child, ok := value.(map[string]any)
		if !ok || !slices.Contains(required, any(name)) || !b.check(child, depth+1) {
			return false
		}
	}
	return b.textBytes <= 120000
}

func (b *chatStrictSchemaBudget) addEnum(values []any) bool {
	b.enumValues += len(values)
	bytes := 0
	for _, value := range values {
		if text, ok := value.(string); ok {
			bytes += len(text)
		}
	}
	b.textBytes += bytes
	return b.enumValues <= 1000 && (len(values) <= 250 || bytes <= 15000)
}

func chatStrictSchemaHasType(schema map[string]any, kind string) bool {
	types, _ := schema["type"].([]any)
	return schema["type"] == kind || slices.Contains(types, any(kind))
}

func chatStrictStringFormat(format string) bool {
	switch format {
	case "date-time", "time", "date", "duration", "email", "hostname", "ipv4", "ipv6", "uuid":
		return true
	default:
		return false
	}
}
