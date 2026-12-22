package openresponses

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	proto "github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/submission"
)

type authDecisionCtxKey struct{}

func contextWithAuthDecision(ctx context.Context, d sdkauth.Decision) context.Context {
	if ctx == nil {
		ctx = context.TODO()
	}
	if d.SubmissionAuthority != nil {
		ctx = submission.WithAuthority(ctx, d.SubmissionAuthority.Clone())
	}
	return context.WithValue(ctx, authDecisionCtxKey{}, d)
}

func authDecisionFromContext(ctx context.Context) sdkauth.Decision {
	d, _ := ctx.Value(authDecisionCtxKey{}).(sdkauth.Decision)
	return d
}

// CreateEncodeState is per-request OpenResponses create state carried through Extra.
type CreateEncodeState struct {
	decoded    *DecodedCreate
	compact    *DecodedCompact
	responseID string
	store      aipcont.Store
	scope      aipcont.Scope
	custody    *reservationCustody
	// continuationConstraint pins the stored parent lineage this turn replays.
	continuationConstraint *routing.ContinuationConstraint
	surface                *frontendpipe.ContinuationSurfaceTracker
	baseLineage            aipcont.Lineage
	baseNative             []aipcont.NativeRequirement
	surfaceApplied         bool
	appliedSurfaceRevision uint64
}

// reservationCustody owns one request's continuation reservation and recorder.
// Copies of createEncodeState share the pointer, so every release goes through
// the same sync.Once: whichever layer releases first settles the whole custody,
// and the pipeline's deferred release still covers a value the encode owner never
// took over.
type reservationCustody struct {
	once       sync.Once
	store      aipcont.Store
	scope      aipcont.Scope
	responseID string
	observer   aipcont.StreamObserver
	owner      continuationReservationOwner
	held       bool
}

// abandon releases the reservation unless the recorder already consumed it, and
// closes the recorder while this custody still holds it. Repeated calls and a nil
// receiver are no-ops.
func (c *reservationCustody) abandon() {
	if c == nil {
		return
	}
	c.once.Do(func() {
		owner := c.owner
		if owner == nil {
			if candidate, ok := c.observer.(continuationReservationOwner); ok && safeOwnsContinuationReservation(candidate) {
				owner = candidate
			}
		}
		if owner != nil {
			safeReleaseContinuationReservation(owner)
			c.held = false
		}
		safeCloseObserverFrontend(c.observer)
		c.observer = nil
		if c.held && c.store != nil && c.responseID != "" {
			cleanupContinuationReservation(c.store, c.scope, c.responseID)
		}
		c.held = false
		c.owner = nil
	})
}

// detachObserver hands the recorder to the stream that now closes it.
func (c *reservationCustody) detachObserver() {
	if c != nil {
		c.observer = nil
	}
}

// settle records that the encoder owns the terminal outcome, so a later abandon
// cannot delete a completed response.
func (c *reservationCustody) settle() {
	if c == nil {
		return
	}
	c.once.Do(func() {
		c.held = false
		c.owner = nil
		c.observer = nil
	})
}

type createEncodeState = CreateEncodeState

type executorViewAdapter struct {
	ExecutorView
}

func (a executorViewAdapter) CancelALeg(context.Context, aipapi.ALegCancelRequest) error {
	return errors.New("openresponses: HTTP create adapter does not cancel A-legs")
}

func (a executorViewAdapter) WallClock() func() time.Time { return nil }

func adaptExecutor(ex ExecutorView) aipsdk.ExecutorView {
	if ex == nil {
		return nil
	}
	if v, ok := ex.(aipsdk.ExecutorView); ok {
		return v
	}
	return executorViewAdapter{ExecutorView: ex}
}

func (h *Handler) spec() *frontendpipe.Spec[createEncodeState] {
	h.pipeOnce.Do(func() {
		h.buildPipe()
	})
	return &h.pipe
}

