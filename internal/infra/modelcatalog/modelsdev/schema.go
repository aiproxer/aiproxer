package modelsdev

import "github.com/aiproxer/aiproxer/pkg/jsoncodec"

// wireProvider is the decoded subset of a models.dev provider record used at runtime.
type wireProvider struct {
	ID     string               `json:"id"`
	Models jsoncodec.RawMessage `json:"models"`
}

// wireModel is the decoded subset of a models.dev model record used at runtime.
type wireModel struct {
	ID               string               `json:"id"`
	Modalities       jsoncodec.RawMessage `json:"modalities,omitempty"`
	Reasoning        *bool                `json:"reasoning,omitempty"`
	ToolCall         *bool                `json:"tool_call,omitempty"`
	StructuredOutput *bool                `json:"structured_output,omitempty"`
	Limit            *wireLimit           `json:"limit,omitempty"`
}

type wireLimit struct {
	Context jsoncodec.Number `json:"context"`
	Input   jsoncodec.Number `json:"input"`
	Output  jsoncodec.Number `json:"output"`
}

type wireModalities struct {
	Input []string `json:"input"`
}
