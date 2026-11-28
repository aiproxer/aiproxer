package openailegacy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/plugins/backends/credpool"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicred"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/economics"
	"github.com/openai/openai-go/v3"
)

// FinancialProfileOpenAIChatTextFS1 is the one economic profile this adapter
// supports for funded prepared sends: one Chat Completions completion with
// text/function-tool input, no hosted paid tools or media, and an explicit
// provider-enforced output cap.
const FinancialProfileOpenAIChatTextFS1 = "openai.chat.text.fs1"

const (
	// FinancialInputCeilingProviderContext declares the operator-attested
	// provider context ceiling from the frozen financial material. It is
	// deliberately conservative, not a tokenizer estimate.
	FinancialInputCeilingProviderContext = "provider_context_ceiling"
	// FinancialInputCeilingExactUpperBound declares an exact provider-compatible
	// upper bound on the final payload.
	FinancialInputCeilingExactUpperBound = "exact_upper_bound"
)

// FinancialProfile declares the operator-attested FS1 economic facts for one
// openailegacy backend instance. A nil profile keeps the legacy constructor
// behavior and does not advertise prepared-send accounting. The facts are not
// prices and contain no credentials.
type FinancialProfile struct {
	// ID names the frozen economic profile. Only
	// FinancialProfileOpenAIChatTextFS1 is supported.
	ID string
	// InputCeilingSource names the trusted input-bound source. It is disclosed
	// with the profile so an operator can see that a provider context ceiling
	// is conservative rather than an exact count.
	InputCeilingSource string
	// InputCeilingTokens is the trusted upper bound for the final input.
	InputCeilingTokens int64
	// CatalogOutputTokens is the frozen catalog output ceiling. Zero means the
	// profile explicitly permits the client fallback below.
	CatalogOutputTokens int64
	// AllowClientOutputFallback permits a transmitted client cap when the
	// catalog output ceiling is absent.
	AllowClientOutputFallback bool
	// OutputIncludesReasoning declares that the transmitted cap counts
	// reasoning tokens, so the adapter must serialize max_completion_tokens and
	// must not serialize the older max_tokens field.
	OutputIncludesReasoning bool
	// OutputCapEnforced declares that the adapter's transmitted cap field is
	// enforced by the provider.
	OutputCapEnforced bool
	// Model restricts this profile to the one NATIVE upstream model the frozen
	// material admitted: the wire id this adapter sends, not a route selector or
	// configured alias. Empty keeps the historical adapter behavior (any model);
	// a non-empty value is an exact identity, and the adapter refuses a final
	// request whose serialized model differs, before any authorization or
	// inference. It is deliberately not a model-name substring rule, and it does
	// not infer a wire id from a route name — alias mapping belongs to the
	// composition that published the attachment.
	Model string
}

func (p *FinancialProfile) validate() error {
	if p == nil {
		return nil
	}
	if strings.TrimSpace(p.ID) != FinancialProfileOpenAIChatTextFS1 {
		return fmt.Errorf("unsupported economic profile %q", p.ID)
	}
	switch p.InputCeilingSource {
	case FinancialInputCeilingProviderContext, FinancialInputCeilingExactUpperBound:
	default:
		return fmt.Errorf("unsupported input ceiling source %q", p.InputCeilingSource)
	}
	if p.InputCeilingTokens <= 0 {
		return fmt.Errorf("input ceiling must be positive")
	}
	if p.CatalogOutputTokens < 0 {
		return fmt.Errorf("catalog output ceiling must be non-negative")
	}
	if p.CatalogOutputTokens == 0 && !p.AllowClientOutputFallback {
		return fmt.Errorf("a zero catalog output ceiling requires the explicit client fallback")
	}
	if !p.OutputCapEnforced {
		return fmt.Errorf("the transmitted output cap must be enforced")
	}
	return nil
}

func cloneFinancialProfile(p *FinancialProfile) *FinancialProfile {
	if p == nil {
		return nil
	}
	cloned := *p
	return &cloned
}

// financialPreparedSendPolicy selects the FS1 credential-retry rules for the
// supported official profile. An explicit authentication rejection before
// generation is the only proven-unpaid rotation evidence.
func financialPreparedSendPolicy(profile *FinancialProfile) openaicred.PreparedSendPolicy {
	if profile == nil {
		return openaicred.PreparedSendPolicy{}
	}
	return openaicred.PreparedSendPolicy{
		ProvenUnpaidAuthInvalid: profile.ID == FinancialProfileOpenAIChatTextFS1,
	}
}

