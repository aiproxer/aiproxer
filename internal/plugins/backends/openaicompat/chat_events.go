package openaicompat

import (
	legacybackend "github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/openai/openai-go/v3"
)

// ChatCompletionEvents converts a non-streaming ChatCompletion response into
// a canonical event slice. The caller owns the returned slice.
func ChatCompletionEvents(comp openai.ChatCompletion) []aipapi.Event {
	return legacybackend.CompletionEvents(comp)
}
