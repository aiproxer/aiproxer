package openresponses

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"

	coreauth "github.com/aiproxer/aiproxer/internal/core/auth"
	"github.com/aiproxer/aiproxer/internal/core/frontendid"
	"github.com/aiproxer/aiproxer/internal/core/jsonshape"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usagelimit"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/execerr"
	"github.com/aiproxer/aiproxer/internal/plugins/frontends/frontendpipe"
	proto "github.com/aiproxer/aiproxer/internal/plugins/protocols/openresponses"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
)

// SessionRunnerConfig supplies the Task 6.2/6.3 turn-execution dependencies. The
// runner reuses the exact same injected executor and protocol state machine as
// the HTTP/SSE handler; connection-local continuation state lives on the session.
type SessionRunnerConfig struct {
	// Executor is the canonical event-stream executor shared with the HTTP
	// frontend. A nil executor makes every accepted turn fail with a classified
	// operation_not_implemented error without killing the connection.
	Executor ExecutorView
	// DefaultRouteSelector and RoutePrefixes mirror the HTTP decode options so a
	// WebSocket turn resolves its canonical route the same way a POST does.
	DefaultRouteSelector string
	RoutePrefixes        []string
	// MaxMessageBytes bounds one turn envelope during decode. Zero uses the
	// protocol request limit, which also bounds the transport read.
	MaxMessageBytes int64
	// ProtocolLimits bounds the shared OpenResponses request codec.
	ProtocolLimits proto.Limits
	// ResponseIDSource and ResponseClock are proxy-owned envelope metadata shared
	// with the non-streaming/SSE handlers.
	ResponseIDSource ResponseIDSource
	ResponseClock    ResponseClock
	// MaterializeBounds bound parent-chain reconstruction for a continued turn.
	// Zero uses the contract defaults.
	MaterializeBounds aipcont.Bounds
	// RecorderFactory is the narrow seam for incremental terminal recording into
	// the connection-local store. A nil factory uses the standard core recorder.
	RecorderFactory ContinuationRecorderFactory
}

// SessionRunner implements WSSessionRunner: it processes each client text frame
// as a strict response.create envelope and executes accepted turns sequentially
// on the session pump goroutine. At most one turn is in flight; the transport
// queue is bounded by the session's max_queued_turns, and every write happens
// on the pump goroutine so data writes never race the pinger's control frames.
type SessionRunner struct {
	cfg SessionRunnerConfig
}

// NewSessionRunner constructs a turn runner for one frontend instance. The
// runner is stateless across sessions and safe to share between connections.
func NewSessionRunner(cfg SessionRunnerConfig) *SessionRunner {
	return &SessionRunner{cfg: cfg}
}

var _ WSSessionRunner = (*SessionRunner)(nil)

// wsTurnError is a classified WebSocket turn error. Turn-level errors are
// written as a JSON error envelope and keep the connection alive; only transport
// failures (write errors, context cancellation) terminate the session.
type wsTurnError struct {
	status  int
	code    string
	message string
	param   string
}

func (t *wsTurnError) Error() string {
	if t == nil {
		return ""
	}
	return t.message
}

func (t *wsTurnError) envelope() wsWireErrorEnvelope {
	return wsWireErrorEnvelope{
		Type:   "error",
		Status: t.status,
		Error: wsWireErrorBody{
			Code:    t.code,
			Message: t.message,
			Param:   t.param,
		},
	}
}

