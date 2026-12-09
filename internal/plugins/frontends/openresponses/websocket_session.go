package openresponses

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
	sdkauth "github.com/aiproxer/aiproxer/pkg/aipsdk/auth"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
	"github.com/gorilla/websocket"
)

const (
	// wsWriteWait bounds writes to the socket (close frames, pings, error envelopes).
	wsWriteWait = 10 * time.Second
	// wsReadTerminationWait bounds the handoff window between peer-close
	// signaling and publication of the read-pump result.
	wsReadTerminationWait = 10 * time.Millisecond
	// wsTransportReadLimitPadding leaves room for Gorilla to receive an
	// oversized frame and let application decoding produce a graceful 413.
	wsTransportReadLimitPadding int64 = 4096
)

var (
	errWSAgeLimit  = errors.New("openresponses: websocket connection age limit reached")
	errWSIdleClose = errors.New("openresponses: websocket peer idle")
	// errWSTransportNotReleased reports a transport teardown that attempted to
	// close the socket but could not confirm that ownership was released.
	errWSTransportNotReleased = errors.New("openresponses: websocket transport not released")
)

const (
	wsTerminationActive uint32 = iota
	wsTerminationAge
	wsTerminationPeer
	wsTerminationShutdown
)

// wsWireErrorEnvelope is the pinned WebSocket error envelope shape.
type wsWireErrorEnvelope struct {
	Type   string          `json:"type"`
	Status int             `json:"status"`
	Error  wsWireErrorBody `json:"error"`
}

type wsWireErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Param   string `json:"param,omitempty"`
}

// WSSession is the bounded connection shell established by an authenticated
// handshake. It owns the socket, its limits, its deadlines, and closes it exactly
// once. Run drives one read pump and one pinger goroutine; both are owned and
// joined before Run returns, so no goroutine escapes the session.
type WSSession struct {
	conn      *websocket.Conn
	bounds    wsBounds
	counters  *WSCounters
	auth      sdkauth.Decision
	origin    string
	startedAt time.Time

	// byteBudget gates the total turn payload buffered in the session queue
	// (finding 4). It is created with the session, owned by Run, and closed
	// before Run joins the pumps.
	byteBudget *wsByteBudget

	// localStore and localScope are the connection-local store:false continuation
	// state allocated only after authorization. They are cleared when the session
	// closes, so reconnects never see a previous connection's records.
	localStore aipcont.Store
	localScope aipcont.Scope

	// peerClosedCh is closed exactly once when a pump observes a fatal transport
	// error (dead peer or failed control write). In-flight turn execution
	// observes it through PeerClosed so a disconnected client cancels a blocked
	// downstream stream promptly instead of hanging until the age limit.
	peerClosedCh   chan struct{}
	termination    atomic.Uint32
	peerClosedOnce sync.Once

	// writeText is the effective data-frame writer: the socket writer, optionally
	// wrapped by the handler's WriteTextWrapper seam (tests). A nil wrapper keeps
	// the plain socket writer.
	writeText func([]byte) error

	closeOnce sync.Once
	closeErr  error

	// transportOnce guards the single transport-release decision, and
	// transportCloseErr records its outcome: nil only when the socket is closed,
	// so an interrupted or failed release can never look like a completed one.
	transportOnce     sync.Once
	transportCloseErr error
}

func newWSSession(conn *websocket.Conn, b wsBounds, counters *WSCounters, auth sdkauth.Decision, origin string, wrap func(func([]byte) error) func([]byte) error) *WSSession {
	next := func(data []byte) error {
		_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
		err := conn.WriteMessage(websocket.TextMessage, data)
		_ = conn.SetWriteDeadline(time.Time{})
		return err
	}
	if wrap != nil {
		next = wrap(next)
	}
	return &WSSession{
		conn:         conn,
		bounds:       b,
		counters:     counters,
		auth:         auth,
		origin:       origin,
		startedAt:    time.Now(),
		peerClosedCh: make(chan struct{}),
		byteBudget:   newWSByteBudget(b.maxQueuedBytes),
		writeText:    next,
	}
}

