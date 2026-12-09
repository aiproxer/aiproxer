package openailegacy

import (
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/packages/param"
)

var errUnsupportedRefusalHistory = aipapi.RecoverablePreOutputError(&aipapi.RejectError{
	Missing: []aipapi.Capability{aipapi.CapabilityAssistantRefusal},
	Reason:  "openailegacy: assistant refusal content must be one refusal part or an array of text parts",
})

func applyAssistantRefusal(
	out *openai.ChatCompletionAssistantMessageParam,
	text []string,
	refusal, contentRefusal *aipapi.Part,
) error {
	type contentPart = openai.ChatCompletionAssistantMessageParamContentArrayOfContentPartUnion
	if refusal != nil {
		out.Refusal = param.NewOpt(refusal.Text)
		switch refusal.ChatRefusalContent {
		case aipapi.ChatRefusalContentOmitted:
			out.Content = openai.ChatCompletionAssistantMessageParamContentUnion{}
		case aipapi.ChatRefusalContentNull:
			out.Content = openai.ChatCompletionAssistantMessageParamContentUnion{OfString: param.Null[string]()}
		case aipapi.ChatRefusalContentArray:
			parts := make([]contentPart, 0, len(text))
			for _, value := range text {
				parts = append(parts, contentPart{OfText: &openai.ChatCompletionContentPartTextParam{Text: value}})
			}
			out.Content = openai.ChatCompletionAssistantMessageParamContentUnion{OfArrayOfContentParts: parts}
		}
	}
	if contentRefusal != nil {
		if len(text) != 0 {
			return errUnsupportedRefusalHistory
		}
		out.Content = openai.ChatCompletionAssistantMessageParamContentUnion{
			OfArrayOfContentParts: []contentPart{{
				OfRefusal: &openai.ChatCompletionContentPartRefusalParam{Refusal: contentRefusal.Text},
			}},
		}
	}
	return nil
}
