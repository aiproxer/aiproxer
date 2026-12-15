package standardplugins

import (
	"cmp"
	"fmt"
	"net/http"
	"strings"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/identity"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/metaai"
	"gopkg.in/yaml.v3"
)

// metaAIYAML is the secret-free config-file schema for the backend.
// Credentials are supplied exclusively via the META_AI_API_KEY host
// environment root (numbered META_AI_API_KEY_<n> slots included); any
// literal credential field is rejected by the central static-credential
// guard before decode.
type metaAIYAML struct {
	BaseURL       string             `yaml:"base_url"`
	Models        modelInventoryYAML `yaml:"models"`
	SDKMaxRetries *int               `yaml:"sdk_max_retries"`
}

// backendMetaAI constructs the Meta AI backend. Credentials are accepted
// only from the resolved UpstreamAPIKeys (META_AI_API_KEY roots); any API
// key material in YAML is a hard error.
func backendMetaAI(n yaml.Node, upstream *http.Client, keys UpstreamAPIKeys, idCfg identity.Config) (execbackend.Backend, error) {
	if err := config.RejectBackendStaticCredentials(metaai.ID+" backend config", metaAICredentialRoot, n); err != nil {
		return execbackend.Backend{}, err
	}
	var y metaAIYAML
	if err := config.DecodeYAMLNode(n, &y); err != nil {
		return execbackend.Backend{}, fmt.Errorf("%s backend config: %w", metaai.ID, err)
	}
	base := cmp.Or(strings.TrimSpace(y.BaseURL), metaai.DefaultBaseURL)
	httpClient, err := resolveIdentityHTTP(upstream, idCfg, n, metaai.ID+" backend config")
	if err != nil {
		return execbackend.Backend{}, err
	}
	cfg := metaai.Config{
		BaseURL:              base,
		APIKey:               firstResolvedAPIKey(keys.MetaAI),
		APIKeys:              keys.MetaAI,
		HTTPClient:           httpClient,
		SDKMaxRetries:        sdkMaxRetriesOrDefault(y.SDKMaxRetries),
		QuotaSwitchThreshold: keys.QuotaSwitchThreshold,
	}
	return applyConfiguredModelInventory(metaai.New(cfg), y.Models)
}
