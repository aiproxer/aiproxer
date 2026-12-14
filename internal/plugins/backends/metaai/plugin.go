// Package metaai implements the Meta AI (Meta Model API) backend.
//
// Meta Model API is an OpenAI-compatible HTTP API at
// https://api.meta.ai/v1 authenticated with a bearer API key. The same
// models serve the Responses API (POST /v1/responses), Chat Completions
// and the Anthropic Messages API; this backend uses the Responses flavor,
// which Meta recommends for agentic and coding workloads because it
// carries reasoning across turns. Model enumeration uses GET /v1/models.
package metaai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/jsonpresence"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/credpool"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/modeldiscover"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicompat"
	"github.com/aiproxer/aiproxer/internal/plugins/openrouterwire"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/openai/openai-go/v3/option"
)

const (
	ID             = "meta-ai"
	DefaultBaseURL = "https://api.meta.ai/v1"
)

// textModelPrefixes names the Meta Model API model families that serve
// text conversations over the Responses API. GET /v1/models also lists
// non-text models (Muse Image generation, Muse Voice Transcribe
// speech-to-text, and Segment Anything segmentation) that cannot answer
// a Responses call; advertising them would route chat traffic to models
// that reject it, so inventory keeps only the text families.
var textModelPrefixes = []string{"muse-wonder-", "muse-spark-", "muse-ember-"}

type Config struct {
	BaseURL       string
	APIKey        string
	APIKeys       []string
	Credentials   []credpool.Credential
	HTTPClient    *http.Client
	SDKMaxRetries *int
	// QuotaSwitchThreshold is the Retry-After duration strictly above which a
	// 429 quota-cools a key and advances pre-output. Zero selects the
	// proxy-wide default; it is bound from
	// upstream_credentials.quota_switch_retry_after at registration.
	QuotaSwitchThreshold time.Duration
}

// New returns the Meta AI backend: an OpenAI Responses-compatible backend
// rooted at prefix meta-ai with bearer-key credential pooling and
// GET /models enumeration filtered to the supported text models.
func New(cfg Config) execbackend.Backend {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = httpclient.Standard()
	}
	retries := cfg.SDKMaxRetries
	if retries == nil {
		zero := 0
		retries = &zero
	}
	be := openaicompat.NewBackend(openaicompat.BackendSpec{
		ID:                   ID,
		BaseURL:              baseURL,
		APIKey:               cfg.APIKey,
		APIKeys:              cfg.APIKeys,
		Credentials:          cfg.Credentials,
		HTTPClient:           client,
		SDKMaxRetries:        retries,
		QuotaSwitchThreshold: cfg.QuotaSwitchThreshold,
		// Meta supports prompt_cache_key grouping, text.format structured
		// output, and top_logprobs; the shared Responses engine drops the
		// extra-body carriers, so forward them here instead of silently
		// degrading stock-client requests.
		Quirks: openaicompat.CompatibleQuirks{ForwardPromptCacheKey: true},
		RequestOptions: func(call aipapi.Call) []option.RequestOption {
			var opts []option.RequestOption
			if raw, ok := call.Extensions[openrouterwire.ExtraBodyExtPrefix+"text"]; ok && len(raw) > 0 {
				var fields map[string]jsoncodec.RawMessage
				if err := jsoncodec.Unmarshal(raw, &fields); err == nil {
					if format, ok := fields["format"]; ok && jsonpresence.IsPresentNonNullJSON(format) {
						opts = append(opts, option.WithJSONSet("text.format", json.RawMessage(format)))
					}
				}
			}
			// The controls carrier may hold only the boolean presence marker
			// the Responses frontend records; the numeric count rides the
			// extra-body carrier. Forward the first carrier that parses as
			// an integer count, never the marker.
			for _, key := range []string{openrouterwire.ExtraBodyExtPrefix + "top_logprobs", openaicontrols.TopLogprobs} {
				raw, ok := call.Extensions[key]
				if !ok || len(raw) == 0 {
					continue
				}
				var count int64
				if err := jsoncodec.Unmarshal(raw, &count); err != nil {
					continue
				}
				opts = append(opts, option.WithJSONSet("top_logprobs", count))
				break
			}
			return opts
		},
		Flavor: openaicompat.FlavorResponses,
		ResolveFlavor: func(aipapi.Call) openaicompat.Flavor {
			return openaicompat.FlavorResponses
		},
		Inventory: textModelsProvider{next: modeldiscover.OpenAICompatibleModelsProvider{
			BaseURL:              baseURL,
			APIKey:               cfg.APIKey,
			APIKeys:              cfg.APIKeys,
			Credentials:          credentialSecrets(cfg.Credentials),
			HTTPClient:           client,
			CanonicalPrefix:      ID,
			QuotaSwitchThreshold: cfg.QuotaSwitchThreshold,
		}},
	})
	be.TransportCaps = openaicompat.CompatibleTransportCaps(openaicompat.FlavorResponses)
	return be
}

// textModelsProvider filters a remote model listing to the Meta text
// model families this backend can serve.
type textModelsProvider struct {
	next modelinventory.Provider
}

func (p textModelsProvider) LoadModels(ctx context.Context) (modelinventory.Snapshot, error) {
	snap, err := p.next.LoadModels(ctx)
	if err != nil {
		return modelinventory.Snapshot{}, err
	}
	filtered := make([]modelinventory.Model, 0, len(snap.Models))
	var filteredOut []string
	for _, m := range snap.Models {
		if isTextModel(m.NativeID) {
			filtered = append(filtered, m)
		} else {
			filteredOut = append(filteredOut, m.NativeID)
		}
	}
	if len(filtered) == 0 {
		return modelinventory.Snapshot{}, fmt.Errorf("%s: model discovery returned no supported text models", ID)
	}
	if len(filteredOut) > 0 {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("%s: filtered %d unsupported non-text model(s) from discovery: %s", ID, len(filteredOut), strings.Join(filteredOut, ", ")))
	}
	snap.Models = filtered
	return snap, nil
}

func credentialSecrets(creds []credpool.Credential) []string {
	if len(creds) == 0 {
		return nil
	}
	secrets := make([]string, 0, len(creds))
	for _, c := range creds {
		secrets = append(secrets, c.Secret)
	}
	return secrets
}

func isTextModel(id string) bool {
	for _, prefix := range textModelPrefixes {
		if strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return false
}