// HandleMessage processes one client text frame. It returns nil for handled
// turns (including classified turn errors) and returns an error only for fatal
// conditions that must terminate the session: a dead peer or a canceled session.
func (r *SessionRunner) HandleMessage(ctx context.Context, s *WSSession, data []byte) error {
	if coreauth.BlockedAdmission(ctx) {
		// The refusal precedes decode, but a denied turn is still a 4xx failure of a
		// continuation: the referenced local parent must be evicted like every other
		// classified rejection. Only the parent reference is read from the frame; no
		// other decode, continuation lookup, or executor work happens.
		evictWSContinuationParent(s.LocalStore(), s.ContinuationScope(), wsRejectedParentID(s, data))
		return s.WriteJSON((&wsTurnError{status: http.StatusForbidden, code: "forbidden", message: "Access denied"}).envelope())
	}
	if admit := httpcontract.IngressAdmissionFromContext(ctx); admit != nil {
		receipt, err := admit(ctx, usagelimit.IngressInference)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			parentID := wsRejectedParentID(s, data)
			return r.failClassified(s, s.LocalStore(), s.ContinuationScope(), parentID, executeTurnError(execerr.ClassifyExecute(err)))
		}
		if receipt.Release != nil {
			defer receipt.Release()
		}
		ctx = httpcontract.WithIngressAcceptance(ctx, receipt.Accept)
	}
	decoded, terr := decodeWSCreateEnvelope(ctx, data, wsTurnDecodeOptions{
		DefaultRouteSelector: r.cfg.DefaultRouteSelector,
		RoutePrefixes:        r.cfg.RoutePrefixes,
		MaxMessageBytes:      r.cfg.MaxMessageBytes,
		Limits:               r.cfg.ProtocolLimits,
	})
	if terr != nil {
		// A classified 4xx/5xx turn failure evicts the referenced local parent so
		// the same ID cannot be reused after a failed continuation attempt.
		evictWSParentIfReferenced(s, decoded)
		return s.WriteJSON(terr.envelope())
	}
	if decoded.spill != nil {
		defer func() { _ = decoded.spill.Close() }()
	}
	if isNilExecutor(r.cfg.Executor) {
		// A disabled executor is still a classified turn failure. Evict a
		// referenced local parent before writing the envelope so a failed
		// continuation cannot be replayed.
		evictWSParentIfReferenced(s, decoded)
		return s.WriteJSON((&wsTurnError{
			status:  http.StatusNotImplemented,
			code:    "operation_not_implemented",
			message: "OpenResponses responses is not enabled",
		}).envelope())
	}
	return r.executeTurn(ctx, s, decoded)
}

func wsRejectedParentID(s *WSSession, data []byte) aipcont.ResponseID {
	if s.LocalStore() == nil {
		return ""
	}
	return aipcont.ResponseID(wsPreviousResponseIDFromFrame(data))
}

// wsPreviousResponseIDFromFrame reads only the continuation reference from a raw
// turn frame. A frame that is not a strict JSON object carries no usable
// reference, so it never evicts a parent.
func wsPreviousResponseIDFromFrame(data []byte) string {
	data = bytes.TrimLeft(data, " \t\r\n")
	if len(data) == 0 || data[0] != '{' {
		return ""
	}
	seen := make(map[string]struct{})
	var ref wsParentReference
	var selected bool
	scanner := jsonshape.NewRawValueScanner(
		// parseWSTurnObject applies encoding/json's nesting limit per field value.
		jsonshape.WithDepthLimit(10_001),
		jsonshape.WithTopLevelKeySpans(),
		jsonshape.WithEventHandler(jsonshape.EventHandlerFunc(func(event jsonshape.Event) error {
			switch {
			case event.Type == jsonshape.EventKey && event.Depth == 1:
				// Match the strict turn parser's decoded names, including escaped
				// keys and encoding/json's replacement of invalid UTF-8.
				var key string
				if err := jsoncodec.UnmarshalValidated(data[event.Offset:event.Offset+event.Length], &key); err != nil {
					return err
				}
				if _, duplicate := seen[key]; duplicate {
					return errors.New("duplicate turn field")
				}
				seen[key] = struct{}{}
				selected = key == "previous_response_id"
			case event.Type == jsonshape.EventObjectStart || event.Type == jsonshape.EventArrayStart:
				selected = false
			}
			return nil
		})),
		jsonshape.WithStringWriterResolver(func(jsonshape.StringContext) (io.Writer, error) {
			if selected {
				selected = false
				return &ref, nil
			}
			return nil, nil
		}),
	)
	if err := scanner.Feed(data); err != nil {
		return ""
	}
	if _, err := scanner.Finish(); err != nil {
		return ""
	}
	parent := string(ref.value[:ref.end])
	if !utf8.ValidString(parent) {
		// Like encoding/json, replace each invalid UTF-8 byte with RuneError.
		parent = string([]rune(parent))
	}
	if len(parent) > aipcont.MaxResponseIDLength {
		return ""
	}
	return parent
}