func (h *Handler) buildPipe() {
	protocolLimits := h.cfg.ProtocolLimits
	spillLimit := func(limits proto.Limits) int64 {
		if limits.MaxRequestSizeBytes <= 0 {
			return int64(proto.DefaultLimits().MaxRequestSizeBytes)
		}
		return int64(limits.MaxRequestSizeBytes)
	}
	h.pipe = frontendpipe.Spec[createEncodeState]{
		Config: frontendpipe.Config{
			Exec:                    adaptExecutor(h.cfg.Executor),
			DefaultRouteSelector:    h.cfg.DefaultRouteSelector,
			RoutePrefixes:           routeselect.NewPrefixSet(h.cfg.RoutePrefixes),
			MaxRequestBodyBytes:     h.cfg.MaxRequestBodyBytes,
			Log:                     diag.LoggerOrDefault(h.cfg.Log),
			TrafficPorts:            h.cfg.TrafficPorts,
			DecodeAdmission:         h.cfg.DecodeAdmission,
			PreRequestKeepalive:     h.cfg.PreRequestKeepalive,
			FrontendID:              ID,
			HTTPHeaders:             h.cfg.HTTPHeaders,
			StreamKeepaliveInterval: h.cfg.StreamKeepaliveInterval,
		},
		Wire: WireErrors{},

		RouteFromBodyModel: true,
		SpillFields:        createSpillFields,
		MatchPath: func(path string) (frontendpipe.PathMatch, bool) {
			if isCompactPath(path) {
				return frontendpipe.PathMatch{SpillDecodeMaxBytes: spillLimit(protocolLimits)}, true
			}
			if isCreatePath(path) {
				return frontendpipe.PathMatch{SpillDecodeMaxBytes: spillLimit(protocolLimits)}, true
			}
			return frontendpipe.PathMatch{}, false
		},
		Decode: func(dctx frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
			maxBytes := h.cfg.MaxRequestBodyBytes
			if maxBytes <= 0 {
				maxBytes = proto.MaxRequestBytes
			}
			if isCompactPath(dctx.URLPath) {
				decoded, err := DecodeCompactRequest(dctx.Ctx, dctx.Body, DecodeCompactOptions{
					DefaultRouteSelector: h.cfg.DefaultRouteSelector,
					RoutePrefixes:        h.cfg.RoutePrefixes,
					RouteSelector:        h.cfg.HTTPHeaders.RouteSelector(dctx.Headers),
					Headers:              dctx.Headers,
					Method:               http.MethodPost,
					Path:                 dctx.URLPath,
					MaxBodyBytes:         maxBytes,
					Limits:               protocolLimits,
					HTTPHeaders:          h.cfg.HTTPHeaders,
				})
				if err != nil {
					return nil, err
				}
				decoded.AuthDecision = authDecisionFromContext(dctx.Ctx)
				return &frontendpipe.Decoded{
					DirectiveSourceMappingComplete: decoded.DirectiveSourceMappingComplete,
					Call:                           decoded.Call,
					Stream:                         false,
					RouteSelector:                  decoded.RouteSelector,
					RouteOrigin:                    decoded.RouteOrigin,
					ModelFallback:                  decoded.ModelFallback,
					Extra:                          decoded,
				}, nil
			}
			carrierValid := dctx.ValidToolCarrier()
			decoded, err := AuthenticateAndDecodeCreate(dctx.Ctx, dctx.Body, DecodeCreateOptions{
				DefaultRouteSelector: h.cfg.DefaultRouteSelector,
				RoutePrefixes:        h.cfg.RoutePrefixes,
				RouteSelector:        h.cfg.HTTPHeaders.RouteSelector(dctx.Headers),
				Headers:              dctx.Headers,
				Method:               http.MethodPost,
				Path:                 dctx.URLPath,
				MaxBodyBytes:         maxBytes,
				Limits:               protocolLimits,
				HTTPHeaders:          h.cfg.HTTPHeaders,
				ValidToolCarrier:     &carrierValid,
			})
			if err != nil {
				return nil, err
			}
			decoded.AuthDecision = authDecisionFromContext(dctx.Ctx)
			return decodedCreateFrame(decoded), nil
		},
		AfterDecode: func(ctx context.Context, decoded *frontendpipe.Decoded) error {
			if decoded.Call != nil && decoded.Call.Invocation.Operation == aipapi.OperationContextCompaction {
				compact, _ := decoded.Extra.(*DecodedCompact)
				if compact == nil {
					return &frontendpipe.StatusError{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "bad_request", Message: "Invalid request"}
				}
				decoded.Call = compact.Call
				decoded.Stream = false
				decoded.Extra = &createEncodeState{compact: compact}
				return nil
			}
			create, _ := decoded.Extra.(*DecodedCreate)
			if create == nil {
				return &frontendpipe.StatusError{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "bad_request", Message: "Invalid request"}
			}
			state, err := h.prepareCreateState(ctx, create)
			if err != nil {
				return err
			}
			decoded.Call = create.Call
			decoded.Stream = create.Stream
			decoded.Extra = state
			decoded.Continuation = state.continuationConstraint
			if state.surface != nil {
				decoded.ContinuationObserver = routing.ContinuationSurfaceObserver(state.surface.ObserveContinuationSurface)
			}
			decoded.RouteOrigin = create.RouteOrigin
			decoded.ModelFallback = create.ModelFallback
			return nil
		},
		ReleaseDecoded: func(_ context.Context, decoded *frontendpipe.Decoded) {
			state, _ := decoded.Extra.(*createEncodeState)
			if state == nil {
				return
			}
			state.custody.abandon()
		},
		WrapStream: func(ctx context.Context, decoded *frontendpipe.Decoded, inner aipapi.EventStream) (aipapi.EventStream, error) {
			state, _ := decoded.Extra.(*createEncodeState)
			if state == nil {
				return inner, nil
			}
			if inner == nil {
				h.pipe.ReleaseDecoded(ctx, decoded)
				return nil, nil
			}
			stream := observeCreateStream(decoded.Call, state, inner)
			state.custody.detachObserver()
			return stream, nil
		},
		BuildEncodeOpts: func(decoded *frontendpipe.Decoded) createEncodeState {
			state, _ := decoded.Extra.(*createEncodeState)
			if state == nil {
				return createEncodeState{}
			}
			opts := *state
			return opts
		},
		WriteStream: func(ctx context.Context, w http.ResponseWriter, _ *aipapi.Call, es aipapi.EventStream, opts createEncodeState) error {
			h.serveStreaming(ctx, w, frontendpipe.ObserveIngressAcceptance(ctx, es), opts.decoded, opts.responseID, opts.custody)
			return nil
		},
		WriteNonStream: func(ctx context.Context, w http.ResponseWriter, _ *aipapi.Call, es aipapi.EventStream, opts createEncodeState) error {
			if opts.compact != nil {
				return h.writeCompact(ctx, w, es, opts.compact)
			}
			if opts.decoded == nil || opts.decoded.Call == nil {
				writeWireError(w, http.StatusBadGateway, "server_error", "backend_error", "Backend execution failed")
				return nil
			}
			if es == nil {
				opts.custody.abandon()
				writeWireError(w, http.StatusBadGateway, "server_error", "backend_error", "Backend execution failed")
				return nil
			}
			clock := h.cfg.ResponseClock
			if clock == nil {
				clock = systemResponseClock{}
			}
			resource, collectErr := collectNonStreaming(ctx, es, nonStreamingEnvelope(opts.decoded, opts.responseID, clock.Now()), opts.decoded.Call.Options, h.cfg.ProtocolLimits)
			if collectErr != nil {
				opts.custody.abandon()
				if ctx.Err() != nil {
					return nil
				}
				return writeExecutionError(w, collectErr)
			}
			opts.custody.settle()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(resource)
			return nil
		},
	}
}