// PeerClosed returns a channel that is closed when the peer or transport fails.
// Turn runners select on it (directly or through a derived context) to propagate
// disconnects into in-flight executor reads.
func (s *WSSession) PeerClosed() <-chan struct{} {
	return s.peerClosedCh
}

func (s *WSSession) markPeerClosed() {
	s.peerClosedOnce.Do(func() {
		// The terminal arbiter gives peer closure a single linearization point.
		// If age already claimed termination, the already-selected age result
		// remains authoritative; otherwise peer closure wins classification.
		s.termination.CompareAndSwap(wsTerminationActive, wsTerminationPeer)
		close(s.peerClosedCh)
	})
}

func (s *WSSession) claimAgeTermination() bool {
	return s.termination.CompareAndSwap(wsTerminationActive, wsTerminationAge)
}

func (s *WSSession) claimShutdown() bool {
	return s.termination.CompareAndSwap(wsTerminationActive, wsTerminationShutdown)
}

// Auth returns the authenticated decision scoped to this session.
func (s *WSSession) Auth() sdkauth.Decision { return s.auth }

// Origin returns the normalized request Origin, or "" when the client sent none.
func (s *WSSession) Origin() string { return s.origin }

// StartedAt returns the session start time.
func (s *WSSession) StartedAt() time.Time { return s.startedAt }

// LocalStore returns the connection-local continuation store, or nil when local
// continuation is disabled for this session.
func (s *WSSession) LocalStore() aipcont.Store { return s.localStore }

// ContinuationScope returns the authoritative connection scope isolating this
// session's local continuation records.
func (s *WSSession) ContinuationScope() aipcont.Scope { return s.localScope }

// SetLocalContinuation attaches the connection-scoped continuation store. It is
// called once, after a successful upgrade and authorization.
func (s *WSSession) SetLocalContinuation(store aipcont.Store, scope aipcont.Scope) {
	s.localStore = store
	s.localScope = scope
}

// WriteText writes one bounded text frame to the client. Data writes are owned
// by the session pump goroutine (the request handler goroutine); control frames
// (pings, pongs, close) are safe from any goroutine.
func (s *WSSession) WriteText(data []byte) error {
	if s.writeText == nil {
		return errors.New("openresponses: session data writer is unavailable")
	}
	return s.writeText(data)
}

// WriteJSON writes one bounded JSON text frame to the client. See WriteText for
// the single-data-writer ownership invariant.
func (s *WSSession) WriteJSON(v any) error {
	data, err := jsoncodec.Marshal(v)
	if err != nil {
		return err
	}
	return s.WriteText(data)
}

type sessionPumpResult struct {
	err      error
	fromRead bool
}

// Run starts the bounded session pumps and blocks until the session terminates:
// on context cancellation, connection-age expiry, peer close/error, or a runner
// error. It owns both pump goroutines and joins them before returning. The read
// pump forwards text messages to the bounded queue; the pinger emits periodic
// pings so a silent-but-live peer is kept alive and a dead peer is detected
// within the idle window.
func (s *WSSession) Run(ctx context.Context, runner WSSessionRunner) error {
	return s.run(ctx, nil, runner, nil)
}