// wsParentReference bounds the decoded, trimmed ID without allocating for
// arbitrary surrounding whitespace. size saturates just past the ID limit so
// excess trailing whitespace is allowed, but an overlong ID cannot be truncated
// into a reference to another record.
type wsParentReference struct {
	value [aipcont.MaxResponseIDLength]byte
	size  int
	end   int
}

func (r *wsParentReference) Write(p []byte) (int, error) {
	n := len(p)
	if r.size == 0 {
		p = bytes.TrimLeftFunc(p, unicode.IsSpace)
	}
	if end := len(bytes.TrimRightFunc(p, unicode.IsSpace)); end > 0 {
		if end > len(r.value)-r.size {
			return 0, errors.New("previous response id exceeds limit")
		}
		r.end = r.size + end
	}
	if r.size < len(r.value) {
		copy(r.value[r.size:], p)
	}
	r.size += min(len(p), len(r.value)+1-r.size)
	return n, nil
}

// wsPreviousResponseIDFromFields reads the continuation reference out of an
// already-parsed turn object.
func wsPreviousResponseIDFromFields(fields map[string]jsoncodec.RawMessage) string {
	raw, ok := fields["previous_response_id"]
	if !ok || !isPresentNonNullJSON(raw) {
		return ""
	}
	var previous string
	if err := jsoncodec.UnmarshalValidated(raw, &previous); err != nil {
		return ""
	}
	return strings.TrimSpace(previous)
}

// evictWSParentIfReferenced deletes the local parent referenced by a rejected
// turn. A malformed frame cannot carry a usable ID; a classified rejection that
// did reference one must evict it.
func evictWSParentIfReferenced(s *WSSession, decoded *DecodedCreate) {
	if decoded == nil || decoded.PreviousResponseID == "" {
		return
	}
	evictWSContinuationParent(s.LocalStore(), s.ContinuationScope(), aipcont.ResponseID(decoded.PreviousResponseID))
}

// isNilExecutor reports whether an ExecutorView holds no callable implementation,
// including an interface wrapping a typed nil pointer.
func isNilExecutor(e ExecutorView) bool {
	if e == nil {
		return true
	}
	rv := reflect.ValueOf(e)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map, reflect.Chan, reflect.Func:
		return rv.IsNil()
	}
	return false
}

