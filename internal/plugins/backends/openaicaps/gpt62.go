package openaicaps

import (
	"fmt"
	"slices"
	"strings"

	"github.com/aiproxer/aiproxer/internal/plugins/openrouterwire"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const OfficialBaseURL = "https://api.openai.com/v1"

func IsOfficialEndpoint(baseURL string) bool {
	return strings.TrimSuffix(strings.TrimSpace(baseURL), "/") == OfficialBaseURL
}

func IsGPT62(model string) bool {
	return model == "gpt-6.2-astra" || model == "gpt-6.2-sol"
}

func GPT62ChatCaps(caps aipapi.BackendCaps) aipapi.BackendCaps {
	out := aipapi.NewBackendCaps()
	for c := range caps {
		if c != aipapi.CapabilityTools && c != aipapi.CapabilityParallelToolCalls {
			out[c] = struct{}{}
		}
	}
	return out
}

func GPT62UnsupportedEffort(effort string) bool {
	return effort == "none" || effort == "minimal"
}

type GPT62Controls struct {
	Effort      string
	ServiceTier string
}

func ResolveGPT62Controls(call aipapi.Call, flavor string) (GPT62Controls, error) {
	if field := unsupportedGPT62Field(call, flavor); field != "" {
		return GPT62Controls{}, rejectGPT62(field)
	}

	controls := GPT62Controls{Effort: strings.TrimSpace(call.Options.ReasoningEffort)}
	effortField := "reasoning_effort"
	if flavor == FlavorResponses {
		effortField = "reasoning.effort"
		if raw := call.Extensions[openrouterwire.ExtReasoning]; controls.Effort == "" && len(raw) != 0 {
			var reasoning struct{ Effort string }
			if jsoncodec.Unmarshal(raw, &reasoning) != nil {
				return GPT62Controls{}, rejectGPT62("reasoning")
			}
			controls.Effort = strings.TrimSpace(reasoning.Effort)
		}
	}
	if GPT62UnsupportedEffort(controls.Effort) {
		return GPT62Controls{}, rejectGPT62(effortField)
	}
	if raw := call.Extensions[openrouterwire.ExtServiceTier]; len(raw) != 0 {
		if jsoncodec.Unmarshal(raw, &controls.ServiceTier) != nil || controls.ServiceTier == "flex" {
			return GPT62Controls{}, rejectGPT62("service_tier")
		}
	}
	return controls, nil
}

func unsupportedGPT62Field(call aipapi.Call, flavor string) string {
	switch {
	case call.Options.Temperature != nil:
		return "temperature"
	case call.Options.TopP != nil:
		return "top_p"
	}
	if field := gpt62UnsupportedLogprobsField(call); field != "" {
		return field
	}
	if flavor == FlavorChat {
		if field := unsupportedGPT62ChatField(call); field != "" {
			return field
		}
	}
	if raw := call.Extensions[openrouterwire.ExtInclude]; len(raw) != 0 {
		var include []string
		if jsoncodec.Unmarshal(raw, &include) != nil {
			return "include"
		}
		if slices.Contains(include, "message.output_text.logprobs") {
			return "include: message.output_text.logprobs"
		}
	}
	return ""
}

func GPT62LogprobsRejection(call aipapi.Call) error {
	if field := gpt62UnsupportedLogprobsField(call); field != "" {
		return rejectGPT62(field)
	}
	return nil
}

func gpt62UnsupportedLogprobsField(call aipapi.Call) string {
	switch {
	case len(call.Extensions[openaicontrols.TopLogprobs]) != 0,
		len(call.Extensions[openrouterwire.ExtraBodyExtPrefix+"top_logprobs"]) != 0:
		return "top_logprobs"
	case len(call.Extensions[openaicontrols.Logprobs]) != 0:
		return "logprobs"
	default:
		return ""
	}
}

func unsupportedGPT62ChatField(call aipapi.Call) string {
	if slices.Contains(aipapi.RequiredCapabilities(call), aipapi.CapabilityTools) {
		return "tools (use Responses)"
	}
	if call.Options.ParallelToolCalls != nil {
		return "parallel_tool_calls (use Responses)"
	}
	return ""
}

func rejectGPT62(field string) error {
	return aipapi.RecoverablePreOutputError(&aipapi.RejectError{
		Reason: fmt.Sprintf("official OpenAI GPT-6.2 does not support the requested %s", field),
	})
}