func (s *WSSession) run(ctx, shutdown context.Context, runner WSSessionRunner, beforeWorker func(string)) (result error) {
	var cancelRun context.CancelFunc
	if shutdown != nil {
		ctx, cancelRun = context.WithCancel(ctx)
		defer cancelRun()
	}
	queueCap := max(s.bounds.maxQueuedTurns, 1)
	messageCh := make(chan []byte, queueCap)
	// Each of the two pumps publishes at most one normal result. Panic
	// publication is independent, even if both slots are already used.
	doneCh := make(chan sessionPumpResult, 2)
	stop := make(chan struct{})
	budget := s.byteBudget

	turnCtx, cancelTurn := context.WithCancel(ctx)
	failed := make(chan struct{})
	var failure atomic.Pointer[safety.PanicError]
	isolate := func(pe *safety.PanicError) {
		if failure.CompareAndSwap(nil, pe) {
			close(failed)
			s.markPeerClosed()
			cancelTurn()
			// A pump may have panicked inside the transport. Abort without
			// trying to write another frame or waiting for the turn writer.
			_ = s.closeTransport()
		}
	}
	runWorker := func(operation string, fn func()) {
		defer func() {
			if value := recover(); value != nil {
				isolate(safety.Capture(safety.BoundaryWorker, operation, value))
			}
		}()
		if beforeWorker != nil {
			beforeWorker(operation)
		}
		fn()
	}

	var pumps sync.WaitGroup
	pumps.Go(func() {
		runWorker("websocket_read_pump", func() { s.readPump(ctx, messageCh, doneCh, stop, budget) })
	})
	pumps.Go(func() {
		runWorker("websocket_ping_pump", func() { s.pinger(ctx, doneCh, stop) })
	})

	// The age callback cancels an in-flight turn while Run is in HandleMessage.
	ageExpired := make(chan struct{})
	ageTimerDone := make(chan struct{})
	ageTimer := time.AfterFunc(time.Until(s.startedAt.Add(s.bounds.maxAge)), func() {
		defer close(ageTimerDone)
		runWorker("websocket_age_timer", func() {
			close(ageExpired)
			cancelTurn()
		})
	})

	var watchers sync.WaitGroup
	watchers.Go(func() {
		runWorker("websocket_peer_watcher", func() {
			select {
			case <-s.PeerClosed():
				cancelTurn()
			case <-turnCtx.Done():
			}
		})
	})
	watchers.Go(func() {
		runWorker("websocket_shutdown_watcher", func() {
			var shutdownDone <-chan struct{}
			if shutdown != nil {
				shutdownDone = shutdown.Done()
			}
			select {
			case <-ctx.Done():
				s.claimShutdown()
			case <-shutdownDone:
				cancelRun()
				s.claimShutdown()
			case <-stop:
			}
		})
	})
	defer func() {
		cancelTurn()
		close(stop)
		budget.close()
		if !ageTimer.Stop() {
			<-ageTimerDone
		}
		watchers.Wait()
		closeErr := s.close(failure.Load() != nil)
		pumps.Wait()
		for len(messageCh) != 0 {
			budget.release(int64(len(<-messageCh)))
		}
		if pe := failure.Load(); pe != nil {
			result = pe
			if closeErr != nil {
				result = errors.Join(pe, closeErr)
			}
		} else if _, teardownPanicked := teardownPanic(closeErr); teardownPanicked ||
			errors.Is(closeErr, errWSTransportNotReleased) || result == nil {
			result = closeErr
		}
	}()

	dispatch := func(msg []byte) error {
		defer budget.release(int64(len(msg)))
		if runner == nil || failure.Load() != nil {
			return nil
		}
		err := safety.Call(safety.BoundaryStream, "websocket_turn", func() error {
			return runner.HandleMessage(turnCtx, s, msg)
		})
		if pe, ok := err.(*safety.PanicError); ok {
			isolate(pe)
		}
		return err
	}
	finishAge := func() error {
		if s.counters != nil {
			s.counters.ageExpired.Add(1)
		}
		err := safety.Call(safety.BoundaryStream, "websocket_age_error", s.sendLimitReachedError)
		if pe, ok := err.(*safety.PanicError); ok {
			isolate(pe)
		}
		return errWSAgeLimit
	}

loop:
	for {
		select {
		case <-failed:
			break loop
		case <-ctx.Done():
			s.claimShutdown()
			result = ctx.Err()
			break loop
		case <-ageExpired:
			if failure.Load() != nil {
				break loop
			}
			// Shutdown wins over age. Otherwise age must claim the terminal
			// classification atomically; a peer that claimed it first wins,
			// without a timing-based check-then-poll window.
			if ctx.Err() != nil {
				s.claimShutdown()
				result = ctx.Err()
				break loop
			}
			if !s.claimAgeTermination() {
				if s.termination.Load() == wsTerminationShutdown {
					result = ctx.Err()
				} else if term, ok := s.peerTermination(doneCh); ok {
					if term.fromRead && isReadTimeout(term.err) && s.counters != nil {
						s.counters.idleClosed.Add(1)
					}
					result = term.err
				} else {
					result = errWSIdleClose
				}
				break loop
			}
			result = finishAge()
			break loop
		case r := <-doneCh:
			for {
				if failure.Load() != nil {
					break loop
				}
				select {
				case msg := <-messageCh:
					if err := dispatch(msg); err != nil {
						result = err
						break loop
					}
				default:
					goto donePump
				}
			}
		donePump:
			if r.fromRead && isReadTimeout(r.err) {
				if s.counters != nil {
					s.counters.idleClosed.Add(1)
				}
			}
			result = r.err
			break loop
		case msg := <-messageCh:
			if err := dispatch(msg); err != nil {
				if failure.Load() != nil {
					break loop
				}
				// A peer-idle read timeout may have fired while the turn was
				// in flight; it takes precedence so the session classifies
				// the closure as an idle close (finding 5).
				if term, ok := pollReadTermination(doneCh, s.PeerClosed()); ok {
					if term.fromRead && isReadTimeout(term.err) {
						if s.counters != nil {
							s.counters.idleClosed.Add(1)
						}
					}
					result = term.err
					break loop
				}
				ageExpiredWhileTurn := false
				select {
				case <-ageExpired:
					ageExpiredWhileTurn = true
				default:
				}
				if ageExpiredWhileTurn && ctx.Err() == nil {
					if !s.claimAgeTermination() {
						if s.termination.Load() == wsTerminationShutdown {
							result = ctx.Err()
						} else if term, ok := s.peerTermination(doneCh); ok {
							if term.fromRead && isReadTimeout(term.err) && s.counters != nil {
								s.counters.idleClosed.Add(1)
							}
							result = term.err
						} else {
							result = errWSIdleClose
						}
					} else {
						// The connection age limit expired while a turn was in
						// flight; classify it as the bounded age termination and
						// emit the limit-reached envelope before the close.
						result = finishAge()
					}
				} else {
					result = err
				}
				break loop
			}
		}
	}

	return result
}