// executeTurn runs one accepted turn to its terminal event and writes the same
// protocol StreamEvent JSON objects the SSE transport writes, without SSE
// framing and without [DONE]. Cancellation propagates to the executor when the
// peer closes or the session context is canceled.
//
// Connection-local continuation (Task 6.3) resolves previous_response_id from
// the session's local store before any executor work, records the completed
// turn under its proxy response ID, and evicts a referenced parent only after a
// classified 4xx/5xx-equivalent failure. Disconnect, cancellation, and transport
// failures never evict a parent.
func (r *SessionRunner) executeTurn(ctx context.Context, s *WSSession, decoded *DecodedCreate) error {
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The authenticated handshake is the authority source for every turn on
	// this connection. Carry only its trusted submission projection into the
	// executor; request metadata and continuation payloads never become
	// submission identity. Clone-before-context keeps the session-owned
	// decision immutable across sequential turns.
	turnCtx = contextWithAuthDecision(turnCtx, s.Auth())
	turnCtx = frontendid.With(turnCtx, ID)

	localStore := s.LocalStore()
	scope := s.ContinuationScope()
	parentID := aipcont.ResponseID(decoded.PreviousResponseID)

	// Compaction output is a new chain base: it must never be appended to a
	// prior parent. Combining a compaction item with previous_response_id is a
	// classified continuation failure.
	if decoded.PreviousResponseID != "" && hasCompactionInput(decoded.Call) {
		return r.failClassified(s, localStore, scope, parentID, &wsTurnError{
			status:  http.StatusBadRequest,
			code:    "invalid_request",
			message: "compaction input cannot reference a previous response; start a new chain",
			param:   "previous_response_id",
		})
	}

	recorderFactory := ContinuationRecorderFactory(connectionContinuationRecorderFactory{})
	if r.cfg.RecorderFactory != nil {
		recorderFactory = r.cfg.RecorderFactory
	}
	state, err := prepareCreateTurnState(turnCtx, decoded, createStateConfig{
		store:               localStore,
		scope:               s.ContinuationScope(),
		bounds:              r.materializeBounds(),
		policy:              aipcont.StoragePolicy{Mode: aipcont.PersistenceConnection, Limits: aipcont.DefaultStorageLimits()},
		responseIDSource:    r.cfg.ResponseIDSource,
		recorderFactory:     recorderFactory,
		continuationFailure: wsContinuationFailure,
	})
	if err != nil {
		if turnCtx.Err() != nil {
			return turnCtx.Err()
		}
		return r.failClassified(s, localStore, scope, parentID, wsTurnErrorFrom(err))
	}
	localStore = state.store
	scope = state.scope
	parentID = aipcont.ResponseID(decoded.PreviousResponseID)

	execCall := *decoded.Call
	origin := decoded.RouteOrigin
	// The turn's route origin travels with the turn: the executor consults the
	// generation's frozen model binding only for a turn whose route the proxy
	// chose itself.
	turnCtx = routing.WithRouteOrigin(turnCtx, origin)
	if state.continuationConstraint != nil {
		turnCtx = routing.WithContinuationConstraint(turnCtx, state.continuationConstraint)
	}
	if state.surface != nil {
		turnCtx = routing.WithContinuationSurfaceObserver(turnCtx, routing.ContinuationSurfaceObserver(state.surface.ObserveContinuationSurface))
	}
	turnCtx = decoded.registryModelRoute.BindRegistryModel(turnCtx)
	if origin.IsDefaultRoute() {
		turnCtx = routing.WithModelFallback(turnCtx, decoded.ModelFallback)
	}

	clock := r.cfg.ResponseClock
	if clock == nil {
		clock = systemResponseClock{}
	}
	storeFalse := false
	sm := proto.NewStateMachine(proto.EnvelopeMetadata{
		ResponseID:         state.responseID,
		PreviousResponseID: parentID.String(),
		CreatedAt:          clock.Now(),
		Model:              decoded.Model,
		Store:              &storeFalse,
	}, execCall.Options, effectiveProtocolLimits(r.cfg.ProtocolLimits))

	stream, err := policydecision.ExecuteWithDirectiveIngress(turnCtx, r.cfg.Executor, &execCall, decoded.DirectiveSourceMappingComplete && parentID == "")
	if err != nil {
		if turnCtx.Err() != nil {
			return turnCtx.Err()
		}
		outcome := execerr.ClassifyExecute(err)
		if outcome.Kind == execerr.KindOperatorTerminated || outcome.Kind == execerr.KindLimitDenied || outcome.Kind == execerr.KindModelNotFound || outcome.Kind == execerr.KindPreviousResponseNotFound {
			return r.failClassified(s, localStore, scope, parentID, executeTurnError(outcome))
		}
		return r.failClassified(s, localStore, scope, parentID, turnError(http.StatusBadGateway, "backend_error", "Backend execution failed", ""))
	}
	if stream == nil {
		return r.failClassified(s, localStore, scope, parentID, turnError(http.StatusBadGateway, "backend_error", "Backend execution failed", ""))
	}
	// Enforce the allowed_tools hard constraint and attach the shared terminal
	// recorder before any WebSocket turn output.
	stream = observeCreateStream(&execCall, state, stream)
	defer func() { _ = stream.Close() }()

	stream = frontendpipe.ObserveIngressAcceptance(turnCtx, stream)
	committed := false
	_, err = driveStateMachine(turnCtx, stream, sm, driveOptions{
		limits:         streamingDriveLimits(),
		stopOnTerminal: true,
		sanitizeError:  true,
	}, func(_ aipapi.Event, events []proto.StreamEvent) error {
		if writeErr := r.writeStreamEvents(s, events); writeErr != nil {
			return fmt.Errorf("%w: %w", errDriveSessionWrite, writeErr)
		}
		// Commitment follows a successful SM step, including zero wire events
		// (response.started may not emit frames). Empty-event gating would
		// misclassify post-start stream faults as pre-output classified errors.
		committed = true
		return nil
	})
	if err == nil {
		if sm.Status() == "failed" {
			evictWSContinuationParent(localStore, scope, parentID)
		}
		return nil
	}
	if errors.Is(err, errDriveSessionWrite) {
		return err
	}
	if turnCtx.Err() != nil {
		return turnCtx.Err()
	}
	if committed {
		return r.failTerminal(s, localStore, scope, parentID, sm, err)
	}
	outcome := execerr.ClassifyExecute(err)
	if outcome.Kind == execerr.KindOperatorTerminated {
		return r.failClassified(s, localStore, scope, parentID, executeTurnError(outcome))
	}
	if errors.Is(err, io.EOF) || errors.Is(err, errDriveInvalidEnvelope) || errors.Is(err, errDriveTooManyEvents) {
		return r.failClassified(s, localStore, scope, parentID, turnError(http.StatusBadGateway, "backend_error", "Backend execution failed", ""))
	}
	var seq *proto.SequenceError
	if errors.As(err, &seq) || errors.Is(err, proto.ErrSequenceViolation) ||
		errors.Is(err, proto.ErrDuplicateTerminal) || errors.Is(err, proto.ErrOutputAfterTerminal) ||
		errors.Is(err, proto.ErrMismatchedID) || errors.Is(err, proto.ErrInvalidLifecycleState) {
		return r.failClassified(s, localStore, scope, parentID, wsTurnErrorFromProtoErr(err))
	}
	if outcome.Kind == execerr.KindLimitDenied {
		return r.failClassified(s, localStore, scope, parentID, executeTurnError(outcome))
	}
	return r.failClassified(s, localStore, scope, parentID, turnError(http.StatusBadGateway, "backend_error", "Backend execution failed", ""))
}

