package bedrock

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/infra/diagredact"
	"github.com/aiproxer/aiproxer/internal/plugins/features/codexclientcompat"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func defaultBackendCaps() aipapi.BackendCaps {
	return aipapi.NewBackendCaps(
		aipapi.CapabilityStreaming,
		aipapi.CapabilityTools,
		aipapi.CapabilityVision,
		aipapi.CapabilityDocuments,
		aipapi.CapabilityParallelToolCalls,
	)
}

// DefaultLoadConfigTimeout bounds AWS SDK default configuration loading during backend construction.
// Composition roots calling NewWithContext should wrap their
// context with context.WithTimeout using this duration (or shorter) unless it already carries a deadline.
const DefaultLoadConfigTimeout = 30 * time.Second

// ensureLoadConfigDeadline returns a context for awsconfig.LoadDefaultConfig. If ctx is nil, or
// has no deadline, it wraps with [DefaultLoadConfigTimeout] so config load cannot hang
// indefinitely. The caller must invoke the returned CancelFunc.
//
// The nil coercion is a deliberate, documented fallback: NewWithContext cannot return an
// error mid-construction, so a nil ctx is coerced rather than panicking. Production
// composition roots must always pass a context (see DefaultLoadConfigTimeout); the nil
// path exists for tests and defensive robustness, and Open still fails explicitly on a
// nil caller context with aipapi.ErrNilContext.
func ensureLoadConfigDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return context.WithTimeout(context.Background(), DefaultLoadConfigTimeout)
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, DefaultLoadConfigTimeout)
}