// peerTermination returns a peer-associated pump result without using a timing
// guess to arbitrate against age. markPeerClosed claims the peer terminal state
// before closing the notification channel, so the atomic termination state is
// the causal source of truth. The bounded poll remains only for collecting the
// read-pump error after that state has already been published.
func (s *WSSession) peerTermination(doneCh <-chan sessionPumpResult) (sessionPumpResult, bool) {
	if s.termination.Load() != wsTerminationPeer {
		return sessionPumpResult{}, false
	}
	if term, ok := pollReadTermination(doneCh, s.PeerClosed()); ok {
		return term, true
	}
	return sessionPumpResult{err: errWSIdleClose, fromRead: true}, true
}

// pollReadTermination drains any pump terminations that have already arrived
// while the runner was executing a turn, returning the first one and preferring
// a peer-idle read timeout so the session classifies such a close as idle.
func pollReadTermination(doneCh <-chan sessionPumpResult, peerClosed <-chan struct{}) (sessionPumpResult, bool) {
	var first sessionPumpResult
	found := false
	deadline := time.NewTimer(wsReadTerminationWait)
	defer deadline.Stop()

	for {
		select {
		case r := <-doneCh:
			if r.fromRead && isReadTimeout(r.err) {
				return r, true
			}
			if found {
				return first, true
			}
			first = r
			found = true
		case <-peerClosed:
			// readPump signals peerClosed before publishing its result. Disable
			// this case after observing it and continue waiting for the result.
			peerClosed = nil
		case <-deadline.C:
			if found {
				return first, true
			}
			return sessionPumpResult{}, false
		}
	}
}

