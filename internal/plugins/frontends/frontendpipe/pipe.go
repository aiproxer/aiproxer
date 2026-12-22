// Package frontendpipe provides a shared HTTP create pipeline for wire frontends.
package frontendpipe

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"

	"github.com/aiproxer/aiproxer/internal/core/affinity"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/frontendid"
	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/spill"
	"github.com/aiproxer/aiproxer/internal/core/stream"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/decodeqos"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/holdalive"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/jsonguard"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/reqbody"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/routeselect"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/sessionwire"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/streamdebug"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/toolprovenance"
	"github.com/aiproxer/aiproxer/internal/prefixreuse"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/traffic"
)

// PathMatch carries path-derived inputs for decode (e.g. Gemini model/stream flag).
type PathMatch struct {
	Model  string
	Stream bool
	Extra  any
	// SpillDecodeMaxBytes is an operation-local byte ceiling. Above it the
	// codec must see the verbatim bytes to emit its original error.
	SpillDecodeMaxBytes int64
}

// Decoded is the outcome of protocol decode + canonical validation prep.
type Decoded struct {
	DirectiveSourceMappingComplete bool
	Call                           *aipapi.Call
	Stream                         bool
	// RouteSelector is the resolved routing selector used for decode/logging.
	RouteSelector string
	// RouteOrigin names why the route was chosen. An unset origin leaves the
	// pipeline's own origin in place; a frontend that resolved the route
	// itself, or that restored it from a continuation parent's lineage, reports
	// its own. The distinction matters downstream: only the derived default
	// route may keep the generation's frozen model binding, while an explicit
	// client route always uses the current request-bound registry.
	RouteOrigin        routing.RouteOrigin
	NativeSessionHint  affinity.NativeHint
	ModelFallback      routing.ModelFallback
	registryModelRoute routing.ResolvedRoute
	// Extra holds per-request protocol state (continuation, response IDs).
	Extra any
	// Continuation pins the stored parent lineage this request must replay
	// against. Nil keeps the request portable.
	Continuation *routing.ContinuationConstraint
	// ContinuationObserver receives runtime evidence about the surfaced attempt
	// for this request. Nil disables surface observation.
	ContinuationObserver routing.ContinuationSurfaceObserver
}

// HookErrorWriter optionally writes AfterDecode/WrapStream errors with protocol envelopes.
type HookErrorWriter interface {
	WriteHookError(w http.ResponseWriter, err error) error
}

// DecodeErrorWriter optionally preserves protocol-specific decode error fields.
// Frontends without it retain the existing invalid-JSON response.
type DecodeErrorWriter interface {
	WriteDecodeError(w http.ResponseWriter, err error) error
}

// DecodeContext supplies request inputs for protocol decode.
type DecodeContext struct {
	Ctx              context.Context
	Body             []byte
	RouteSelector    string
	Headers          http.Header
	Path             PathMatch
	URLPath          string
	AnthropicVersion string
	carrierScanned   bool
	carrierValid     bool
	bodyValidated    bool
	history          *historyCapture
	modelRaw         []byte
	modelRawKnown    bool
}

// BodyWasValidated reports syntax evidence for the unchanged buffered Body.
// A rewritten capture or a directly constructed context retains the safe fallback.
func (d DecodeContext) BodyWasValidated() bool { return d.bodyValidated }

// ScannedModelRaw returns the raw JSON value bytes of the top-level model
// member recorded by the completed ingress scan of the original body,
// materialized for this synchronous decode. known reports scan evidence,
// not presence: a nil slice with known true means the member is absent. A
// directly constructed context or an unusable scan reports known false and
// callers fall back to reading the body.
func (d DecodeContext) ScannedModelRaw() (raw []byte, known bool) {
	return d.modelRaw, d.modelRawKnown
}

// ValidToolCarrier uses the complete original-body scan even when Body is a
// compact rewrite. Decode contexts constructed directly retain the safe fallback.
func (d DecodeContext) ValidToolCarrier() bool {
	if d.carrierScanned {
		return d.carrierValid
	}
	return toolprovenance.ValidCarrier(d.Body)
}

