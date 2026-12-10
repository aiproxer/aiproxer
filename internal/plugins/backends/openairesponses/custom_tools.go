package openairesponses

import (
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
)

func customToolParam(t aipapi.ToolDef) responses.ToolUnionParam {
	custom := &responses.CustomToolParam{Name: t.Name}
	if t.Description != "" {
		custom.Description = param.NewOpt(t.Description)
	}
	switch t.Custom.Type {
	case "text":
		format := shared.NewCustomToolInputFormatTextParam()
		custom.Format.OfText = &format
	case "grammar":
		custom.Format = shared.CustomToolInputFormatParamOfGrammar(t.Custom.Definition, t.Custom.Syntax)
	}
	return responses.ToolUnionParam{OfCustom: custom}
}

func customToolResultParam(p aipapi.Part) responses.ResponseInputItemUnionParam {
	result := &responses.ResponseCustomToolCallOutputParam{CallID: p.ToolCallID}
	if p.ProviderToolItemID != "" {
		result.ID = param.NewOpt(p.ProviderToolItemID)
	}
	var output *string
	if err := jsoncodec.Unmarshal(p.Content, &output); err == nil && output != nil {
		result.Output.OfString = param.NewOpt(*output)
	} else {
		result.Output = param.Override[responses.ResponseCustomToolCallOutputOutputUnionParam](p.Content)
	}
	return responses.ResponseInputItemUnionParam{OfCustomToolCallOutput: result}
}
