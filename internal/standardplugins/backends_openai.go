package standardplugins

import (
	"cmp"
	"fmt"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/identity"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openailegacy"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openairesponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkbilling "github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"gopkg.in/yaml.v3"
)

type openAIHostedYAML struct {
	openAIStyleYAML  `yaml:",inline"`
	DefaultVerbosity string `yaml:"default_verbosity"`
}

func backendOpenAIResponses(n yaml.Node, upstream *http.Client, keys UpstreamAPIKeys, idCfg identity.Config) (execbackend.Backend, error) {
	if err := config.RejectBackendStaticCredentials("openairesponses backend config", openAICredentialRoot, n); err != nil {
		return execbackend.Backend{}, err
	}
	var y openAIHostedYAML
	if err := config.DecodeYAMLNode(n, &y); err != nil {
		return execbackend.Backend{}, fmt.Errorf("openairesponses backend config: %w", err)
	}
	base := cmp.Or(strings.TrimSpace(y.BaseURL), openairesponses.DefaultBaseURL)
	ek := keys.OpenAI
	primaryKey := firstResolvedAPIKey(ek)
	verbosity, err := aipapi.ParseVerbosityLevel(y.DefaultVerbosity)
	if err != nil {
		return execbackend.Backend{}, fmt.Errorf("openairesponses backend config: default_verbosity: %w", err)
	}
	httpClient, err := resolveIdentityHTTP(upstream, idCfg, n, "openairesponses backend config")
	if err != nil {
		return execbackend.Backend{}, err
	}
	cfg := openairesponses.Config{
		BaseURL:              base,
		APIKey:               primaryKey,
		APIKeys:              ek,
		HTTPClient:           httpClient,
		SDKMaxRetries:        sdkMaxRetriesOrDefault(y.SDKMaxRetries),
		QuotaSwitchThreshold: keys.QuotaSwitchThreshold,
		DefaultVerbosity:     verbosity,
	}
	be := openairesponses.New(cfg)
	if be.NativePlanProtocol != "" {
		be.NativeCredentialRoot = openAICredentialRoot
	}
	return applyConfiguredModelInventory(be, y.Models)
}

func backendOpenAILegacy(n yaml.Node, upstream *http.Client, keys UpstreamAPIKeys, idCfg identity.Config) (execbackend.Backend, error) {
	// The credential-rejection guard runs first, exactly as before: an operator
	// row carrying a literal secret is refused before any identity work.
	if err := config.RejectBackendStaticCredentials("openailegacy backend config", openAICredentialRoot, n); err != nil {
		return execbackend.Backend{}, err
	}
	httpClient, err := resolveIdentityHTTP(upstream, idCfg, n, "openailegacy backend config")
	if err != nil {
		return execbackend.Backend{}, err
	}
	return buildOpenAILegacy(n, httpClient, keys, nil)
}

// backendOpenAILegacyWithProfile is the same essential factory carrying the
// typed prepared-send economic profile the composition admitted. The profile
// reaches this function only for the exact backend instance it names; nil keeps
// the legacy constructor and declares no prepared-send accounting.
func backendOpenAILegacyWithProfile(n yaml.Node, upstream *http.Client, keys UpstreamAPIKeys, idCfg identity.Config, preparedSend *sdkbilling.PreparedSendProfile) (execbackend.Backend, error) {
	if err := config.RejectBackendStaticCredentials("openailegacy backend config", openAICredentialRoot, n); err != nil {
		return execbackend.Backend{}, err
	}
	httpClient, err := resolveIdentityHTTP(upstream, idCfg, n, "openailegacy backend config")
	if err != nil {
		return execbackend.Backend{}, err
	}
	return buildOpenAILegacy(n, httpClient, keys, preparedSend)
}

// buildOpenAILegacy is the shared hosted construction: the guards already ran,
// so it only decodes the operator row, applies the optional typed attachment,
// and returns the adapter.
func buildOpenAILegacy(n yaml.Node, httpClient *http.Client, keys UpstreamAPIKeys, preparedSend *sdkbilling.PreparedSendProfile) (execbackend.Backend, error) {
	var y struct {
		openAIHostedYAML `yaml:",inline"`
		LogprobsModels   []string `yaml:"logprobs_models"`
	}
	if err := config.DecodeYAMLNode(n, &y); err != nil {
		return execbackend.Backend{}, fmt.Errorf("openailegacy backend config: %w", err)
	}
	base := cmp.Or(strings.TrimSpace(y.BaseURL), openailegacy.DefaultBaseURL)
	ek := keys.OpenAI
	primaryKey := firstResolvedAPIKey(ek)
	verbosity, err := aipapi.ParseVerbosityLevel(y.DefaultVerbosity)
	if err != nil {
		return execbackend.Backend{}, fmt.Errorf("openailegacy backend config: default_verbosity: %w", err)
	}
	cfg := openailegacy.Config{
		BaseURL:              base,
		APIKey:               primaryKey,
		APIKeys:              ek,
		HTTPClient:           httpClient,
		SDKMaxRetries:        sdkMaxRetriesOrDefault(y.SDKMaxRetries),
		QuotaSwitchThreshold: keys.QuotaSwitchThreshold,
		DefaultVerbosity:     verbosity,
		LogprobsModels:       y.LogprobsModels,
		// The typed economic-profile attachment reaches this factory only for
		// the exact instance it names (see pluginreg.ForInstance). This factory
		// is the single place where the neutral facts become provider
		// configuration: an unattached row keeps the legacy constructor and
		// declares no prepared-send accounting.
		FinancialProfile: financialProfileFromAttachment(preparedSend),
	}
	be := openailegacy.New(cfg)
	if be.NativePlanProtocol != "" {
		be.NativeCredentialRoot = openAICredentialRoot
	}
	return applyConfiguredModelInventory(be, y.Models)
}

// financialProfileFromAttachment translates the public prepared-send economic
// profile into the adapter's own frozen profile. It copies facts only: no price,
// credential or request content, and no inference from the backend family name.
// An absent attachment returns nil, which keeps the legacy constructor exactly
// as it was. The value was validated at the public construction boundary, so a
// malformed attachment never reaches here.
func financialProfileFromAttachment(attachment *sdkbilling.PreparedSendProfile) *openailegacy.FinancialProfile {
	if attachment == nil {
		return nil
	}
	return &openailegacy.FinancialProfile{
		ID:                        attachment.EconomicProfileID,
		InputCeilingSource:        attachment.InputCeilingSource,
		InputCeilingTokens:        attachment.InputCeilingTokens,
		CatalogOutputTokens:       attachment.CatalogOutputTokens,
		AllowClientOutputFallback: attachment.AllowClientOutputFallback,
		OutputIncludesReasoning:   attachment.OutputIncludesReasoning,
		OutputCapEnforced:         attachment.OutputCapEnforced,
		Model:                     attachment.Model,
	}
}
