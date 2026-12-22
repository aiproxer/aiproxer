// Package anthropicmessages provides shared Anthropic Messages protocol execution.
package anthropicmessages

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"

	"github.com/aiproxer/aiproxer/internal/capabilityfacts"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	"github.com/aiproxer/aiproxer/internal/infra/httpclient"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/checkcfg"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/credpool"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/protocols/streamjson"
	"github.com/aiproxer/aiproxer/internal/plugins/backends/streampeek"
	"github.com/aiproxer/aiproxer/internal/plugins/features/codexclientcompat"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/modelinventory"
)

type Config struct {
	BackendID     string
	BaseURL       string
	APIKey        string
	APIKeys       []string
	Credentials   []credpool.Credential
	HTTPClient    *http.Client
	SDKMaxRetries *int
	// QuotaSwitchThreshold is the Retry-After duration strictly above which a
	// 429 quota-cools a key and advances pre-output. Zero selects the
	// proxy-wide default (credpool.DefaultQuotaSwitchThreshold); it is bound
	// from upstream_credentials.quota_switch_retry_after at registration.
	QuotaSwitchThreshold time.Duration
	ModelInventory       modelinventory.Provider
	ProviderCounter      accountingapp.ProviderCounter
	// UseCompatibleSystemPlacement lets the compatible endpoint apply its
	// own inline system placement rules.
	UseCompatibleSystemPlacement bool
	NormalizeModel               func(string) string
	ThinkingFromEffort           bool
	// ForwardEffort maps canonical ReasoningEffort onto the request-level
	// `output_config.effort`. Native Anthropic leaves it true; compatible
	// upstreams leave it false because they are not guaranteed to accept the
	// field. When false the canonical effort is stripped by negotiation.
	ForwardEffort       bool
	ForwardOutputFormat bool
	OmitToolChoice      bool
	// CompatibleModeAuth enables optional credentials for built-in compatible
	// modes: empty resolved keys omit x-api-key. Native Anthropic must leave false.
	CompatibleModeAuth           bool
	SupportsResponsesStoreOptOut bool
	CacheEnrollment              string
	CacheTTL                     string
	// CacheMaxTargets and CacheMaxTotalBytes bound retained renewal
	// targets in the cache controller; non-positive selects controller defaults.
	CacheMaxTargets    int
	CacheMaxTotalBytes int
	// SupportsClientAutomaticCacheControl is an explicit adapter fact: only a
	// verified native Anthropic origin may accept a client top-level directive.
	SupportsClientAutomaticCacheControl bool
	// SupportsClientOrderedCacheBreakpoints is a separate explicit fact: only
	// the verified native Anthropic origin preserves ordered block markers.
	SupportsClientOrderedCacheBreakpoints bool
	// CacheObservation, when non-nil, issues a renewable target from committed
	// foreground cache evidence on successful terminals. It is supplied by the
	// owning plugin only for automatic enrollment; nil keeps emission off.
	CacheObservation CacheObservationHook
}

