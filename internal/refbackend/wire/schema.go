// Package wire validates reference backend requests against pinned vendor schemas.
package wire

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed openai.json
var openAI []byte

//go:embed anthropic.json
var anthropic []byte

//go:embed gemini.json
var gemini []byte

var (
	chatSchema               = sync.OnceValue(func() *jsonschema.Schema { return compile(loadSnapshot(openAI), "#/$defs/CreateChatCompletionRequest") })
	responsesSchema          = sync.OnceValue(func() *jsonschema.Schema { return compile(loadSnapshot(openAI), "#/$defs/CreateResponse") })
	messagesSchema           = sync.OnceValue(func() *jsonschema.Schema { return compile(loadSnapshot(anthropic), "") })
	generateSchema           = sync.OnceValue(func() *jsonschema.Schema { return compile(loadSnapshot(gemini), "") })
	compatibleMessagesSchema = sync.OnceValue(func() *jsonschema.Schema {
		document := loadSnapshot(anthropic)
		definitions, _ := document["$defs"].(map[string]any)
		thinking, ok := definitions["ThinkingConfigEnabled"].(map[string]any)
		if !ok {
			panic("refbackend schema has no ThinkingConfigEnabled definition")
		}
		thinking["required"] = []any{"type"}
		return compile(document, "")
	})
)

type offlineLoader struct{}

func (offlineLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("unexpected reference to %s", url)
}

func loadSnapshot(snapshot []byte) map[string]any {
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(snapshot))
	if err != nil {
		panic(fmt.Errorf("read refbackend schema: %w", err))
	}
	object, ok := document.(map[string]any)
	if !ok {
		panic("refbackend schema must be a JSON object")
	}
	return object
}

func compile(document map[string]any, fragment string) *jsonschema.Schema {
	const resource = "mem://refbackend/request.json"
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(offlineLoader{})
	if err := compiler.AddResource(resource, document); err != nil {
		panic(fmt.Errorf("load refbackend schema: %w", err))
	}
	schema, err := compiler.Compile(resource + fragment)
	if err != nil {
		panic(fmt.Errorf("compile refbackend schema: %w", err))
	}
	return schema
}

func ValidateChat(body []byte) (map[string]any, error) {
	return validate(chatSchema(), body)
}

func ValidateResponses(body []byte) (map[string]any, error) {
	return validate(responsesSchema(), body)
}

func ValidateMessages(body []byte, optionalThinkingBudget bool) (map[string]any, error) {
	schema := messagesSchema
	if optionalThinkingBudget {
		schema = compatibleMessagesSchema
	}
	object, err := validate(schema(), body)
	if err != nil {
		return nil, err
	}
	return object, checkMessagesPlacement(object)
}

func ValidateGenerateContent(body []byte) (map[string]any, error) {
	return validate(generateSchema(), body)
}

func validate(schema *jsonschema.Schema, body []byte) (map[string]any, error) {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("expected a JSON request object")
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("expected a JSON request object")
	}
	if err := schema.Validate(object); err != nil {
		return nil, err
	}
	return object, nil
}

func HasTools(object map[string]any) bool {
	tools, _ := object["tools"].([]any)
	return len(tools) != 0
}

// checkMessagesPlacement applies the placement rules shared by Claude
// models that support mid-conversation system messages.
func checkMessagesPlacement(object map[string]any) error {
	messages, _ := object["messages"].([]any)
	for i := 0; i < len(messages); i++ {
		if messageRole(messages[i]) != "system" {
			continue
		}
		start := i
		for i+1 < len(messages) && messageRole(messages[i+1]) == "system" {
			i++
		}
		if start == 0 {
			return errors.New("messages[0]: initial instructions belong in top-level system")
		}
		if !canPrecedeSystem(messages[start-1]) || (i+1 < len(messages) && messageRole(messages[i+1]) != "assistant") {
			return fmt.Errorf("messages[%d]: system content must appear between a user turn or server tool result and an assistant turn or the end of messages", start)
		}
	}
	return nil
}

func messageRole(message any) string {
	fields, _ := message.(map[string]any)
	role, _ := fields["role"].(string)
	return role
}

func canPrecedeSystem(message any) bool {
	if messageRole(message) == "user" {
		return true
	}
	fields, _ := message.(map[string]any)
	blocks, _ := fields["content"].([]any)
	if len(blocks) == 0 {
		return false
	}
	last, _ := blocks[len(blocks)-1].(map[string]any)
	kind, _ := last["type"].(string)
	return strings.HasSuffix(kind, "_tool_result")
}

func WriteOpenAIError(w http.ResponseWriter, err error) {
	writeBadRequest(w, map[string]any{"error": map[string]any{
		"type": "invalid_request_error", "message": err.Error(), "param": nil, "code": nil,
	}})
}

func WriteAnthropicError(w http.ResponseWriter, err error) {
	writeBadRequest(w, map[string]any{"type": "error", "error": map[string]any{
		"type": "invalid_request_error", "message": err.Error(),
	}})
}

func WriteGeminiError(w http.ResponseWriter, err error) {
	writeBadRequest(w, map[string]any{"error": map[string]any{
		"code": http.StatusBadRequest, "status": "INVALID_ARGUMENT", "message": err.Error(),
	}})
}

func writeBadRequest(w http.ResponseWriter, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(body)
}