// WireErrors writes protocol-legal JSON (or equivalent) error bodies.
type WireErrors interface {
	WriteBodyTooLarge(w http.ResponseWriter) error
	WriteReadBodyFailed(w http.ResponseWriter) error
	WriteExecutorNotConfigured(w http.ResponseWriter) error
	WritePreflightCanceled(w http.ResponseWriter) error
	WriteInvalidJSON(w http.ResponseWriter) error
	WriteAdmissionReject(w http.ResponseWriter, d decodeqos.Decision) error
	WriteInvalidRequest(w http.ResponseWriter) error
	WriteExecuteError(w http.ResponseWriter, out execerr.Outcome) error
	WriteEncodeFailed(w http.ResponseWriter) error
}

// Config holds shared handler dependencies for the create pipeline.
type Config struct {
	Exec                    aipsdk.ExecutorView
	DefaultRouteSelector    string
	RoutePrefixes           routeselect.PrefixSet
	MaxRequestBodyBytes     int64
	Log                     *slog.Logger
	TrafficPorts            traffic.PortBundle
	DecodeAdmission         aipsdk.DecodeAdmission
	PreRequestKeepalive     aipsdk.FrontendKeepaliveConfig
	FrontendID              string
	HTTPHeaders             aipsdk.HTTPHeaders
	StreamKeepaliveInterval time.Duration
	PrefixReuse             httpcontract.PrefixReuseMount
}

// Spec parameterizes one frontend's create path.
type Spec[Opts any] struct {
	Config
	Wire WireErrors
	// MatchPath returns ok=false for 404. When AltServe is non-nil and invoked, the pipeline stops.
	MatchPath func(path string) (pm PathMatch, ok bool)
	AltServe  func(ctx context.Context, w http.ResponseWriter, r *http.Request) bool
	// ResolvePreAdmissionRoute runs before body-dependent work; it may use
	// only request headers and path-match facts. It never receives the
	// request body: body-dependent route selection runs under decode
	// admission via ResolveBodyRoute or the shared RouteFromBodyModel path.
	// A nonempty result wins over the route header.
	ResolvePreAdmissionRoute func(headers http.Header, pm PathMatch) routing.ResolvedRoute
	// ResolveBodyRoute runs under the decode-admission permit, next to the
	// shared RouteFromBodyModel extraction. When present its result is
	// authoritative, including an empty selector: it replaces any
	// pre-admission/header route (no header fallback).
	ResolveBodyRoute func(body []byte, pm PathMatch) routing.ResolvedRoute
	Decode           func(DecodeContext) (*Decoded, error)
	PrefixCodec      *PrefixCodec
	SpillFields      SpillFields
	AfterDecode      func(ctx context.Context, decoded *Decoded) error
	// ReleaseDecoded releases request-owned state for one decoded value. It runs at
	// most twice: before a retry decode replaces the value, and at exit, including
	// when AfterDecode fails or panics. Implementations must be idempotent and must
	// not release state shared with a subsequent decode.
	ReleaseDecoded  func(ctx context.Context, decoded *Decoded)
	WrapStream      func(ctx context.Context, decoded *Decoded, inner aipapi.EventStream) (aipapi.EventStream, error)
	OnExecuteError  func(ctx context.Context, decoded *Decoded, err error)
	ClassifyExecute func(err error) execerr.Outcome
	BuildEncodeOpts func(decoded *Decoded) Opts
	WriteStream     func(ctx context.Context, w http.ResponseWriter, call *aipapi.Call, es aipapi.EventStream, opts Opts) error
	WriteNonStream  func(ctx context.Context, w http.ResponseWriter, call *aipapi.Call, es aipapi.EventStream, opts Opts) error
	// RouteFromBodyModel defaults route selector from JSON model field when header absent.
	RouteFromBodyModel bool
}

func (c Config) maxBodyLimit() int64 {
	return MaxBodyLimit(c.MaxRequestBodyBytes)
}

// MaxBodyLimit resolves a configured inbound request-body cap: a positive value
// is authoritative and zero or negative uses [reqbody.DefaultMaxBytes]. Frontends
// publish this effective cap to seams that must bound their own work.
func MaxBodyLimit(maxRequestBodyBytes int64) int64 {
	if maxRequestBodyBytes > 0 {
		return maxRequestBodyBytes
	}
	return reqbody.DefaultMaxBytes
}