func NewBackend(cfg Config) execbackend.Backend {
	id := strings.TrimSpace(cfg.BackendID)
	if id == "" {
		id = "anthropic"
	}
	if err := checkcfg.RequireNonEmpty(id, "base_url", cfg.BaseURL); err != nil {
		return newConfigErrorBackend(id, err, cfg.NormalizeModel)
	}
	if err := validateCacheEnrollment(cfg.CacheEnrollment, cfg.CacheTTL); err != nil {
		return newConfigErrorBackend(id, err, cfg.NormalizeModel)
	}
	pool, noAuth, err := buildCompatibleOrRequiredPool(cfg)
	if err != nil {
		return newConfigErrorBackend(id, fmt.Errorf("%s: credentials: %w", id, err), cfg.NormalizeModel)
	}
	cacheRuntime, cacheErr := newCacheRuntime(cfg, pool, noAuth)
	if cacheErr != nil {
		return newConfigErrorBackend(id, fmt.Errorf("%s: cache runtime: %w", id, cacheErr), cfg.NormalizeModel)
	}
	backendCaps := defaultBackendCaps()
	if cfg.ThinkingFromEffort || cfg.ForwardEffort {
		backendCaps[aipapi.CapabilityReasoning] = struct{}{}
	}
	if cfg.SupportsClientAutomaticCacheControl {
		backendCaps[aipapi.CapabilityAutomaticCacheControl] = struct{}{}
	}
	if cfg.SupportsClientOrderedCacheBreakpoints {
		backendCaps[aipapi.CapabilityOrderedCacheBreakpoints] = struct{}{}
	}
	var dialectSupport aipapi.DialectSupport
	if cfg.SupportsResponsesStoreOptOut {
		dialectSupport.ExtensionTypes = append(dialectSupport.ExtensionTypes,
			aipapi.ExtensionRequirement{Namespace: "call", Type: openaicontrols.ResponsesStore})
	}
	if cfg.SupportsClientAutomaticCacheControl {
		dialectSupport.ExtensionTypes = append(dialectSupport.ExtensionTypes, aipapi.AutomaticCacheControlRequirement())
	}
	if cfg.SupportsClientOrderedCacheBreakpoints {
		dialectSupport.ExtensionTypes = append(dialectSupport.ExtensionTypes, aipapi.OrderedCacheBreakpointRequirement())
	}

	be := execbackend.Backend{
		Caps:           backendCaps,
		DialectSupport: dialectSupport,
		ReplaySupport:  ReplaySupport(),
		ResolveReplaySupport: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.ReasoningReplaySupport {
			return ModelReplaySupport(resolveNormalizedModel(cand, call, cfg.NormalizeModel), call)
		},
		ResolveGenerationControlSupport: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) execbackend.GenerationControlSupport {
			model := resolveNormalizedModel(cand, call, cfg.NormalizeModel)
			return generationControlSupport(cfg, model, call)
		},
		BackendPrefixes:                      []string{id},
		EnforcesMaxOutputTokens:              true,
		IgnoresAuthorityMaxOutputTokensClamp: codexclientcompat.IgnoresClampViaCodexUnsupportedGenParams,
		ProviderCounter:                      cfg.ProviderCounter,
		ModelInventory:                       cfg.ModelInventory,
		ResolveCaps: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.BackendCaps {
			caps := ModelCapabilities(resolveNormalizedModel(cand, call, cfg.NormalizeModel))
			if cfg.ThinkingFromEffort || cfg.ForwardEffort {
				caps[aipapi.CapabilityReasoning] = struct{}{}
			}
			if cfg.SupportsClientAutomaticCacheControl {
				caps[aipapi.CapabilityAutomaticCacheControl] = struct{}{}
			}
			if cfg.SupportsClientOrderedCacheBreakpoints {
				caps[aipapi.CapabilityOrderedCacheBreakpoints] = struct{}{}
			}
			return caps
		},
		Open: func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			if ctx == nil {
				return nil, fmt.Errorf("%s: %w", id, aipapi.ErrNilContext)
			}
			marks, err := resolveOrderedCacheMarks(&call, cfg.SupportsClientOrderedCacheBreakpoints)
			if err != nil {
				return nil, err
			}
			projected, fragments, err := streamjson.Project(ctx, call, streamjson.MessagesToolResult)
			if err != nil {
				return nil, err
			}
			p, err := paramsForCallWithCache(&projected, cand, cfg.UseCompatibleSystemPlacement, cfg.NormalizeModel, marks)
			if cfg.OmitToolChoice {
				p.ToolChoice = anthropic.ToolChoiceUnionParam{}
			}
			if err != nil {
				return nil, err
			}
			if fragments.Present() && marks.count == 0 {
				if err := fragments.TrimJoinedInstructionsForCall(ctx, projected); err != nil {
					return nil, err
				}
			}
			if err := prepareCacheControl(&p, cfg, call); err != nil {
				return nil, err
			}
			if cfg.ForwardEffort {
				if effort := strings.TrimSpace(call.Options.ReasoningEffort); effort != "" {
					p.OutputConfig.Effort = anthropic.OutputConfigEffort(effort)
				}
			}
			if raw := call.Extensions[capabilityfacts.AnthropicOutputFormat]; cfg.ForwardOutputFormat && len(raw) != 0 {
				p.OutputConfig.Format = param.Override[anthropic.JSONOutputFormatParam](raw)
			}
			cacheState := cacheRuntime.state(ctx, call, p, cand, id, fragments)
			sendOption := option.WithMiddleware(fragments.Middleware)
			if noAuth {
				cli := newSDKClientForSecret(cfg, "")
				observePreparedInput(ctx, p, fragments)
				stream := cli.Messages.NewStreaming(ctx, p, sendOption)
				es := newMessageStreamWithCache(stream, id, call.MaxPendingWireEvents, cacheState)
				ev, rerr := es.Recv(ctx)
				if rerr == nil {
					return streampeek.NewManagedPrependFirst(ev, es), nil
				}
				_ = es.Close()
				return nil, classifyInlineSystemReject(rerr, p, cfg.UseCompatibleSystemPlacement)
			}
			// Ordered quota-aware attempts before any output: the first usable
			// key stays preferred; only auth-invalid or a 429 with a
			// trustworthy Retry-After strictly above the configured threshold
			// advances to the next key. Short, missing or malformed hints are
			// a transient same-key throttle; 403/402 and other failures
			// return as-is without rotation.
			coord, cerr := credpool.NewCoordinator(pool, cfg.QuotaSwitchThreshold, nil)
			if cerr != nil {
				return nil, fmt.Errorf("%s: %w", id, cerr)
			}
			stream, runErr := credpool.Do(ctx, coord, func(err error) (credpool.FailureClass, string) {
				kind, hint := classifyAnthropicAPIError(err)
				switch kind {
				case apiFailureAuthInvalid:
					return credpool.FailureAuthInvalid, ""
				case apiFailureRateLimited:
					return credpool.FailureRateLimited, hint
				case apiFailureRetryable:
					return credpool.FailureRetryable, ""
				default:
					return credpool.FailureNeutral, ""
				}
			}, func(ctx context.Context, cred credpool.Credential) (aipapi.ManagedEventStream, error) {
				if cacheState != nil {
					cacheState.lineage.BackendInstanceID = id
					cacheState.credentialID = cred.ID
					if m := strings.TrimSpace(cand.Primary.Model); m != "" {
						cacheState.lineage.CanonicalModelID = m
					}
				}
				cli := newSDKClientForSecret(cfg, cred.Secret)
				inferThinking := cfg.ThinkingFromEffort && call.Options.Thinking == nil
				requestOpts := thinkingRequestOptions(call.Options.ReasoningEffort, inferThinking)
				if inferThinking && reasoningEffortEnablesThinking(call.Options.ReasoningEffort) {
					requestOpts = append(requestOpts, option.WithHeader("anthropic-beta", "interleaved-thinking-2025-05-14"))
				}
				var authProof *directAnthropicAuthProof
				switch {
				case cfg.CompatibleModeAuth:
					requestOpts = append(requestOpts, sendOption)
				case strings.TrimSpace(cred.Secret) != "":
					authProof = &directAnthropicAuthProof{expectedAPIKey: cred.Secret}
					requestOpts = append(requestOpts, option.WithMiddleware(authProof.observe), sendOption)
				case fragments.Present():
					// The SDK treats any extra middleware as a custom credential
					// resolver. Keep its missing-credential guard in this mode.
					requestOpts = append(requestOpts, option.WithHTTPClient(spillHTTPClient(httpclient.StreamingClient(cfg.HTTPClient), fragments)))
				}
				observePreparedInput(ctx, p, fragments)
				stream := cli.Messages.NewStreaming(ctx, p, requestOpts...)
				es := newMessageStreamWithCache(stream, id, call.MaxPendingWireEvents, cacheState)
				ev, rerr := es.Recv(ctx)
				if rerr == nil {
					if authProof != nil && authProof.verified.Load() {
						execbackend.ReportAttemptIdentity(ctx, execbackend.AttemptIdentity{
							Credential: "anthropic:verified-api-key:" + cred.ID,
						})
					}
					return streampeek.NewManagedPrependFirst(ev, es), nil
				}
				_ = es.Close()
				return nil, rerr
			})
			if runErr == nil {
				return stream, nil
			}
			if errors.Is(runErr, credpool.ErrTransientThrottle) ||
				errors.Is(runErr, credpool.ErrQuotaExhausted) ||
				errors.Is(runErr, credpool.ErrUpstreamRetryable) ||
				errors.Is(runErr, credpool.ErrNoUsableCredential) {
				return nil, aipapi.RecoverablePreOutputError(runErr)
			}
			return nil, classifyInlineSystemReject(runErr, p, cfg.UseCompatibleSystemPlacement)
		},
	}
	cacheRuntime.configureBackend(&be, func(call *aipapi.Call, cand routing.AttemptCandidate) (anthropic.MessageNewParams, error) {
		params, err := paramsForCallWithOrdered(call, cand, cfg.UseCompatibleSystemPlacement, cfg.NormalizeModel, cfg.SupportsClientOrderedCacheBreakpoints)
		if err != nil {
			return params, err
		}
		if err := prepareCacheControl(&params, cfg, *call); err != nil {
			return params, err
		}
		return params, nil
	})
	return be
}

