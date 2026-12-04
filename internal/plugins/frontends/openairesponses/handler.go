package openairesponses

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/plugins/protocols/openaicontrols"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
)

const HeaderRouteSelector = routeselect.HeaderRouteSelector

// Handler wires HTTP POST /v1/responses to decode → executor → encode.
type Handler struct {
	Exec aipsdk.ExecutorView
	// DefaultRouteSelector is used when HeaderRouteSelector is absent.
	DefaultRouteSelector string
	// RoutePrefixes are backend route-selector prefixes accepted from body model.
	RoutePrefixes routeselect.PrefixSet
	// MaxRequestBodyBytes caps the request body; zero uses reqbody.DefaultMaxBytes.
	MaxRequestBodyBytes     int64
	Log                     *slog.Logger
	TrafficPorts            traffic.PortBundle
	DecodeAdmission         aipsdk.DecodeAdmission
	PreRequestKeepalive     aipsdk.FrontendKeepaliveConfig
	Config                  Config
	ContinuationStore       aipcont.Store
	HTTPHeaders             aipsdk.HTTPHeaders
	StreamKeepaliveInterval time.Duration
	// Profile optionally overrides the large-payload fast-path profile (defaults to NewProfile()).
	Profile frontendpipe.FrontendProfile
	// LargePayload configures the large-payload fast-path candidate limits.
	LargePayload frontendpipe.LargePayloadConfig
	// NativeResponsesSeam is the optional Enterprise Responses lifecycle
	// delegate. When set, a cancel of a proxy-issued background identifier and a
	// provider-owned background create are served through it before canonical
	// decode; a nil value leaves every request on the ordinary path.
	NativeResponsesSeam aipsdk.NativeResponsesSeamCarrier

	// pipeOnce serializes the first spec() build; handlers serve concurrent requests.
	pipeOnce sync.Once
	pipe     frontendpipe.Spec[EncodeOptions]
	// namespaceWarnOnce bounds the operator-visible projection notice to one
	// line per handler generation, not one line per request.
	namespaceWarnOnce sync.Once
	localActiveTurns  leglifecycle.ActiveTurns
}

func (h *Handler) spec() *frontendpipe.Spec[EncodeOptions] {
	h.pipeOnce.Do(func() {
		h.buildPipe()
	})
	return &h.pipe
}

// Spec returns the configured frontendpipe.Spec for this handler.
func (h *Handler) Spec() *frontendpipe.Spec[EncodeOptions] {
	return h.spec()
}

type responsesWire struct{ frontendpipe.OpenAIWire }

func (w responsesWire) WriteDecodeError(out http.ResponseWriter, err error) error {
	if controlErr, ok := errors.AsType[unsupportedControlError](err); ok {
		return openaiwire.WriteErrorJSON(out, http.StatusBadRequest, controlErr.Error(), "invalid_request_error", "")
	}
	return w.WriteInvalidJSON(out)
}

func (w responsesWire) WriteExecuteError(out http.ResponseWriter, outcome execerr.Outcome) error {
	if req, ok := errors.AsType[*aipapi.RequirementsRejectError](outcome.Err); ok {
		for _, ext := range req.MissingExtensions {
			if ext.Namespace != "call" {
				continue
			}
			switch ext.Type {
			case openaicontrols.ResponsesStore:
				return openaiwire.WriteParamErrorJSON(out, http.StatusBadRequest, "No configured backend on this route can honor store=false", "invalid_request_error", "unsupported_parameter", "store")
			case openaicontrols.RequiredResponsesTruncation:
				return openaiwire.WriteParamErrorJSON(out, http.StatusBadRequest, "No configured backend on this route can honor automatic truncation", "invalid_request_error", "unsupported_parameter", "truncation")
			}
		}
	}
	return w.OpenAIWire.WriteExecuteError(out, outcome)
}

