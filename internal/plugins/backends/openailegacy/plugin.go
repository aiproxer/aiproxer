package openailegacy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/checkcfg"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/credpool"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/modeldiscover"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicaps"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaicred"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/openaiusage"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/streamjson"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/streampeek"
	"github.com/aiproxer/aiproxer/internal/plugins/features/codexclientcompat"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/chatreasoning"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/billing"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

// Config configures the legacy OpenAI Chat Completions backend connector (official SDK).
// BaseURL must include the API prefix (e.g. https://api.openai.com/v1).
type Config struct {
	BaseURL string
	APIKey  string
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
	DefaultVerbosity     aipapi.VerbosityLevel
	LogprobsModels       []string
	// FinancialProfile declares the operator-attested FS1 economic facts for
	// this backend instance. Nil keeps the legacy constructor behavior and
	// does not advertise prepared-send accounting. A non-nil profile publishes
	// PreparedSendAccountingVersionV1 and forces one physical HTTP request per
	// authorized send: SDK retries are zero and inference redirects are not
	// followed. That override is disclosed by the profile declaration.
	FinancialProfile *FinancialProfile
}

const DefaultBaseURL = openaicaps.OfficialBaseURL

// New returns a runtime backend that invokes the OpenAI Chat Completions API using openai-go.
func New(cfg Config) execbackend.Backend {
	if err := checkcfg.RequireNonEmpty(ID, "base_url", cfg.BaseURL); err != nil {
		return newConfigErrorBackend(err)
	}
	if err := normalizeDefaultVerbosity(&cfg.DefaultVerbosity); err != nil {
		return newConfigErrorBackend(err)
	}
	profile := cloneFinancialProfile(cfg.FinancialProfile)
	if err := profile.validate(); err != nil {
		return newConfigErrorBackend(fmt.Errorf("%s: financial profile: %w", ID, err))
	}
	pool, err := openaicred.NewPoolFromCredentials(cfg.APIKey, cfg.APIKeys, cfg.Credentials)
	if err != nil {
		return newConfigErrorBackend(fmt.Errorf("%s: credentials: %w", ID, err))
	}
	prefixes := []string{ID}
	official := openaicaps.IsOfficialEndpoint(cfg.BaseURL)
	logprobsModels := slices.Clone(cfg.LogprobsModels)
	nativeProtocol, nativeEndpoint, nativeOrigin := "", "", ""
	// The ordered Chat consumer accepts bare reasoning items in the
	// Chat text dialect natively and in the plaintext-bridgeable
	// foreign dialects after the shared bridge runs in ParamsForCall
	// (see orderedChatGroup), so declare those item dialects. The
	// declaration is the coarse half of admission: model gating and
	// per-call bridgeability stay with reasoning replay support
	// (ChatReplaySupportForCall), whose dialects must also match for a
	// lossless verdict — without them the reasoning-dialect obligation
	// still rejects or strips. Capsule dialects are never declared.
	itemDialects := []aipapi.DialectRequirement{{Kind: "item", Dialect: string(aipapi.ReasoningDialectOpenAIChatTextV1)}}
	for _, d := range chatreasoning.BridgeableDialects() {
		itemDialects = append(itemDialects, aipapi.DialectRequirement{Kind: "item", Dialect: string(d)})
	}
	dialectSupport := aipapi.DialectSupport{ItemDialects: itemDialects}
	if official {
		nativeProtocol, nativeEndpoint, nativeOrigin = "openai", "/v1/chat/completions", DefaultBaseURL
		dialectSupport.ExtensionTypes = []aipapi.ExtensionRequirement{{Namespace: "call", Type: openaicontrols.ResponsesStore}}
	}
	preparedSendVersion := uint32(0)
	if profile != nil {
		preparedSendVersion = execbackend.PreparedSendAccountingVersionV1
	}
	return execbackend.Backend{
		NativePlanEndpoint:            nativeEndpoint,
		NativePlanOrigin:              nativeOrigin,
		NativePlanProtocol:            nativeProtocol,
		Caps:                          chatCaps(openaicaps.HostedFull, official),
		DialectSupport:                dialectSupport,
		ReplaySupport:                 aipapi.ReasoningReplaySupport{},
		BackendPrefixes:               prefixes,
		PreparedSendAccountingVersion: preparedSendVersion,
		ModelInventory: modeldiscover.OpenAICompatibleModelsProvider{
			BaseURL:              cfg.BaseURL,
			APIKey:               cfg.APIKey,
			APIKeys:              cfg.APIKeys,
			Credentials:          credentialSecrets(cfg.Credentials),
			QuotaSwitchThreshold: cfg.QuotaSwitchThreshold,
			HTTPClient:           cfg.HTTPClient,
			CanonicalPrefix:      "openai",
		},
		EnforcesMaxOutputTokens:              true,
		IgnoresAuthorityMaxOutputTokensClamp: codexclientcompat.IgnoresClampViaCodexUnsupportedGenParams,
		ResolveCaps: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.BackendCaps {
			model := resolveModel(cand, call)
			caps := openaicaps.ForHostedModelCompatibleReplay(openaicaps.FlavorChat, model, prefixes)
			if official && openaicaps.IsGPT62(model) {
				caps = openaicaps.GPT62ChatCaps(caps)
			}
			return chatCaps(caps, official)
		},
		ResolveGenerationControlSupport: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) execbackend.GenerationControlSupport {
			model := resolveModel(cand, call)
			support := openaicaps.ChatGenerationControlSupport(model, call.Options)
			support.ChatToolStrictnessLoss = MessagesToolStrictnessLoss(call, model)
			if official {
				support.ChatLogprobs = openaicaps.SupportsChatLogprobs(model, call.Options.ReasoningEffort)
				if openaicaps.IsGPT62(model) {
					support.Rejection = openaicaps.GPT62LogprobsRejection(call)
				}
			} else {
				support.ChatLogprobs = slices.Contains(logprobsModels, model)
			}
			return support
		},
		ResolveReplaySupport: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.ReasoningReplaySupport {
			return openaicaps.ChatReplaySupportForCall(call, openaicaps.ResolveCompatibleReplaySupport(openaicaps.FlavorChat, resolveModel(cand, call), prefixes))
		},
		Open: func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			if ctx == nil {
				return nil, fmt.Errorf("%s: %w", ID, aipapi.ErrNilContext)
			}
			if call.Options.Verbosity == "" {
				call.Options.Verbosity = cfg.DefaultVerbosity
			}
			projected, fragments, err := ProjectCall(ctx, call)
			if err != nil {
				return nil, err
			}
			p, err := paramsForEndpoint(&projected, cand, official, profile)
			if err != nil {
				return nil, err
			}
			if profile != nil {
				p, err = paramsForFinancialProfile(p, profile)
				if err != nil {
					return nil, err
				}
				if err := validateFinancialPayloadShape(p, profile); err != nil {
					return nil, err
				}
			}
			streaming := call.Invocation.TransportMode != aipapi.TransportModeNonStreaming
			customTools := projectedCustomNames(call.Tools)
			var sendOptions []option.RequestOption
			sendParams := p
			var digest string
			if profile != nil {
				skeleton, err := p.MarshalJSON()
				if err != nil {
					return nil, fmt.Errorf("%w: %w", billing.ErrPreparedSendRefused, err)
				}
				if streaming {
					// The SDK adds this last via WithJSONSet. Chat params have no stream field.
					skeleton = append(skeleton[:len(skeleton)-1], `,"stream":true}`...)
				}
				body, sum, err := streamjson.PrepareDigested(ctx, skeleton, fragments)
				if err != nil {
					return nil, err
				}
				defer body.Close()
				digest = fmt.Sprintf("%x", sum)
				sendParams = openai.ChatCompletionNewParams{}
				sendOptions = []option.RequestOption{
					option.WithRequestBody("application/json", []byte(`{}`)),
					option.WithMiddleware(body.Send),
				}
			} else {
				sendOptions = []option.RequestOption{option.WithMiddleware(fragments.Middleware)}
			}
			attempt := func(ctx context.Context, cred credpool.Credential) (openaicred.PreparedSendAttempt, error) {
				var receipt billing.PreparedSendReceipt
				if profile != nil {
					facts, factsErr := financialPreparedSendFacts(p, profile, cred, digest)
					if factsErr != nil {
						return openaicred.PreparedSendAttempt{}, fmt.Errorf("%w: %w", billing.ErrPreparedSendRefused, factsErr)
					}
					var sendErr error
					receipt, sendErr = billing.BeforePreparedSend(ctx, facts)
					if sendErr != nil {
						// Owner errors are returned with their identity intact. A
						// pre-authorization context end is recognized by that exact
						// identity, so a timeout before authorization stays
						// failover-eligible, while a financial refusal stays terminal.
						// Only an error without the refusal identity is wrapped here.
						if errors.Is(sendErr, billing.ErrPreparedSendRefused) {
							return openaicred.PreparedSendAttempt{}, sendErr
						}
						return openaicred.PreparedSendAttempt{}, fmt.Errorf("%w: %w", billing.ErrPreparedSendRefused, sendErr)
					}
					// A profile-configured adapter is FS1: absence of the
					// prepared-send owner is not the legacy no-op. Refuse before
					// client construction or any inference, retry or rotation.
					if receipt.Token == "" {
						return openaicred.PreparedSendAttempt{}, fmt.Errorf("%w: no prepared-send owner is attached for the configured financial profile", billing.ErrPreparedSendRefused)
					}
				}
				maxRetries := cfg.SDKMaxRetries
				httpClient := cfg.HTTPClient
				if receipt.Token != "" {
					// FS1 override, disclosed by the profile declaration: one
					// authorized send cannot become a hidden SDK or redirect replay.
					maxRetries = openaicred.ZeroSDKMaxRetries()
					httpClient = noRedirectHTTPClient(cfg.HTTPClient)
				}
				if streaming {
					// A stream that keeps delivering events must not be killed
					// by the whole-body Client.Timeout; the view shares the
					// exact transport and leaves non-streaming calls bounded.
					httpClient = httpclient.StreamingClient(httpClient)
				}
				cli := openaicred.NewClient(cfg.BaseURL, cred.Secret, httpClient, maxRetries)
				if !streaming {
					observePreparedInput(ctx, p, fragments)
					comp, nerr := cli.Chat.Completions.New(ctx, sendParams, sendOptions...)
					if nerr != nil {
						return openaicred.PreparedSendAttempt{Receipt: receipt}, nerr
					}
					events, mapErr := restoreCustomCompletions(completionEvents(*comp, p.Logprobs.Value), customTools)
					if mapErr != nil {
						return openaicred.PreparedSendAttempt{Receipt: receipt}, mapErr
					}
					return openaicred.PreparedSendAttempt{
						Stream:  openaiusage.NewProviderEvidenceStream(events, "openai.chat.v2"),
						Receipt: receipt,
					}, nil
				}
				observePreparedInput(ctx, p, fragments)
				// executeChatStream adds the SDK service's trailing stream
				// JSONSet on a copy of sendOptions unless the prepared-send
				// path already spliced it into the digested body, so this
				// attempt never mutates the options shared across credential
				// rotations.
				es := executeChatStream(ctx, cli, sendParams, call.MaxPendingWireEvents, customTools, p.Logprobs.Value, profile == nil, sendOptions)
				stream, serr := streampeek.PeekFirst(ctx, es)
				if serr != nil {
					return openaicred.PreparedSendAttempt{Receipt: receipt}, serr
				}
				return openaicred.PreparedSendAttempt{Stream: stream, Receipt: receipt}, nil
			}
			if profile == nil {
				return openaicred.ExecuteWithCredentialPool(ctx, ID, pool, cfg.QuotaSwitchThreshold, func(ctx context.Context, cred credpool.Credential) (aipapi.ManagedEventStream, error) {
					result, attemptErr := attempt(ctx, cred)
					return result.Stream, attemptErr
				})
			}
			return openaicred.ExecuteWithPreparedSendPool(ctx, ID, pool, cfg.QuotaSwitchThreshold, financialPreparedSendPolicy(profile), attempt)
		},
	}
}

func normalizeDefaultVerbosity(value *aipapi.VerbosityLevel) error {
	parsed, err := aipapi.ParseVerbosityLevel(string(*value))
	if err != nil {
		return fmt.Errorf("%s: default_verbosity: %w", ID, err)
	}
	*value = parsed
	return nil
}

func assistantRefusalCaps(base aipapi.BackendCaps) aipapi.BackendCaps {
	caps := maps.Clone(base)
	caps[aipapi.CapabilityAssistantRefusal] = struct{}{}
	return caps
}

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

func newConfigErrorBackend(err error) execbackend.Backend {
	return execbackend.Backend{
		Caps:            openaicaps.HostedFull,
		BackendPrefixes: []string{ID},
		ModelInventory:  modelinventory.ErrorProvider{Err: err},
		ResolveCaps: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.BackendCaps {
			return openaicaps.ForHostedModel(resolveModel(cand, call))
		},
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return nil, err
		},
	}
}
