package openailegacy

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/openaiwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
)

const HeaderRouteSelector = routeselect.HeaderRouteSelector

// Handler wires HTTP POST …/chat/completions to decode → executor → encode.
type Handler struct {
	Exec        aipsdk.ExecutorView
	PrefixReuse httpcontract.PrefixReuseMount
	// DefaultRouteSelector is used when HeaderRouteSelector is absent.
	DefaultRouteSelector string
	// RoutePrefixes are backend route-selector prefixes accepted from body model.
	RoutePrefixes           routeselect.PrefixSet
	MaxRequestBodyBytes     int64
	Log                     *slog.Logger
	TrafficPorts            traffic.PortBundle
	DecodeAdmission         aipsdk.DecodeAdmission
	PreRequestKeepalive     aipsdk.FrontendKeepaliveConfig
	Config                  Config
	HTTPHeaders             aipsdk.HTTPHeaders
	StreamKeepaliveInterval time.Duration
	// ResponseIDSource optionally issues complete wire IDs; it must be safe for concurrent requests.
	ResponseIDSource func() string

	// pipeOnce serializes the first spec() build; handlers serve concurrent requests.
	pipeOnce sync.Once
	pipe     frontendpipe.Spec[EncodeOptions]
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

type chatWire struct{ frontendpipe.OpenAIWire }

func (w chatWire) WriteDecodeError(out http.ResponseWriter, err error) error {
	if errors.Is(err, errConflictingOutputCaps) {
		return openaiwire.WriteErrorJSON(out, http.StatusBadRequest, errConflictingOutputCaps.Error(), "invalid_request_error", "")
	}
	if errors.Is(err, errMultipleChoices) {
		return openaiwire.WriteParamErrorJSON(out, http.StatusBadRequest, errMultipleChoices.Error(), "invalid_request_error", "unsupported_parameter", "n")
	}
	if errors.Is(err, errInvalidChoiceCount) {
		return openaiwire.WriteParamErrorJSON(out, http.StatusBadRequest, errInvalidChoiceCount.Error(), "invalid_request_error", "invalid_value", "n")
	}
	if fieldErr, ok := errors.AsType[frontendpipe.DecodeFieldError](err); ok {
		return openaiwire.WriteErrorJSON(out, http.StatusBadRequest, fieldErr.Error(), "invalid_request_error", "")
	}
	return w.WriteInvalidJSON(out)
}

func (w chatWire) WriteExecuteError(out http.ResponseWriter, outcome execerr.Outcome) error {
	if projection, ok := errors.AsType[*aipapi.ProjectionError](outcome.CauseForWireClassification()); ok && outcome.Kind == execerr.KindInternalError {
		outcome.Kind, outcome.Status, outcome.Message = execerr.KindClientReject, http.StatusBadRequest, execerr.ClientRejectWireMessage
		if projection.Reason == aipapi.ProjectionReasonRefusal {
			outcome.Message = (&aipapi.RejectError{Missing: []aipapi.Capability{aipapi.CapabilityAssistantRefusal}}).Error()
		}
	}
	return w.OpenAIWire.WriteExecuteError(out, outcome)
}

func (h *Handler) buildPipe() {
	newID := h.ResponseIDSource
	if newID == nil {
		newID = newResponseID
	}
	h.pipe = frontendpipe.Spec[EncodeOptions]{
		Config: frontendpipe.Config{
			Exec:                    h.Exec,
			PrefixReuse:             h.PrefixReuse,
			DefaultRouteSelector:    h.DefaultRouteSelector,
			RoutePrefixes:           h.RoutePrefixes,
			MaxRequestBodyBytes:     h.MaxRequestBodyBytes,
			Log:                     diag.LoggerOrDefault(h.Log),
			TrafficPorts:            h.TrafficPorts,
			DecodeAdmission:         h.DecodeAdmission,
			PreRequestKeepalive:     h.PreRequestKeepalive,
			FrontendID:              ID,
			HTTPHeaders:             h.HTTPHeaders,
			StreamKeepaliveInterval: h.StreamKeepaliveInterval,
		},
		Wire:        chatWire{},
		PrefixCodec: h.prefixCodec(),

		RouteFromBodyModel: true,
		SpillFields: frontendpipe.FragmentPaths([][]string{
			{"messages", "content"},
			{"messages", "refusal"},
			{"messages", "content", "text"},
			{"messages", "content", "refusal"},
		}, nil),
		MatchPath: func(path string) (frontendpipe.PathMatch, bool) {
			if strings.HasSuffix(path, "/chat/completions") || path == "/chat/completions" {
				return frontendpipe.PathMatch{}, true
			}
			return frontendpipe.PathMatch{}, false
		},
		Decode: func(dctx frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
			decoded, _, err := decodeChatRequest(dctx.Body, DecodeOptions{
				RouteSelector:            dctx.RouteSelector,
				Headers:                  dctx.Headers,
				HTTPHeaders:              h.HTTPHeaders,
				AllowBodySessionMetadata: h.Config.AllowBodySessionMetadata,
				singleChoiceOnly:         true,
				syntaxValidated:          dctx.BodyWasValidated(),
			}, nil, dctx.ValidToolCarrier)
			if err != nil {
				return nil, err
			}
			out := &frontendpipe.Decoded{DirectiveSourceMappingComplete: decoded.DirectiveSourceMappingComplete, Call: decoded.Call, Stream: decoded.Stream, RouteSelector: dctx.RouteSelector}
			if h.Config.NativeSessionHints {
				out.NativeSessionHint = sessionwire.PromptCacheKeyHint(dctx.Ctx, dctx.Body)
			}
			return out, nil
		},
		BuildEncodeOpts: func(*frontendpipe.Decoded) EncodeOptions {
			clk := h.Exec.WallClock()
			if clk == nil {
				clk = time.Now
			}
			return h.reasoningOrderOpts(EncodeOptions{
				CompletionID:             newID(),
				CreatedAt:                clk().Unix(),
				ExposeAipUsageExtensions: h.Config.ExposeAipUsageExtensions,
			})
		},
		WriteStream:    WriteStreamSSE,
		WriteNonStream: WriteNonStreamJSON,
	}
}

// reasoningOrderOpts applies the late_reasoning policy and logs each omission
// without reasoning content.
func (h *Handler) reasoningOrderOpts(opts EncodeOptions) EncodeOptions {
	opts.KeepLateReasoning = h.Config.LateReasoning == "keep"
	log := h.Log
	opts.OnLateReasoningOmitted = func(ctx context.Context, deltas, bytes int) {
		if log != nil {
			log.InfoContext(ctx, "late_reasoning_omitted", "frontend", ID, "deltas", deltas, "bytes", bytes)
		}
	}
	return opts
}

// ServeHTTP implements Chat Completions create on POST …/chat/completions.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	frontendpipe.ServeHTTP(h.spec(), w, r)
}

// WriteErrorJSON writes an OpenAI-shaped JSON error (delegates to openaiwire).
func WriteErrorJSON(w http.ResponseWriter, status int, message, errType, code string) error {
	return openaiwire.WriteErrorJSON(w, status, message, errType, code)
}