func (h *Handler) buildPipe() {
	prof := h.Profile
	if prof == nil {
		prof = NewProfile()
	}
	if h.ContinuationStore != nil {
		prof = continuationProfile{prof}
	}
	h.pipe = frontendpipe.Spec[EncodeOptions]{
		Config: frontendpipe.Config{
			Exec:                    h.Exec,
			DefaultRouteSelector:    h.DefaultRouteSelector,
			RoutePrefixes:           h.RoutePrefixes,
			MaxRequestBodyBytes:     h.MaxRequestBodyBytes,
			Log:                     h.logger(),
			TrafficPorts:            h.TrafficPorts,
			DecodeAdmission:         h.DecodeAdmission,
			PreRequestKeepalive:     h.PreRequestKeepalive,
			FrontendID:              ID,
			HTTPHeaders:             h.HTTPHeaders,
			StreamKeepaliveInterval: h.StreamKeepaliveInterval,
			LargePayload:            h.LargePayload,
		},
		Wire:               responsesWire{},
		Profile:            prof,
		RouteFromBodyModel: true,
		MatchPath: func(path string) (frontendpipe.PathMatch, bool) {
			if isResponsesCreatePath(path) {
				return frontendpipe.PathMatch{}, true
			}
			return frontendpipe.PathMatch{}, false
		},
		AltServe: func(ctx context.Context, w http.ResponseWriter, r *http.Request) bool {
			id := responseIDFromCancelPath(r.URL.Path)
			if id != "" {
				// A proxy-issued background identifier belongs to the native
				// delegate; an ordinary A-leg carrier keeps its current cancel.
				if seam := h.NativeResponsesSeam; seam != nil && seam.ServeNativeResponses(ctx, w, r, h.nativeSeamRequest(aipsdk.NativeResponsesSeamOperationCancel, id)) {
					return true
				}
				h.serveCancel(ctx, w, id)
				return true
			}
			if seam := h.NativeResponsesSeam; seam != nil && isResponsesCreatePath(r.URL.Path) {
				return h.pipe.ServeNativeResponsesCreate(w, r, func(probed *http.Request) bool {
					return seam.ServeNativeResponses(ctx, w, probed, h.nativeSeamRequest(aipsdk.NativeResponsesSeamOperationCreate, ""))
				})
			}
			return false
		},
		Decode: func(dctx frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
			decoded, err := DecodeCreateRequest(dctx.Body, DecodeOptions{
				RouteSelector:            dctx.RouteSelector,
				Headers:                  dctx.Headers,
				HTTPHeaders:              h.HTTPHeaders,
				NamespaceTools:           h.Config.NamespaceTools,
				StrictTruncation:         h.Config.StrictTruncation,
				StatelessCodex:           h.Config.StatelessCodex,
				AllowContinuation:        h.ContinuationStore != nil,
				AllowBodySessionMetadata: h.Config.AllowBodySessionMetadata,
			})
			if err != nil {
				return nil, err
			}
			h.warnNamespaceProjection(decoded.namespaceTools)
			out := &frontendpipe.Decoded{Call: decoded.Call, Stream: decoded.Stream, RouteSelector: dctx.RouteSelector, Extra: decoded}
			if h.Config.NativeSessionHints && !slices.Contains(decoded.degradations, diag.DegradedResponsesPromptCacheKey) {
				out.NativeSessionHint = sessionwire.PromptCacheKeyHint(dctx.Ctx, dctx.Body)
			}
			return out, nil
		},
		AfterDecode: func(ctx context.Context, decoded *frontendpipe.Decoded) error {
			dec, ok := decoded.Extra.(*DecodedCreate)
			if !ok {
				return errors.New("openairesponses: missing decoded continuation metadata")
			}
			if h.ContinuationStore != nil {
				if err := h.prepareContinuation(ctx, dec); err != nil {
					return err
				}
			}
			observer, _ := h.Exec.(diag.ProtocolDegradationObserver)
			for _, degradation := range dec.degradations {
				diag.ReportProtocolDegradation(ctx, h.logger(), observer, degradation)
			}
			return nil
		},
		ReleaseDecoded: func(ctx context.Context, decoded *frontendpipe.Decoded) {
			if dec, ok := decoded.Extra.(*DecodedCreate); ok {
				h.discardContinuation(ctx, dec.continuation)
			}
		},
		WrapStream: func(_ context.Context, decoded *frontendpipe.Decoded, inner aipapi.EventStream) (aipapi.EventStream, error) {
			dec, ok := decoded.Extra.(*DecodedCreate)
			if !ok || !dec.statelessCodex {
				return inner, nil
			}
			observer, _ := h.Exec.(diag.ProtocolDegradationObserver)
			return &statelessCodexStream{
				EventStream: inner,
				reportLoss: func(ctx context.Context) {
					diag.ReportProtocolDegradation(ctx, h.logger(), observer, diag.DegradedResponsesReasoningReplay)
				},
			}, nil
		},
		BuildEncodeOpts: func(decoded *frontendpipe.Decoded) EncodeOptions {
			call := decoded.Call
			opts := h.newEncodeOptions()
			if dec, ok := decoded.Extra.(*DecodedCreate); ok {
				opts.namespaceTools = dec.namespaceTools
				opts.previousResponseID = dec.previousResponseID
				opts.store = dec.store
				opts.continuation = dec.continuation
				opts.storageLog = h.logger()
				if dec.continuation != nil {
					opts.ResponseID = storedWireResponseID(dec.continuation.record.ID)
				}
			}
			opts.MessageID = "msg_" + opts.ResponseID
			if clk := h.Exec.WallClock(); clk != nil {
				opts.CreatedAt = clk().Unix()
			} else {
				opts.CreatedAt = diag.StableUnix(call)
			}
			return opts
		},
		WriteStream:    WriteStreamSSE,
		WriteNonStream: WriteNonStreamJSON,
		WireWriteStream: func(ctx context.Context, w http.ResponseWriter, rc frontendpipe.ResponseContext, es aipapi.EventStream) error {
			return wireWriteStreamSSEWithOptions(ctx, w, rc, es, h.wireEncodeOptions(rc))
		},
		WireWriteNonStream: func(ctx context.Context, w http.ResponseWriter, rc frontendpipe.ResponseContext, es aipapi.EventStream) error {
			return wireWriteNonStreamJSONWithOptions(ctx, w, rc, es, h.wireEncodeOptions(rc))
		},
	}
}