// materializeBounds returns the configured continuation traversal bounds, falling
// back to the contract defaults when the runner carries none.
func (r *SessionRunner) materializeBounds() aipcont.Bounds {
	if r.cfg.MaterializeBounds.MaxChainDepth > 0 || r.cfg.MaterializeBounds.MaxMaterializedBytes > 0 || r.cfg.MaterializeBounds.MaxMaterializedItems > 0 {
		return r.cfg.MaterializeBounds
	}
	return aipcont.DefaultBounds()
}

func wsContinuationFailure(err error) error {
	switch {
	case errors.Is(err, aipcont.ErrStorageFailure):
		return turnError(http.StatusInternalServerError, "storage_error", "Continuation storage is unavailable", "")
	case errors.Is(err, aipcont.ErrChainDepthExceeded):
		return turnError(http.StatusBadRequest, "invalid_request", "Continuation chain depth exceeded", "")
	case errors.Is(err, aipcont.ErrStorageLimitExceeded),
		errors.Is(err, aipcont.ErrMaterializedSizeExceeded),
		errors.Is(err, aipcont.ErrMaterializedItemsExceeded):
		return turnError(http.StatusBadRequest, "invalid_request", "Continuation storage limit exceeded", "")
	default:
		return turnError(http.StatusBadRequest, execerr.PreviousResponseNotFoundCode, execerr.PreviousResponseNotFoundMessage, execerr.PreviousResponseNotFoundParam)
	}
}