// NewWithContext returns a runtime backend, using ctx for awsconfig.LoadDefaultConfig.
// A deadline is always applied for the load step: either ctx's own deadline, or
// [DefaultLoadConfigTimeout] when ctx is nil or uncancelled without a deadline.
func NewWithContext(ctx context.Context, cfg Config) execbackend.Backend {
	loadCtx, cancel := ensureLoadConfigDeadline(ctx)
	defer cancel()
	cli, err := newRuntimeClient(loadCtx, cfg)
	if err == nil {
		err = ValidateCacheSystemPrefixTTL(cfg.CacheSystemPrefixTTL)
	}
	if err != nil {
		// Surface construction errors at Open time via a backend that always fails.
		return execbackend.Backend{
			Caps:            defaultBackendCaps(),
			BackendPrefixes: []string{ID},
			ModelInventory:  newFoundationModelsProvider(loadCtx, cfg),
			ResolveCaps: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.BackendCaps {
				return ModelCapabilities(resolveModelID(cand, call))
			},
			ResolveReplaySupport: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.ReasoningReplaySupport {
				return ModelReplaySupport(resolveModelID(cand, call), call)
			},
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return nil, err
			},
		}
	}
	client := cli
	streamHTTPOptions := converseStreamHTTPOptions(cfg.HTTPClient)
	cacheTTL := systemPrefixCacheTTL(cfg)
	var attemptIdentity execbackend.AttemptIdentity
	options := client.Options()
	// The AWS SDK can prefer a bearer token even when static SigV4 keys
	// were configured. Never infer identity for that or the default chain.
	if cfg.AccessKeyID != "" && cfg.SecretAccessKey != "" &&
		options.BearerAuthTokenProvider == nil && options.BaseEndpoint == nil {
		attemptIdentity = execbackend.AttemptIdentity{
			Cache:      options.Region,
			Credential: fmt.Sprintf("%x", sha256.Sum256([]byte("bedrock:static-access-key\x00"+cfg.AccessKeyID))),
		}
	}
	// A static pair is the only AWS identity this proxy can prove it owns, so
	// only a backend configured with one publishes a cloud control plane. The
	// signer closure owns the credential; no getter is added, so key material
	// cannot leave this package.
	signerFn, cloudRegion, signed := newNativeSigner(cfg)
	var cloud *execbackend.NativeCloudFacts
	if signed {
		cloud = &execbackend.NativeCloudFacts{
			Region:        cloudRegion,
			Origin:        ControlPlaneOriginFor(cloudRegion, cfg.BaseEndpoint),
			Service:       SigV4Service,
			CredentialRef: NativeCredentialRef(cfg),
			Sign:          signerFn,
			Allows:        AllowsControlPlaneOperation,
		}
	}
	var nativeProtocol, nativeEndpoint string
	if cloud != nil {
		nativeProtocol, nativeEndpoint = NativeBatchProtocol, NativeBatchEndpoint
	}
	return execbackend.Backend{
		NativePlanProtocol:                   nativeProtocol,
		NativePlanEndpoint:                   nativeEndpoint,
		NativeCloud:                          cloud,
		Caps:                                 defaultBackendCaps(),
		BackendPrefixes:                      []string{ID},
		EnforcesMaxOutputTokens:              true,
		IgnoresAuthorityMaxOutputTokensClamp: codexclientcompat.IgnoresClampViaCodexUnsupportedGenParams,
		ModelInventory:                       newFoundationModelsProvider(loadCtx, cfg),
		ResolveCaps: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.BackendCaps {
			caps := ModelCapabilities(resolveModelID(cand, call))
			if automaticCacheSupported(call, resolveModelID(cand, call)) {
				caps[aipapi.CapabilityAutomaticCacheControl] = struct{}{}
			}
			return caps
		},
		ResolveReplaySupport: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.ReasoningReplaySupport {
			return ModelReplaySupport(resolveModelID(cand, call), call)
		},
		ResolveGenerationControlSupport: func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) execbackend.GenerationControlSupport {
			// Converse permits up to 2500 nonempty stop sequences.
			// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InferenceConfiguration.html
			stop := call.Options.StopSequences
			return execbackend.GenerationControlSupport{StopSequences: len(stop) <= 2500 && !slices.Contains(stop, "")}
		},
		ResolveDialectSupport: func(_ context.Context, call aipapi.Call, cand routing.AttemptCandidate) aipapi.DialectSupport {
			if !automaticCacheSupported(call, resolveModelID(cand, call)) {
				return aipapi.DialectSupport{}
			}
			return aipapi.DialectSupport{
				ExtensionTypes: []aipapi.ExtensionRequirement{aipapi.AutomaticCacheControlRequirement()},
			}
		},
		Open: func(ctx context.Context, call aipapi.Call, cand routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
			if ctx == nil {
				return nil, fmt.Errorf("%s: %w", ID, aipapi.ErrNilContext)
			}
			in, view, err := converseStreamInputForCall(&call, cand)
			if err != nil {
				return nil, err
			}
			if automaticCacheSupported(call, resolveModelID(cand, call)) {
				applyClientAutomaticCache(in, call)
			}
			enrollSystemPrefix(in, view.Messages, cacheTTL)
			out, err := client.ConverseStream(ctx, in, streamHTTPOptions...)
			if err != nil {
				return nil, converseStreamOpenError(err)
			}
			if attemptIdentity.Credential != "" {
				execbackend.ReportAttemptIdentity(ctx, attemptIdentity)
			}
			return newConverseStream(out.GetStream(), call.MaxPendingWireEvents, isAnthropicBedrockModel(resolveModelID(cand, call))), nil
		},
	}
}

// converseStreamOpenError attributes a ConverseStream open failure to this backend.
// The open error is always pre-output (the stream has not been returned to the caller),
// so classified transient/auth classes are marked recoverable for core failover; stream
// recv failures after open stay non-recoverable (see converseStream.Recv).
func converseStreamOpenError(err error) error {
	werr := diagredact.WithSafeMessage(err, "bedrock: ConverseStream: upstream request failed")
	if classifyBedrockError(err) != failureNone {
		return aipapi.RecoverablePreOutputError(werr)
	}
	return werr
}