// Logger returns the logger this pipeline reports its internal failures
// through. It never returns nil: a pipeline built without an explicit logger
// falls back to the standard library default logger, so a frontend failure is
// never dropped without a record.
func (c Config) Logger() *slog.Logger {
	return diag.LoggerOrDefault(c.Log)
}

func (c Config) logWriteJSONErr(ctx context.Context, msg string, werr error) {
	if werr == nil {
		return
	}
	diag.LogError(ctx, c.Logger(), msg, diag.AttrOpts{}, werr)
}

func rejectAdmission[Opts any](ctx context.Context, spec *Spec[Opts], w http.ResponseWriter, d decodeqos.Decision) {
	if d.RetryAfter {
		w.Header().Set("Retry-After", decodeqos.RetryAfterSeconds)
	}
	spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteAdmissionReject(w, d))
}

func rejectRetainedAdmission[Opts any](ctx context.Context, spec *Spec[Opts], w http.ResponseWriter, err error) bool {
	denied, ok := errors.AsType[retainedAdmissionError](err)
	if !ok {
		return false
	}
	if denied.decision.RetryAfter {
		w.Header().Set("Retry-After", decodeqos.RetryAfterSeconds)
	}
	spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteAdmissionReject(w, denied.decision))
	return true
}

func writeHookError[Opts any](ctx context.Context, spec *Spec[Opts], w http.ResponseWriter, err error) {
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WritePreflightCanceled(w))
	} else if hw, ok := spec.Wire.(HookErrorWriter); ok {
		spec.logWriteJSONErr(ctx, "write error json failed", hw.WriteHookError(w, err))
	} else {
		spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteInvalidRequest(w))
	}
}

func rejectInvalidCall[Opts any](ctx context.Context, spec *Spec[Opts], w http.ResponseWriter, call *aipapi.Call, validate func(aipapi.Call) error) bool {
	if call == nil {
		spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteInvalidRequest(w))
		return true
	}
	if err := validate(*call); err != nil {
		diag.LogError(ctx, spec.Logger(), "validate call failed", diag.AttrOpts{CallID: call.ID}, err, slog.String("detail", diag.TruncErrDetail(err, 512)))
		spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteInvalidRequest(w))
		return true
	}
	return false
}

func (c Config) execute(ctx context.Context, w http.ResponseWriter, call *aipapi.Call, stream bool, directiveSourceComplete bool) (aipapi.EventStream, error) {
	ctx = frontendid.With(ctx, c.FrontendID)
	if !stream {
		es, err := policydecision.ExecuteWithDirectiveIngress(ctx, c.Exec, call, directiveSourceComplete)
		if err != nil && es != nil {
			c.closeErrorBearingCanonical(ctx, es)
			return nil, err
		}
		return es, err
	}
	hcfg := holdalive.Config{Enabled: c.PreRequestKeepalive.Enabled, Interval: c.PreRequestKeepalive.Interval}
	es, err := holdalive.Wait(ctx, w, hcfg, func(ctx context.Context) (aipapi.EventStream, error) {
		return policydecision.ExecuteWithDirectiveIngress(ctx, c.Exec, call, directiveSourceComplete)
	}, func(abandoned aipapi.EventStream) {
		c.discardCanonicalStream(ctx, abandoned)
	})
	if err != nil && es != nil {
		c.closeErrorBearingCanonical(ctx, es)
		return nil, err
	}
	return es, err
}