var createSpillFields = frontendpipe.FragmentPaths([][]string{
	{"input"}, {"instructions"}, {"input", "content"}, {"input", "output"},
}, nil,
	[]string{"input", "content", "text"}, []string{"input", "content", "refusal"}, []string{"input", "content", "file_data"},
	[]string{"input", "output", "text"}, []string{"input", "output", "refusal"}, []string{"input", "output", "file_data"},
)

func decodedCreateFrame(decoded *DecodedCreate) *frontendpipe.Decoded {
	if decoded == nil {
		return nil
	}
	return &frontendpipe.Decoded{
		DirectiveSourceMappingComplete: decoded.DirectiveSourceMappingComplete,
		Call:                           decoded.Call,
		Stream:                         decoded.Stream,
		RouteSelector:                  decoded.RouteSelector,
		RouteOrigin:                    decoded.RouteOrigin,
		ModelFallback:                  decoded.ModelFallback,
		Extra:                          decoded,
	}
}

// IsEligibleNoStoreCreate reports whether the decoded request belongs to the
// certified bounded no-store subset (Task 17.1, Requirement 17.4): HTTP create,
// explicit store:false, and no parent. An omitted store defaults true and stays
// on the canonical storage path.
func IsEligibleNoStoreCreate(decoded *DecodedCreate) bool {
	if decoded == nil {
		return false
	}
	if decoded.ExplicitStore == nil || *decoded.ExplicitStore {
		return false
	}
	if decoded.PreviousResponseID != "" {
		return false
	}
	return true
}

func (h *Handler) prepareCreateState(ctx context.Context, decoded *DecodedCreate) (*createEncodeState, error) {
	return prepareCreateTurnState(ctx, decoded, createStateConfig{
		store:    h.getStore(),
		resolver: h.cfg.ContinuationResolver,
		bounds: aipcont.Bounds{
			MaxChainDepth:        h.cfg.Config.Continuation.MaxChainDepth,
			MaxMaterializedBytes: h.cfg.Config.Continuation.MaxMaterializedBytes,
		},
		policy:           h.storagePolicy(),
		responseIDSource: h.cfg.ResponseIDSource,
		recorderFactory:  h.cfg.RecorderFactory,
	})
}