func wsTurnErrorFrom(err error) *wsTurnError {
	if terr, ok := errors.AsType[*wsTurnError](err); ok {
		return terr
	}
	if statusErr, ok := errors.AsType[*frontendpipe.StatusError](err); ok {
		return &wsTurnError{status: statusErr.HTTPStatus(), code: statusErr.Code, message: statusErr.Message}
	}
	return turnError(http.StatusBadGateway, "backend_error", "Backend execution failed", "")
}

// hasCompactionInput reports whether the turn's ordered input carries a
// compaction item, i.e. a compacted window intended as a new chain base.
func hasCompactionInput(call *aipapi.Call) bool {
	if call == nil {
		return false
	}
	for i := range call.Items {
		if call.Items[i].Kind == aipapi.ItemKindCompaction && call.Items[i].Compaction != nil {
			return true
		}
	}
	return false
}

// failClassified writes a classified 4xx/5xx turn error and, when the turn
// referenced a local parent, evicts that parent. This is the only eviction path
// alongside failTerminal; transport/cancellation failures never reach it.
func (r *SessionRunner) failClassified(s *WSSession, store aipcont.Store, scope aipcont.Scope, parentID aipcont.ResponseID, terr *wsTurnError) error {
	evictWSContinuationParent(store, scope, parentID)
	return r.writeTurnClassifiedError(s, terr)
}

// failTerminal drives a post-output failure through the shared state machine and
// evicts a referenced parent exactly like a classified pre-output failure.
func (r *SessionRunner) failTerminal(s *WSSession, store aipcont.Store, scope aipcont.Scope, parentID aipcont.ResponseID, sm *proto.StateMachine, cause error) error {
	evictWSContinuationParent(store, scope, parentID)
	return r.emitTerminalFailure(s, sm, cause)
}

func executeTurnError(out execerr.Outcome) *wsTurnError {
	status, _, code, message := mapExecuteOutcome(out)
	terr := &wsTurnError{status: status, code: code, message: message}
	if out.Kind == execerr.KindModelNotFound {
		terr.param = "model"
	}
	if out.Kind == execerr.KindPreviousResponseNotFound {
		terr.param = execerr.PreviousResponseNotFoundParam
	}
	return terr
}

func turnError(status int, code, message, param string) *wsTurnError {
	return &wsTurnError{status: status, code: code, message: message, param: param}
}

// writeStreamEvents marshals each protocol StreamEvent into its own plain JSON
// text frame. Data writes stay on the session pump goroutine; the pinger only
// issues control frames, which the WebSocket library allows concurrently.
func (r *SessionRunner) writeStreamEvents(s *WSSession, events []proto.StreamEvent) error {
	for i := range events {
		b, err := proto.MarshalStreamEvent(events[i])
		if err != nil {
			return err
		}
		if err := s.WriteText(b); err != nil {
			return err
		}
	}
	return nil
}

// emitTerminalFailure drives a classified failure through the shared state
// machine so the connection receives the same response.failed terminal (and
// response resource) the SSE transport produces after commitment. Terminal
// ownership stays with the state machine: a failure after a terminal writes
// nothing.
func (r *SessionRunner) emitTerminalFailure(s *WSSession, sm *proto.StateMachine, cause error) error {
	if sm.State() == proto.StateTerminal {
		return nil
	}
	events, err := streamFailureEvents(sm, cause)
	if err != nil {
		return err
	}
	return r.writeStreamEvents(s, events)
}

func (r *SessionRunner) writeTurnClassifiedError(s *WSSession, terr *wsTurnError) error {
	if terr == nil {
		return nil
	}
	return s.WriteJSON(terr.envelope())
}