// selectWireCreatedAt samples one creation timestamp for a wire response,
// mirroring canonical BuildEncodeOpts precedence: the configured executor wall
// clock wins when present, otherwise the deterministic seeds apply. Each
// wire-writer closure calls this once per response and reuses the value across
// its frames; identity seeds, IDs, and carriers are never derived from it.
func (h *Handler) selectWireCreatedAt(rc frontendpipe.ResponseContext) int64 {
	if h.Exec != nil {
		if clk := h.Exec.WallClock(); clk != nil {
			return clk().Unix()
		}
	}
	if ts := rc.DeterministicTimestamp(); ts != 0 {
		return ts
	}
	return time.Now().Unix()
}

// ServeHTTP implements OpenAI Responses create on POST …/responses.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.Config.NativeSessionHints {
		if hint := sessionwire.CodexSessionHint(r.Header, h.HTTPHeaders); hint.Valid() {
			r = r.WithContext(affinity.WithNativeHint(r.Context(), hint))
		}
	}
	if r.Method == http.MethodPost && responseIDFromCancelPath(r.URL.Path) == "" {
		r = r.WithContext(leglifecycle.WithTurnCancellation(r.Context(), new(leglifecycle.TurnCancellation)))
	}
	frontendpipe.ServeHTTP(h.spec(), w, r)
}

// isResponsesCreatePath reports whether the path is this owner's create route.
// It mirrors MatchPath so the native delegate seam probes only create bodies.
func isResponsesCreatePath(path string) bool {
	return strings.HasSuffix(path, "/responses") || path == "/responses"
}

// nativeSeamRequest projects the facts one owner already resolved onto the
// native Responses delegate seam. It carries no prompt or result content.
func (h *Handler) nativeSeamRequest(op aipsdk.NativeResponsesSeamOperation, responseID string) aipsdk.NativeResponsesSeamRequest {
	return aipsdk.NativeResponsesSeamRequest{
		Operation:            op,
		ResponseID:           responseID,
		DefaultRouteSelector: h.DefaultRouteSelector,
		RoutePrefixes:        h.RoutePrefixes.Prefixes(),
		MaxBodyBytes:         frontendpipe.MaxBodyLimit(h.MaxRequestBodyBytes),
	}
}

func (h *Handler) newEncodeOptions() EncodeOptions {
	id := transientResponsePrefix + rand.Text()
	return EncodeOptions{
		ResponseID:               id,
		MessageID:                "msg_" + id,
		ExposeAipUsageExtensions: h.Config.ExposeAipUsageExtensions,
		trackResponse:            h.trackResponse,
	}
}

func (h *Handler) wireEncodeOptions(rc frontendpipe.ResponseContext) EncodeOptions {
	opts := h.newEncodeOptions()
	opts.CreatedAt = h.selectWireCreatedAt(rc)
	return opts
}

func (h *Handler) logWriteJSONErr(ctx context.Context, msg string, werr error) {
	if werr == nil {
		return
	}
	diag.LogError(ctx, h.logger(), msg, diag.AttrOpts{}, werr)
}

// warnNamespaceProjection reports the first actual namespace projection once
// per handler generation. Counts are bounded by the declared tool limit and
// carry no namespace, tool, or argument text.
func (h *Handler) warnNamespaceProjection(m *namespaceToolMapping) {
	if !m.hasNamespaces() {
		return
	}
	h.namespaceWarnOnce.Do(func() {
		h.logger().Warn(
			"openairesponses: namespace tool declarations projected to flat function names; set namespace_tools=reject to refuse",
			"namespaces", m.namespaceCount,
			"members", m.memberCount,
			"history_members", m.historyMembers,
		)
	})
}

// logger returns the handler's diagnostics logger. It never returns nil, so a
// handler built without an explicit logger still reports its internal
// failures.
func (h *Handler) logger() *slog.Logger {
	return diag.LoggerOrDefault(h.Log)
}