func buildCompatibleOrRequiredPool(cfg Config) (*credpool.Pool, bool, error) {
	if !cfg.CompatibleModeAuth {
		pool, err := credpool.NewPoolFromCredentials(cfg.APIKey, cfg.APIKeys, cfg.Credentials)
		return pool, false, err
	}
	if len(cfg.Credentials) > 0 {
		pool, err := credpool.New(cfg.Credentials)
		return pool, false, err
	}
	secrets := make([]string, 0, 1+len(cfg.APIKeys))
	seen := make(map[string]struct{})
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		secrets = append(secrets, s)
	}
	add(cfg.APIKey)
	for _, k := range cfg.APIKeys {
		add(k)
	}
	if len(secrets) == 0 {
		return nil, true, nil
	}
	creds := make([]credpool.Credential, len(secrets))
	for i, s := range secrets {
		creds[i] = credpool.Credential{Secret: s}
	}
	pool, err := credpool.New(creds)
	return pool, false, err
}

func newConfigErrorBackend(id string, err error, normalizeModel func(string) string) execbackend.Backend {
	return execbackend.Backend{
		Caps:            defaultBackendCaps(),
		BackendPrefixes: []string{id},
		ModelInventory:  modelinventory.ErrorProvider{Err: err},
		ResolveCaps: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.BackendCaps {
			return ModelCapabilities(resolveNormalizedModel(cand, call, normalizeModel))
		},
		Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			return nil, err
		},
	}
}