// wsTurnDecodeOptions is the auth-free decode configuration for a WebSocket turn.
type wsTurnDecodeOptions struct {
	DefaultRouteSelector string
	RoutePrefixes        []string
	MaxMessageBytes      int64
	Limits               proto.Limits
}

// decodeWSCreateEnvelope parses a response.create text frame using the same
// canonical request semantics as the HTTP decode path:
//   - the frame must be a strict JSON object with type "response.create";
//   - HTTP-only transport fields (stream, stream_options, background) are rejected;
//   - previous_response_id is accepted for connection-local continuation and may
//     substitute for an absent model (the parent lineage resolves the route);
//   - store:true is rejected (unsupported_parameter) because WebSocket turns are
//     connection-local only; store:false and an omitted store are accepted;
//   - the remaining body decodes through the protocol codec shared with HTTP.
func decodeWSCreateEnvelope(ctx context.Context, data []byte, opts wsTurnDecodeOptions) (decoded *DecodedCreate, terr *wsTurnError) {
	var previousResponseID string
	defer func() {
		if terr != nil && decoded == nil && previousResponseID != "" {
			decoded = &DecodedCreate{PreviousResponseID: previousResponseID}
		}
	}()

	maxBytes := opts.MaxMessageBytes
	if maxBytes <= 0 {
		maxBytes = proto.MaxRequestBytes
	}

	if limit := opts.Limits.MaxRequestSizeBytes; limit > 0 {
		maxBytes = min(maxBytes, int64(limit))
	}

	fields, carrierValid, err := parseWSTurnObject(data)
	if err != nil {
		return nil, &wsTurnError{
			status:  http.StatusBadRequest,
			code:    "invalid_request",
			message: "turn must be a valid JSON object",
		}
	}
	// Capture the parent reference immediately after the single strict parse so
	// later validation failures can evict it without reparsing the raw frame.
	previousResponseID = wsPreviousResponseIDFromFields(fields)
	if int64(len(data)) > maxBytes {
		return nil, &wsTurnError{
			status:  http.StatusRequestEntityTooLarge,
			code:    "limit_exceeded",
			message: "turn payload exceeds the message size limit",
			param:   "request_size",
		}
	}

	rawType, ok := fields["type"]
	if !ok {
		return nil, &wsTurnError{
			status:  http.StatusBadRequest,
			code:    "invalid_message_type",
			message: "each turn must begin with a response.create envelope",
			param:   "type",
		}
	}
	var turnType string
	if err := jsoncodec.UnmarshalValidated(rawType, &turnType); err != nil || turnType != "response.create" {
		return nil, &wsTurnError{
			status:  http.StatusBadRequest,
			code:    "invalid_message_type",
			message: "unsupported WebSocket message type",
			param:   "type",
		}
	}

	for _, field := range []string{"stream", "stream_options", "background"} {
		if _, ok := fields[field]; ok {
			return nil, &wsTurnError{
				status:  http.StatusBadRequest,
				code:    "field_not_allowed",
				message: fmt.Sprintf("field %q is not allowed on WebSocket requests", field),
				param:   field,
			}
		}
	}

	if raw, ok := fields["store"]; ok && isPresentNonNullJSON(raw) {
		var store bool
		if err := jsoncodec.UnmarshalValidated(raw, &store); err != nil {
			return nil, &wsTurnError{
				status:  http.StatusBadRequest,
				code:    "invalid_request",
				message: "store must be a boolean",
				param:   "store",
			}
		}
		if store {
			return nil, &wsTurnError{
				status:  http.StatusBadRequest,
				code:    "unsupported_parameter",
				message: "store is not supported on WebSocket turns",
				param:   "store",
			}
		}
	}

	delete(fields, "type")
	body, err := jsoncodec.Marshal(fields)
	if err != nil {
		return nil, &wsTurnError{
			status:  http.StatusBadRequest,
			code:    "invalid_request",
			message: "invalid turn payload",
		}
	}

	// The wire limit was applied to the envelope. JSON serialization can expand
	// the stripped body, so the codec uses its actual size for this decode.
	limits := effectiveProtocolLimits(opts.Limits)
	limits.MaxRequestSizeBytes = len(body)
	spill, spillErr := frontendpipe.OpenCanonicalSpillDecode(ctx, body, int64(len(body)), createSpillFields, nil)
	if spillErr != nil {
		return nil, wsTurnErrorFromProtoErr(spillErr)
	}
	keepSpill := false
	defer func() {
		if !keepSpill {
			_ = spill.Close()
		}
	}()
	decodedFrame, err := spill.Decode(ctx, func(payload []byte) (*frontendpipe.Decoded, error) {
		decodedCreate, decodeErr := decodeCreateBody(ctx, payload, DecodeCreateOptions{
			DefaultRouteSelector: opts.DefaultRouteSelector,
			RoutePrefixes:        opts.RoutePrefixes,
			Limits:               limits,
		}, createDecodeWebSocket, true, toolCarrierEvidence{known: true, valid: carrierValid, rawTools: fields["tools"]})
		if decodeErr != nil {
			return nil, decodeErr
		}
		return decodedCreateFrame(decodedCreate), nil
	})
	if err != nil {
		return nil, wsTurnErrorFromProtoErr(err)
	}
	decodedCreate, _ := decodedFrame.Extra.(*DecodedCreate)
	if decodedCreate == nil {
		return nil, turnError(http.StatusBadGateway, "backend_error", "Backend execution failed", "")
	}
	decodedCreate.spill = spill
	keepSpill = true
	return decodedCreate, nil
}

