package anthropic

import (
	"net/http"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/credpool"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/modeldiscover"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/anthropicmessages"
)

// Config configures the Anthropic Messages API backend connector (official SDK).
// BaseURL is the API origin only (e.g. https://api.anthropic.com), without a /v1 suffix;
// the SDK posts to /v1/messages relative to it.
type Config struct {
	BaseURL string
	APIKey  string
	// BackendPrefix overrides the backend/model-inventory prefix. Empty uses the bundled Anthropic ID.
	BackendPrefix string
	// APIKeys is the ordered credential list for this backend instance.
	// When non-empty, APIKey should match APIKeys[0] for SDK compatibility.
	APIKeys []string
	// Credentials is the structured credential list. When set, it takes precedence
	// over APIKey/APIKeys and preserves non-secret credential IDs for diagnostics.
	Credentials []credpool.Credential
	// HTTPClient is optional; when nil the SDK default is used.
	HTTPClient *http.Client
	// SDKMaxRetries optionally sets the official SDK MaxRetries (nil = SDK default).
	// Integration tests that assert a single upstream attempt on 429/401 should use a pointer to 0.
	SDKMaxRetries *int
	// QuotaSwitchThreshold is the Retry-After duration strictly above which a
	// 429 quota-cools a key and advances pre-output. Zero selects the
	// proxy-wide default; it is bound from
	// upstream_credentials.quota_switch_retry_after at registration.
	QuotaSwitchThreshold time.Duration
	// CompatibleModeAuth enables optional credentials for custom-anthropic-compatible.
	CompatibleModeAuth bool
	// ModelsEndpoint, when set, is the absolute inventory URL from the shared
	// endpoint descriptor join table. Empty uses BaseURL+"/v1/models".
	ModelsEndpoint string
	// CacheEnrollment is independent from keep-warm orchestration. The default
	// disabled value preserves existing foreground request behavior.
	CacheEnrollment CacheEnrollmentMode
	// CacheTTL is valid only for automatic enrollment and must be 5m or 1h.
	CacheTTL string
	// CacheMaxTargets and CacheMaxTotalBytes bound retained renewal targets
	// in the cache controller; non-positive selects controller defaults.
	CacheMaxTargets    int
	CacheMaxTotalBytes int
}

const (
	DefaultBaseURL = "https://api.anthropic.com"
	APIVersion     = "2023-06-01"
	// NativeMessagesEndpoint is the path a native-plan-certified Messages
	// backend dispatches to. Native planning matches it exactly.
	NativeMessagesEndpoint = "/v1/messages"
	// nativeMessagesProtocol names the certified Anthropic Messages protocol
	// family. It is distinct from other families so a plan for one never
	// resolves a backend certified only for another.
	nativeMessagesProtocol = "anthropic"
)

// New returns a runtime backend that invokes the Anthropic Messages API using anthropic-sdk-go.
func New(cfg Config) execbackend.Backend {
	if err := ValidateCacheConfig(cfg.CacheEnrollment, cfg.CacheTTL); err != nil {
		return invalidConfigBackend(err)
	}
	id := strings.TrimSpace(cfg.BackendPrefix)
	if id == "" {
		id = ID
	}
	be := anthropicmessages.NewBackend(anthropicmessages.Config{
		BackendID:            id,
		BaseURL:              cfg.BaseURL,
		APIKey:               cfg.APIKey,
		APIKeys:              cfg.APIKeys,
		Credentials:          cfg.Credentials,
		HTTPClient:           cfg.HTTPClient,
		SDKMaxRetries:        cfg.SDKMaxRetries,
		QuotaSwitchThreshold: cfg.QuotaSwitchThreshold,
		ProviderCounter:      NewTokenCounter(cfg), CompatibleModeAuth: cfg.CompatibleModeAuth,
		// Native Anthropic accepts the request-level `output_config.effort`.
		// Compatible upstreams are not guaranteed to, so they keep the field
		// off and let capability negotiation strip the canonical effort.
		ForwardEffort:       !cfg.CompatibleModeAuth,
		ForwardOutputFormat: !cfg.CompatibleModeAuth,
		// Native Messages has no API-level response store.
		SupportsResponsesStoreOptOut:          !cfg.CompatibleModeAuth,
		CacheEnrollment:                       string(cfg.CacheEnrollment),
		CacheTTL:                              cfg.CacheTTL,
		CacheMaxTargets:                       cfg.CacheMaxTargets,
		CacheMaxTotalBytes:                    cfg.CacheMaxTotalBytes,
		SupportsClientAutomaticCacheControl:   supportsClientAutomaticCacheControl(cfg),
		SupportsClientOrderedCacheBreakpoints: supportsClientOrderedCacheBreakpoints(cfg),
		ModelInventory: modeldiscover.AnthropicModelsProvider{
			BaseURL:              cfg.BaseURL,
			ModelsEndpoint:       cfg.ModelsEndpoint,
			APIKey:               cfg.APIKey,
			APIKeys:              cfg.APIKeys,
			Credentials:          credentialSecrets(cfg.Credentials),
			QuotaSwitchThreshold: cfg.QuotaSwitchThreshold,
			HTTPClient:           cfg.HTTPClient,
			CanonicalPrefix:      id,
			CompatibleModeAuth:   cfg.CompatibleModeAuth,
		},
	})
	// Native planning resolves admission facts locally and then releases them
	// behind a frozen credential binding, so only a stock-origin instance may
	// declare the family. A compatible-auth or custom-origin instance speaks
	// the Messages protocol but is not certified for that binding.
	if supportsNativePlanning(cfg) {
		be.NativePlanProtocol = nativeMessagesProtocol
		be.NativePlanEndpoint = NativeMessagesEndpoint
		be.NativePlanOrigin = DefaultBaseURL
	}
	return be
}

// supportsNativePlanning is an explicit stock-origin fact, independent of
// cache behavior: a native Messages backend is certified only when it targets
// the provider's own origin through the official SDK path.
func supportsNativePlanning(cfg Config) bool {
	return !cfg.CompatibleModeAuth && isStockAnthropicOrigin(cfg.BaseURL)
}

// supportsClientAutomaticCacheControl is an explicit stock-origin fact. A
// custom base URL or compatible-auth instance is not certified to accept the
// client's top-level directive, even when it speaks the Messages protocol.
func supportsClientAutomaticCacheControl(cfg Config) bool {
	return !cfg.CompatibleModeAuth && isStockAnthropicOrigin(cfg.BaseURL)
}

func isStockAnthropicOrigin(baseURL string) bool {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return base == "" || base == DefaultBaseURL
}

// supportsClientOrderedCacheBreakpoints is a separate stock-origin fact.
// Automatic top-level support, including another backend's mapping, never
// implies ordered block preservation.
func supportsClientOrderedCacheBreakpoints(cfg Config) bool {
	return supportsClientAutomaticCacheControl(cfg)
}

// credentialSecrets projects structured credentials onto ordered secret
// values for the remote inventory provider, which resolves its own ordered
// selection from plain secrets.
func credentialSecrets(credentials []credpool.Credential) []string {
	if len(credentials) == 0 {
		return nil
	}
	out := make([]string, 0, len(credentials))
	for _, cred := range credentials {
		out = append(out, cred.Secret)
	}
	return out
}