// readPump is the bounded reader. It enforces the per-message read limit and the
// idle window via read deadlines refreshed by pong/ping activity, and forwards
// text messages to the bounded queue. Each forwarded message first reserves its
// byte size in the session's byte budget, so a burst of large turns cannot make
// the session buffer more than maxQueuedBytes of queued payload (finding 4).
func (s *WSSession) readPump(ctx context.Context, messageCh chan<- []byte, doneCh chan<- sessionPumpResult, stop <-chan struct{}, budget *wsByteBudget) {
	var reserved int64
	defer func() {
		if reserved != 0 {
			budget.release(reserved)
		}
	}()
	conn := s.conn
	readLimit := s.bounds.maxMessageBytes
	if readLimit <= (1<<63-1)-wsTransportReadLimitPadding {
		readLimit += wsTransportReadLimitPadding
	}
	conn.SetReadLimit(readLimit)
	// If close and abort both fail, the existing read deadline must still
	// expire. No further frames may extend it once teardown has begun.
	refreshReadDeadline := func() error {
		select {
		case <-stop:
			return net.ErrClosed
		default:
			return conn.SetReadDeadline(time.Now().Add(s.bounds.idleTimeout))
		}
	}
	conn.SetPongHandler(func(string) error { return refreshReadDeadline() })
	conn.SetPingHandler(func(appData string) error {
		if err := refreshReadDeadline(); err != nil {
			return err
		}
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(wsWriteWait))
	})

	for {
		if err := refreshReadDeadline(); err != nil {
			s.markPeerClosed()
			doneCh <- sessionPumpResult{err: err, fromRead: true}
			return
		}
		mt, data, err := conn.ReadMessage()
		if err != nil {
			s.markPeerClosed()
			doneCh <- sessionPumpResult{err: err, fromRead: true}
			return
		}
		if mt != websocket.TextMessage {
			continue
		}
		size := int64(len(data))
		if !budget.reserve(size) {
			return
		}
		reserved = size
		select {
		case messageCh <- data:
			reserved = 0
		case <-ctx.Done():
			doneCh <- sessionPumpResult{err: ctx.Err(), fromRead: true}
			return
		case <-stop:
			return
		}
	}
}

// webSocketPingPeriod derives the pinger cadence from the configured idle
// window: nine tenths of the window, floored at one millisecond so the ticker
// stays legal.
//
// The fraction is taken as idle/10*9, not idle*9/10. Multiplying first wraps
// once the nanosecond value passes math.MaxInt64/9, and a wrapped product is
// negative, so the millisecond floor then turned a deliberately generous idle
// window into a control-frame flood. Dividing first cannot overflow: the
// quotient only shrinks.
func webSocketPingPeriod(idle time.Duration) time.Duration {
	return max(idle/10*9, time.Millisecond)
}

// pinger emits periodic pings so liveness is observable while the reader is idle.
func (s *WSSession) pinger(ctx context.Context, doneCh chan<- sessionPumpResult, stop <-chan struct{}) {
	period := webSocketPingPeriod(s.bounds.idleTimeout)
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := s.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(wsWriteWait)); err != nil {
				s.markPeerClosed()
				doneCh <- sessionPumpResult{err: err}
				return
			}
		case <-ctx.Done():
			doneCh <- sessionPumpResult{err: ctx.Err()}
			return
		case <-stop:
			return
		}
	}
}

// Close closes the socket exactly once, sending a normal close frame first.
func (s *WSSession) Close() error {
	return s.close(false)
}

