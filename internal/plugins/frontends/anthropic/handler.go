package anthropic

import (
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/capabilities"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
)

const (
	HeaderRouteSelector    = routeselect.HeaderRouteSelector
	HeaderAnthropicVersion = "anthropic-version"
	// carrierNoticeScope names the exact observation window of the per-class
	// carrier-reduction notice so an operator does not read one line as a
	// totals counter.
	carrierNoticeScope = "first_request_with_this_class_in_this_handler_generation"
)

// Handler wires HTTP POST /v1/messages to decode → executor → encode.
type Handler struct {
	Exec aipsdk.ExecutorView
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
	// hybridExternal enables canonical tool-result roles and isolates session
	// authority for the private hybrid external handler.
	hybridExternal bool

	// pipeOnce serializes the first spec() build; handlers serve concurrent requests.
	pipeOnce sync.Once
	pipe     frontendpipe.Spec[EncodeOptions]
	// noticeMu guards the per-class notice set below; each notice reports one
	// line per class per handler generation.
	noticeMu       sync.Mutex
	noticedClasses map[string]bool
}

func (h *Handler) spec() *frontendpipe.Spec[EncodeOptions] {
	h.pipeOnce.Do(func() {
		h.buildPipe()
	})
	return &h.pipe
}

func (h *Handler) buildPipe() {
	newID := h.ResponseIDSource
	if newID == nil {
		newID = newResponseID
	}
	logger := diag.LoggerOrDefault(h.Log)
	observer, _ := h.Exec.(diag.ProtocolDegradationObserver)
	h.pipe = frontendpipe.Spec[EncodeOptions]{
		Config: frontendpipe.Config{
			Exec:                    h.Exec,
			DefaultRouteSelector:    h.DefaultRouteSelector,
			RoutePrefixes:           h.RoutePrefixes,
			MaxRequestBodyBytes:     h.MaxRequestBodyBytes,
			Log:                     logger,
			TrafficPorts:            h.TrafficPorts,
			DecodeAdmission:         h.DecodeAdmission,
			PreRequestKeepalive:     h.PreRequestKeepalive,
			FrontendID:              ID,
			HTTPHeaders:             h.HTTPHeaders,
			StreamKeepaliveInterval: h.StreamKeepaliveInterval,
		},
		Wire:               WireErrors{},
		RouteFromBodyModel: true,
		SpillFields: frontendpipe.FragmentPaths([][]string{
			{"system"},
			{"system", "text"},
			{"messages", "content"},
			{"messages", "content", "text"},
			{"messages", "content", "content"},
		}, nil).JoinStrings("messages", "content", "content", "text").KeepVerbatimAbove(aipapi.MaxPartJSONBytes, "messages", "content", "content"),
		MatchPath: func(path string) (frontendpipe.PathMatch, bool) {
			if strings.HasSuffix(path, "/messages") || path == "/messages" {
				return frontendpipe.PathMatch{}, true
			}
			return frontendpipe.PathMatch{}, false
		},
		Decode: func(dctx frontendpipe.DecodeContext) (*frontendpipe.Decoded, error) {
			modelRaw, modelKnown := dctx.ScannedModelRaw()
			decoded, err := decodeMessageRequest(dctx.Body, DecodeOptions{
				RouteSelector:            dctx.RouteSelector,
				AnthropicVersion:         dctx.AnthropicVersion,
				Headers:                  dctx.Headers,
				HTTPHeaders:              h.HTTPHeaders,
				AllowBodySessionMetadata: h.Config.AllowBodySessionMetadata,
				EmptySystemMessages:      h.Config.EmptySystemMessages,
				PerMessageControls:       h.Config.PerMessageControls,
				CacheControlPolicy:       h.Config.CacheControlPolicy,
				syntaxValidated:          dctx.BodyWasValidated(),
				scannedModelRaw:          modelRaw,
				scannedModelKnown:        modelKnown,
			}, dctx.ValidToolCarrier)
			if err != nil {
				return nil, err
			}
			if decoded.EmptySystemCarrier.perTurnEffortDropped || decoded.ContentSystemControls.perTurnEffortDropped {
				diag.ReportProtocolDegradation(dctx.Ctx, logger, observer, diag.DegradedAnthropicPerMessageEffort)
			}
			if decoded.ContentSystemControls.clearAtDropped {
				diag.ReportProtocolDegradation(dctx.Ctx, logger, observer, diag.DegradedAnthropicSystemClearAt)
			}
			if decoded.CacheControlBlocks.messageBreakpointDropped {
				diag.ReportProtocolDegradation(dctx.Ctx, logger, observer, diag.DegradedAnthropicCacheBreakpointPlacement)
			}
			h.warnReductionClasses("empty_carrier",
				"anthropic: empty inline system carrier reduced (not loss-free); set empty_system_messages=reject to refuse",
				decoded.EmptySystemCarrier.ClassCounts())
			h.warnReductionClasses("request_controls",
				"anthropic: request output_config reduced (not loss-free); unsupported fields are not forwarded",
				decoded.RequestControls.ClassCounts())
			h.warnReductionClasses("content_system_controls",
				"anthropic: inline system message controls not forwarded (not loss-free); set per_message_controls=reject to refuse",
				decoded.ContentSystemControls.ClassCounts())
			h.warnReductionClasses("cache_control_blocks",
				"anthropic: cache_control breakpoint not forwarded (not loss-free); set cache_control_policy=reject to refuse",
				decoded.CacheControlBlocks.ClassCounts())
			if h.hybridExternal {
				hybridToolResultItems(decoded.Call.Items)
				// Stock CLI carries the full worker history. Do not accept proxy
				// resume authority from that untrusted body: a fresh A-leg also
				// cannot inherit an override retained by an older generation.
				decoded.Call.Session = aipapi.SessionRef{}
			}
			out := &frontendpipe.Decoded{DirectiveSourceMappingComplete: decoded.DirectiveSourceMappingComplete, Call: decoded.Call, Stream: decoded.Stream, RouteSelector: dctx.RouteSelector}
			if h.Config.NativeSessionHints {
				out.NativeSessionHint = sessionwire.ClaudeSessionHint(dctx.Ctx, dctx.Body)
			}
			return out, nil
		},
		BuildEncodeOpts: func(*frontendpipe.Decoded) EncodeOptions {
			return EncodeOptions{
				MessageID:                newID(),
				ExposeAipUsageExtensions: h.Config.ExposeAipUsageExtensions,
			}
		},
		WriteStream:    WriteStreamSSE,
		WriteNonStream: WriteNonStreamJSON,
	}
}