// parseWSTurnObject strict-parses a single JSON object and rejects duplicate
// top-level keys and trailing data, matching the HTTP decode path's strictness.
// carrierValid reports whether the original frame's top-level tools envelope
// is unambiguous (at most one case-folded member, exact spelling) — the same
// fact the HTTP preflight scan records, captured here because the map parse
// and re-marshal that follow would destroy the original evidence.
func parseWSTurnObject(data []byte) (map[string]jsoncodec.RawMessage, bool, error) {
	if len(data) == 0 {
		return nil, false, errors.New("empty turn payload")
	}
	dec := jsoncodec.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, false, err
	}
	delim, ok := tok.(jsoncodec.Delim)
	if !ok || delim != '{' {
		return nil, false, errors.New("turn must be an object")
	}
	fields := make(map[string]jsoncodec.RawMessage)
	toolsCount := 0
	toolsAlias := false
	for dec.More() {
		keyToken, err := dec.Token()
		key, ok := keyToken.(string)
		if err != nil || !ok {
			return nil, false, errors.New("invalid turn field")
		}
		if _, exists := fields[key]; exists {
			return nil, false, fmt.Errorf("duplicate turn field %q", key)
		}
		if strings.EqualFold(key, "tools") {
			toolsCount++
			if key != "tools" {
				toolsAlias = true
			}
		}
		var raw jsoncodec.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, false, fmt.Errorf("invalid turn field %q", key)
		}
		fields[key] = raw
	}
	if _, err := dec.Token(); err != nil {
		return nil, false, errors.New("invalid turn object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false, errors.New("trailing turn data")
	}
	return fields, toolsCount <= 1 && !toolsAlias, nil
}

// wsTurnErrorFromProtoErr reuses the protocol error classifier so WebSocket turn
// failures use the same stable classifications as HTTP/SSE.
func wsTurnErrorFromProtoErr(err error) *wsTurnError {
	status, env, _ := proto.MapErrorToWire(err)
	return &wsTurnError{
		status:  status,
		code:    env.Error.Code,
		message: env.Error.Message,
		param:   env.Error.Param,
	}
}

// isPresentNonNullJSON reports whether a raw JSON value is present and not the
// literal null token.
func isPresentNonNullJSON(raw jsoncodec.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}