func (s *WSSession) close(aborted bool) error {
	s.closeOnce.Do(func() {
		var panicErr *safety.PanicError
		if closer, ok := s.localStore.(interface{ Close() error }); ok {
			// An optional store Close has no documented idempotency contract, so a
			// panic is reported and this session stops claiming the store released;
			// there is no retry and no fabricated completion.
			err := safety.Call(safety.BoundaryWorker, "websocket_continuation_close", closer.Close)
			panicErr, _ = err.(*safety.PanicError)
		}
		if !aborted {
			code, wait := websocket.CloseNormalClosure, wsWriteWait
			if panicErr != nil {
				code, wait = websocket.CloseInternalServerErr, 250*time.Millisecond
			}
			err := safety.Call(safety.BoundaryWorker, "websocket_close_frame", func() error {
				return s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(wait))
			})
			if panicErr == nil {
				panicErr, _ = err.(*safety.PanicError)
			}
		}
		transportErr := s.closeTransport()
		switch {
		case panicErr == nil:
			s.closeErr = transportErr
		case transportErr == nil:
			s.closeErr = panicErr
		case errors.Is(transportErr, panicErr):
			// The transport panic is already this one: keep its release marker.
			s.closeErr = transportErr
		default:
			s.closeErr = errors.Join(panicErr, transportErr)
		}
	})
	return s.closeErr
}

// closeTransport makes the single transport-release decision and reports
// whether that decision ended with a closed socket. A panic in the delegated
// Close escapes no caller and never counts as a completed release: the decision
// records the attempt, aborts pending I/O, and then makes one bounded fallback
// attempt on the same connection. Close is the terminal ownership-release
// operation for a net.Conn (it unblocks pending I/O and releases the socket) and
// a second call is idempotent for standard-library connections, reporting
// net.ErrClosed. The fallback is never a loop, never repeats a continuation-store
// or event-stream cleanup callback, and its result is recorded and reported
// instead of assumed from an invocation count.
func (s *WSSession) closeTransport() error {
	s.transportOnce.Do(func() {
		err := safety.Call(safety.BoundaryWorker, "websocket_transport_close", s.conn.Close)
		if transportClosed(err) {
			s.transportCloseErr = err
			return
		}
		// Interrupt pending I/O independently of releasing the transport.
		abortErr := safety.Call(safety.BoundaryWorker, "websocket_abort_deadline", func() error {
			return s.conn.NetConn().SetDeadline(time.Now())
		})
		releaseErr := safety.Call(safety.BoundaryWorker, "websocket_transport_release", func() error {
			return s.conn.NetConn().Close()
		})
		if transportClosed(releaseErr) {
			s.transportCloseErr = errors.Join(err, abortErr)
			return
		}
		s.transportCloseErr = errors.Join(err, abortErr, releaseErr, errWSTransportNotReleased)
	})
	return s.transportCloseErr
}

// teardownPanic reports a classified panic inside a teardown error, including one
// joined with later fallback failures.
func teardownPanic(err error) (*safety.PanicError, bool) {
	var pe *safety.PanicError
	if err != nil && errors.As(err, &pe) {
		return pe, true
	}
	return nil, false
}

// transportClosed reports whether a Close attempt left the connection closed: a
// nil error means it closed the socket, and net.ErrClosed means it already was.
// An isolated panic is never evidence of a completed release.
func transportClosed(err error) bool {
	if err == nil {
		return true
	}
	if _, ok := errors.AsType[*safety.PanicError](err); ok {
		return false
	}
	return errors.Is(err, net.ErrClosed)
}

func (s *WSSession) sendLimitReachedError() error {
	env := wsWireErrorEnvelope{
		Type:   "error",
		Status: http.StatusBadRequest,
		Error: wsWireErrorBody{
			Code:    "websocket_connection_limit_reached",
			Message: "WebSocket connection age limit reached; open a new connection",
			Param:   "connection_age",
		},
	}
	return s.WriteJSON(env)
}

func isReadTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