// ServeHTTP implements Messages create on POST …/messages.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The policy is operator configuration, never a client wire option. Bind it
	// to this request so candidate admission can use the same immutable value as
	// canonical decode without storing a second policy on the canonical call.
	policy, err := normalizeCacheControlPolicy(h.Config.CacheControlPolicy)
	if err == nil && policy == CacheControlPolicyReject {
		r = r.WithContext(capabilities.WithStrictCacheControl(r.Context()))
	}
	frontendpipe.ServeHTTP(h.spec(), w, r)
}

// warnReductionClasses reports each reduction class once per handler generation
// within one notice namespace. A class that first appears on a later request
// still gets its own record, so a later degradation is never hidden by an
// earlier one. Class labels come from a closed set; the counts are bounded by
// the message limit; and the warning may not carry client content, so no field
// value can reach it.
func (h *Handler) warnReductionClasses(namespace, message string, counts []ReductionClassCount) {
	for _, cc := range counts {
		key := namespace + "/" + cc.Class
		h.noticeMu.Lock()
		if h.noticedClasses == nil {
			h.noticedClasses = make(map[string]bool, 3)
		}
		if h.noticedClasses[key] {
			h.noticeMu.Unlock()
			continue
		}
		h.noticedClasses[key] = true
		h.noticeMu.Unlock()
		diag.LoggerOrDefault(h.Log).Warn(
			message,
			"class", cc.Class,
			"count", cc.Count,
			"scope", carrierNoticeScope,
		)
	}
}