// ServeHTTP runs the shared decode → execute → encode pipeline.
func ServeHTTP[Opts any](spec *Spec[Opts], w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if spec.StreamKeepaliveInterval > 0 {
		ctx = stream.ContextWithKeepaliveInterval(ctx, spec.StreamKeepaliveInterval)
		r = r.WithContext(ctx)
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if spec.AltServe != nil {
		defer ReleaseNativeResponsesProbe(r)
		if spec.AltServe(ctx, w, r) {
			return
		}
	}
	pm, ok := spec.MatchPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	limits := jsonguard.Limits{MaxBytes: spec.maxBodyLimit()}
	if r.ContentLength > limits.MaxBytes && !isRequestCompressed(r) {
		spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteBodyTooLarge(w))
		return
	}
	var raw retainedBody
	if httpcontract.RawCaptureEndsAtReturn(spec.TrafficPorts.Raw) {
		raw.limiter, _ = spec.DecodeAdmission.(*decodeqos.Limiter)
	}
	defer raw.close()
	var body []byte
	var err error
	var capture *canonicalCapture
	var reuse prefixHTTPRequest
	defer reuse.discard()
	var history *historyCapture
	if spec.PrefixReuse.Store != nil && spec.PrefixCodec != nil {
		reuse.store = spec.PrefixReuse.Store
		reuse.decision = prefixreuse.DecodeUnavailable
		history = newHistoryCaptureField(ctx, &raw, spec.PrefixCodec.KnownFields, spec.PrefixCodec.HistoryField)
		defer history.close()
	}
	var capturedBytes int
	var spillSession *spill.Session
	if ledger := httpcontract.CanonicalSpillLedger(ctx); ledger != nil {
		spillSession = spill.NewSession(ledger, spec.Logger())
		defer spillSession.Close()
		ctx = spill.WithReleaseCallback(ctx, spillSession.Close)
	}
	// Two-tier decode admission (#3126): with the concrete limiter, the
	// active-slot queue wait happens BEFORE any body is read or retained, so
	// queued requests hold only headers/socket (kernel-buffered body is
	// backpressure) and burn no inflight-byte budget while waiting. Bytes are
	// charged fail-fast after the slot is granted — during the retained read
	// on the proven-capture path, or by TryRetain below on the legacy path.
	// Other DecodeAdmission values keep the legacy fail-fast TryAdmit after
	// the body read (weight semantics unchanged).
	var limiter *decodeqos.Limiter
	if l, ok := spec.DecodeAdmission.(*decodeqos.Limiter); ok && l != nil {
		limiter = l
	}
	var releaseCount, releaseBytes func()
	releaseDecodeSlot := func() {
		if releaseCount == nil {
			return
		}
		if releaseBytes != nil {
			releaseBytes()
			releaseBytes = nil
		}
		release := releaseCount
		releaseCount = nil
		release()
	}
	defer releaseDecodeSlot()
	if limiter != nil {
		release, aerr := limiter.Acquire(ctx, 0)
		if aerr != nil {
			rejectAdmission(ctx, spec, w, decodeqos.Decide(false, aerr))
			return
		}
		releaseCount = release
		if raw.limiter != nil {
			// Proven-capture path: retained bytes are charged during the
			// read and owned by raw, not by a TryRetain release. Bind
			// raw.close into the bytes slot so releaseDecodeSlot uncharges
			// bytes before the count token on every path (Guard success,
			// decode error/panic, and every early return). A waiter woken
			// by the count release therefore sees the freed byte budget
			// instead of failing its first retain against a charge that
			// is about to be returned. raw.close is idempotent, so the
			// deferred close and the post-Emit close become no-ops.
			releaseBytes = raw.close
		}
	}
	if spillSession != nil {
		capture, err = captureCanonical(ctx, w, r, limits.MaxBytes, spillSession, spec.SpillFields, &raw, history)
	} else {
		body, err = raw.readRequest(w, r, limits.MaxBytes)
	}
	if err != nil {
		if reqbody.TooLarge(err) {
			spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteBodyTooLarge(w))
			return
		}
		if rejectRetainedAdmission(ctx, spec, w, err) {
			return
		}
		if spillSession != nil && ctx.Err() != nil {
			spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WritePreflightCanceled(w))
			return
		}
		spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteReadBodyFailed(w))
		return
	}
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		ct = "application/octet-stream"
	}

	var decoded *Decoded
	var releaseDecoded func()
	defer func() {
		if releaseDecoded != nil {
			releaseDecoded()
		}
	}()
	if spec.Exec == nil {
		spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteExecutorNotConfigured(w))
		return
	}
	resolved := resolvePreAdmissionRoute(spec, r.Header, pm)
	var preflightErr error
	var modelSpan jsonshape.Span
	var modelSpanOK, carrierValid, bodyValidated bool
	trackModel := spec.RouteFromBodyModel && resolved.Selector == "" && pm.Model == ""
	// Decode evidence needs the scanned model span whenever the body carries
	// the model, even when a header already resolved the route; routing
	// itself keeps the narrower trackModel gate below.
	trackedModelSpan := spec.RouteFromBodyModel && pm.Model == ""
	if capture != nil {
		preflightErr = capture.scanErr
		carrierValid = capture.carrierValid
	} else {
		modelSpan, modelSpanOK, carrierValid, preflightErr = preflightBody(ctx, body, limits, trackedModelSpan)
		// Evidence, not a heuristic: this branch scanned the exact bytes decode
		// reads, so a successful scan is syntax proof for Body. The capture
		// branch may hand decode a rewritten body and claims nothing.
		bodyValidated = preflightErr == nil
	}
	if preflightErr != nil {
		if jsonguard.Classify(preflightErr) == jsonguard.KindCanceled {
			spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WritePreflightCanceled(w))
			return
		}
		spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteInvalidJSON(w))
		return
	}
	weight := int64(len(body))
	if capture != nil {
		weight = capture.size
	}
	if raw.limiter != nil {
		weight = 0
	}
	var releaseDecode func()
	if limiter != nil {
		if raw.limiter == nil {
			// Legacy unproven-capture path: the body was read uncharged, so
			// charge its bytes fail-fast now. Semantics preserved: an
			// overweight or byte-saturated request rejects 429 exactly as
			// the former single weighted TryAdmit did; the count slot is
			// returned by the deferred releaseDecodeSlot.
			release, ok, berr := limiter.TryRetain(ctx, weight)
			if d := decodeqos.Decide(ok, berr); d.Status != 0 {
				if !ok && berr == nil {
					limiter.RecordSaturatedReject()
				}
				rejectAdmission(ctx, spec, w, d)
				return
			}
			releaseBytes = release
		}
		releaseDecode = releaseDecodeSlot
	} else {
		release, ok, aerr := decodeqos.TryAdmit(ctx, spec.DecodeAdmission, weight)
		if d := decodeqos.Decide(ok, aerr); d.Status != 0 {
			rejectAdmission(ctx, spec, w, d)
			return
		}
		releaseDecode = release
	}
	err = decodeqos.Guard(releaseDecode, func() error {
		preAdmission := resolved
		// Materialize the scanned model value once, before any compact
		// rewrite or prefix projection can move the members it was recorded
		// against; routing and decode evidence share this single read. The
		// buffered branch borrows the immutable body slice; the capture
		// branch copies the recorded extent out, bounded like requestModel.
		var modelRaw []byte
		var modelRawKnown bool
		if trackedModelSpan {
			if capture != nil {
				if raw, known := capture.scannedModelRaw(ctx); known && int64(len(raw)) <= retainedBodyChunk {
					modelRawKnown = true
					if raw != nil {
						modelRaw = append([]byte(nil), raw...)
					}
				}
			} else if preflightErr == nil {
				modelRawKnown = true
				if modelSpanOK {
					if modelSpan.Offset < 0 || modelSpan.Length <= 0 || modelSpan.Offset+modelSpan.Length > int64(len(body)) {
						modelRawKnown = false
					} else {
						modelRaw = body[modelSpan.Offset : modelSpan.Offset+modelSpan.Length : modelSpan.Offset+modelSpan.Length]
					}
				}
			}
		}
		model := bodyModel{}
		if trackModel && spec.ResolveBodyRoute == nil {
			if modelRawKnown {
				model = modelFromRawValue(modelRaw)
			} else if capture != nil {
				model = capture.requestModel(ctx)
			} else {
				model = modelFromSpan(body, modelSpan, modelSpanOK)
			}
		}
		decode := func(payload []byte) (*Decoded, error) {
			resolved = resolveDecodeRoute(ctx, spec, preAdmission, pm, payload, model)
			if releaseDecoded != nil {
				release := releaseDecoded
				releaseDecoded = nil
				release()
			}
			out, err := spec.Decode(DecodeContext{
				Ctx:              ctx,
				Body:             payload,
				RouteSelector:    resolved.Selector,
				Headers:          r.Header,
				Path:             pm,
				URLPath:          r.URL.Path,
				AnthropicVersion: strings.TrimSpace(r.Header.Get("anthropic-version")),
				carrierScanned:   true,
				carrierValid:     carrierValid,
				bodyValidated:    bodyValidated,
				modelRaw:         modelRaw,
				modelRawKnown:    modelRawKnown,
			})
			if out != nil && spec.ReleaseDecoded != nil {
				releaseDecoded = func() { spec.ReleaseDecoded(ctx, out) }
			}
			return out, err
		}
		var derr error
		if capture != nil {
			compact := pm.SpillDecodeMaxBytes <= 0 || capture.size <= pm.SpillDecodeMaxBytes
			var handled bool
			if history != nil {
				decoded, body, handled, derr = decodePrefixCaptured(ctx, spillSession, capture, &raw, spec.TrafficPorts.EmitIsNoop(), func(src *prefixDecodeSource) (*Decoded, error) {
					routeBody := src.body
					if routeBody == nil && (spec.ResolveBodyRoute != nil || !model.ok) {
						var loadErr error
						if routeBody, loadErr = src.full(ctx); loadErr != nil {
							return nil, loadErr
						}
					}
					resolved = resolveDecodeRoute(ctx, spec, preAdmission, pm, routeBody, model)
					bound, result, err := reuse.decode(ctx, spec.PrefixReuse, spec.PrefixCodec, DecodeContext{Ctx: ctx, RouteSelector: resolved.Selector, Headers: r.Header, Path: pm, URLPath: r.URL.Path, carrierScanned: true, carrierValid: carrierValid, modelRaw: modelRaw, modelRawKnown: modelRawKnown}, resolved, capture, src)
					ctx = bound
					return result, err
				})
			}
			if !handled {
				if history != nil && reuse.decision == prefixreuse.DecodeUnavailable {
					reuse.decision = history.fallback
				}
				decoded, body, derr = decodeCaptured(ctx, spillSession, capture, &raw, spec.TrafficPorts.EmitIsNoop(), compact, decode)
			}
			capturedBytes = int(capture.size)
			capture = nil
		} else {
			decoded, derr = decode(body)
		}
		return derr
	})
	if err != nil {
		if spillSession != nil && rejectRetainedAdmission(ctx, spec, w, err) {
			return
		}
		if spillSession != nil && ctx.Err() != nil {
			spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WritePreflightCanceled(w))
			return
		}
		log := spec.Logger()
		diag.LogError(ctx, log, "decode request failed", diag.AttrOpts{}, err, slog.String("detail", diag.TruncErrDetail(err, 512)))
		streamdebug.LogDecodeFailure(ctx, log, spec.FrontendID, body, err)
		if writer, ok := spec.Wire.(DecodeErrorWriter); ok {
			spec.logWriteJSONErr(ctx, "write error json failed", writer.WriteDecodeError(w, err))
		} else {
			spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteInvalidJSON(w))
		}
		return
	}
	if decoded != nil && decoded.Call != nil {
		hdrs := spec.HTTPHeaders.OrDefault()
		sessionwire.ApplyAuthoritativeHeadersNamed(&decoded.Call.Session, r.Header, hdrs.SessionID, hdrs.ResumeToken)
	}
	if decoded == nil {
		spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteInvalidRequest(w))
		return
	}
	if spec.AfterDecode != nil {
		// A hook may rely on locally valid input: a parent-referencing suffix
		// defers its orphan check to the hook that assembles the parent, and
		// every other call is validated in full by ValidateForAssembly.
		if rejectInvalidCall(ctx, spec, w, decoded.Call, aipapi.Call.ValidateForAssembly) {
			return
		}
		if err := spec.AfterDecode(ctx, decoded); err != nil {
			writeHookError(ctx, spec, w, err)
			return
		}
	}
	call := decoded.Call
	if rejectInvalidCall(ctx, spec, w, call, aipapi.Call.Validate) {
		return
	}
	ctx = bindDecodedRoute(ctx, decoded, resolved)
	if decoded.NativeSessionHint.Valid() {
		ctx = affinity.WithNativeHint(ctx, decoded.NativeSessionHint)
	}

	traceID := diag.RequestCallID(call.ID)
	if strings.TrimSpace(call.ID) == "" {
		call.ID = traceID
	}
	ctx = diag.EnsureCallDiag(ctx, traceID, strings.TrimSpace(call.Session.ALegID))
	spec.TrafficPorts.Emit(ctx, traffic.LegCTP, traffic.CaptureMeta{
		TraceID:   traceID,
		SessionID: call.Session.CorrelationID(),
	}, "http", ct, body)
	bodyBytes := len(body)
	if spillSession != nil {
		bodyBytes = capturedBytes
	}
	body = nil
	raw.close()

	stream := decoded.Stream
	if pm.Model != "" {
		stream = pm.Stream
		decoded.Stream = stream
	}

	streamdebug.LogCall(ctx, spec.Log, spec.FrontendID, call, stream, bodyBytes, decoded.RouteSelector)
	executeStart := time.Now()
	es, err := spec.execute(ctx, w, call, stream, decoded.DirectiveSourceMappingComplete)
	if err != nil {
		if spec.OnExecuteError != nil {
			spec.OnExecuteError(ctx, decoded, err)
		}
		out := classifyExecute(spec, err)
		if execerr.ShouldLogExecuteError(out) {
			diag.LogError(ctx, spec.Logger(), "execute failed", diag.AttrOpts{CallID: call.ID}, out.Err)
		}
		spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteExecuteError(w, out))
		return
	}
	owned := es
	releaseStream := func() {
		if owned != nil {
			closing := owned
			owned = nil
			spec.disposeOwnedStream(ctx, "pre-encode stream close failed", "pre-encode stream close panicked", closing.Close)
		}
	}
	defer releaseStream()
	if spec.WrapStream != nil {
		es, err = spec.WrapStream(ctx, decoded, es)
		if err != nil {
			releaseStream()
			if spec.OnExecuteError != nil {
				spec.OnExecuteError(ctx, decoded, err)
			}
			out := classifyExecute(spec, err)
			spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteExecuteError(w, out))
			return
		}
	}
	owned = es
	streamdebug.LogExecuteOpened(ctx, spec.Log, spec.FrontendID, call, executeStart)

	ctx = diag.EnsureCallDiag(ctx, traceID, call.Session.ALegID)
	es = streamdebug.Wrap(ctx, spec.Log, spec.FrontendID, call, es, executeStart)

	owned = es
	opts := spec.BuildEncodeOpts(decoded)
	owned = nil
	if stream {
		if err := spec.WriteStream(ctx, w, call, es, opts); err != nil {
			diag.LogError(ctx, spec.Logger(), "stream encode failed", diag.AttrOpts{CallID: call.ID}, err)
			return
		}
		reuse.publish(ctx)
		return
	}
	if err := spec.WriteNonStream(ctx, w, call, ObserveIngressAcceptance(ctx, es), opts); err != nil {
		// Non-streaming encoders Collect the canonical stream before writing
		// headers, so classified execution failures from Recv can still use
		// their HTTP error shape. Unclassified encode failures retain the static 500.
		switch out := classifyExecute(spec, err); out.Kind {
		case execerr.KindClientReject, execerr.KindPreviousResponseNotFound, execerr.KindBackendUnavailable, execerr.KindBackendRateLimited, execerr.KindOperatorTerminated, execerr.KindLimitDenied, execerr.KindPolicyDenied:
			spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteExecuteError(w, out))
		default:
			diag.LogError(ctx, spec.Logger(), "non-stream encode failed", diag.AttrOpts{CallID: call.ID}, err)
			spec.logWriteJSONErr(ctx, "write error json failed", spec.Wire.WriteEncodeFailed(w))
		}
		return
	}
	reuse.publish(ctx)
}

func isRequestCompressed(r *http.Request) bool {
	for _, h := range r.Header.Values("Content-Encoding") {
		for part := range strings.SplitSeq(h, ",") {
			p := strings.TrimSpace(part)
			if p != "" && !strings.EqualFold(p, "identity") {
				return true
			}
		}
	}
	return false
}