// financialPreparedSendFacts builds the final bounded facts from the exact
// serialized SDK parameters. It never includes a price, credential or
// canonical estimate.
func financialPreparedSendFacts(
	params openai.ChatCompletionNewParams,
	profile *FinancialProfile,
	cred credpool.Credential,
	streaming bool,
) (billing.PreparedSendInput, error) {
	var zero billing.PreparedSendInput
	if profile == nil {
		return zero, fmt.Errorf("%w: no financial profile", billing.ErrPreparedSendRefused)
	}
	if strings.TrimSpace(cred.ID) == "" {
		return zero, fmt.Errorf("%w: provider account reference is required", billing.ErrPreparedSendRefused)
	}
	digest, err := canonicalPreparedSendDigest(params, streaming)
	if err != nil {
		return zero, fmt.Errorf("%w: %w", billing.ErrPreparedSendRefused, err)
	}

	transmitted := economics.RouteOutputBound{}
	switch {
	case params.MaxCompletionTokens.Valid():
		transmitted = economics.RouteOutputBound{Tokens: params.MaxCompletionTokens.Value, Present: true}
	case params.MaxTokens.Valid():
		transmitted = economics.RouteOutputBound{Tokens: params.MaxTokens.Value, Present: true}
	}
	catalog := economics.RouteOutputBound{}
	if profile.CatalogOutputTokens > 0 {
		catalog = economics.RouteOutputBound{Tokens: profile.CatalogOutputTokens, Present: true}
	}
	if !catalog.Present && (!transmitted.Present || !profile.OutputCapEnforced) {
		return zero, fmt.Errorf("%w: the frozen profile cannot bound this output shape", billing.ErrPreparedSendRefused)
	}

	return billing.PreparedSendInput{
		Backend:              ID,
		Model:                string(params.Model),
		EconomicProfileID:    profile.ID,
		RequestDigest:        digest,
		InputCeiling:         economics.RouteOutputBound{Tokens: profile.InputCeilingTokens, Present: true},
		CatalogOutputCeiling: catalog,
		TransmittedOutputCap: transmitted,
		OutputCapEnforced:    transmitted.Present && profile.OutputCapEnforced,
		Multiplicity:         1,
		ProviderAccountRef:   strings.TrimSpace(cred.ID),
	}, nil
}

// canonicalPreparedSendDigest hashes version 1 canonical final inference
// parameters with sorted object keys. Auth headers, credentials and transport
// trace identifiers are not part of the SDK parameter tree.
func canonicalPreparedSendDigest(params openai.ChatCompletionNewParams, streaming bool) (string, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return "", fmt.Errorf("marshal final chat parameters: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return "", fmt.Errorf("decode final chat parameters: %w", err)
	}
	canonical, err := json.Marshal(map[string]any{
		"version":   1,
		"streaming": streaming,
		"params":    decoded,
	})
	if err != nil {
		return "", fmt.Errorf("canonicalize final chat parameters: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// validateFinancialPayloadShape refuses an unsupported final shape before any
// authorization or provider I/O. Unknown generation semantics are not
// silently rewritten into the supported profile.
func validateFinancialPayloadShape(params openai.ChatCompletionNewParams, profile *FinancialProfile) error {
	if profile == nil {
		return nil
	}
	// An attached profile names the exact NATIVE upstream model the frozen
	// material covers. params.Model is the final serialized wire id — the value
	// actually sent to the provider — so this compares the two native ids and
	// nothing else. It is not a route-selector comparison: an alias is a
	// separate identity, and mapping it to a wire id belongs to the composition
	// that published the attachment. A different final model is refused here,
	// before any authorization or provider I/O, rather than silently authorized
	// under a profile that does not describe it.
	if covered := strings.TrimSpace(profile.Model); covered != "" && strings.TrimSpace(string(params.Model)) != covered {
		return fmt.Errorf("%w: economic profile %q covers native model %q, not %q",
			billing.ErrPreparedSendRefused, profile.ID, covered, params.Model)
	}
	if params.N.Valid() && params.N.Value != 1 {
		return fmt.Errorf("%w: the supported profile requires exactly one completion", billing.ErrPreparedSendRefused)
	}
	if params.MaxTokens.Valid() && params.MaxCompletionTokens.Valid() {
		return fmt.Errorf("%w: both output cap fields are present", billing.ErrPreparedSendRefused)
	}
	if profile.OutputIncludesReasoning {
		if params.MaxTokens.Valid() {
			return fmt.Errorf("%w: a reasoning-inclusive profile cannot serialize max_tokens", billing.ErrPreparedSendRefused)
		}
	} else {
		if params.MaxCompletionTokens.Valid() {
			return fmt.Errorf("%w: a non-reasoning profile cannot serialize max_completion_tokens", billing.ErrPreparedSendRefused)
		}
		if strings.TrimSpace(string(params.ReasoningEffort)) != "" {
			return fmt.Errorf("%w: reasoning effort is unsupported without a reasoning-inclusive cap", billing.ErrPreparedSendRefused)
		}
	}
	for _, message := range params.Messages {
		if assistant := message.OfAssistant; assistant != nil && assistant.Audio.ID != "" {
			return fmt.Errorf("%w: assistant audio output is unsupported", billing.ErrPreparedSendRefused)
		}
		content := message.GetContent().AsAny()
		parts, ok := content.(*[]openai.ChatCompletionContentPartUnionParam)
		if !ok || parts == nil {
			continue
		}
		for _, part := range *parts {
			if part.GetImageURL() != nil || part.GetInputAudio() != nil || part.GetFile() != nil {
				// This check runs in validateFinancialPayloadShape, which
				// plugin.go calls before NewClient and before either inference
				// POST, and returning here ends the attempt: no provider send can
				// happen for it. That is the whole contract of the sentinel, so
				// the FS1 no-dispatch attestation may count this attempt as zero.
				return billing.ErrPreparedSendNotDispatched
			}
		}
	}
	for _, tool := range params.Tools {
		if tool.GetFunction() == nil {
			return fmt.Errorf("%w: only function tools are supported", billing.ErrPreparedSendRefused)
		}
	}
	return nil
}

// noRedirectHTTPClient returns a client that surfaces a 3xx response instead of
// replaying the inference POST at the redirect target.
func noRedirectHTTPClient(base *http.Client) *http.Client {
	if base == nil {
		base = http.DefaultClient
	}
	cloned := *base
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cloned
}
