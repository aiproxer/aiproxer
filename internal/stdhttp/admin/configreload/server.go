package configreload

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/safety"
)

// Server is the process-owned management HTTP listener (req 12.1-12.2).
// Full host-wide shutdown ordering with the data plane is owned by task 5.6;
// this type still owns its own listen/serve/shutdown lifecycle.
//
// Watch lifecycle is terminal PER LISTENER INCARNATION, not per retained
// Handler: every successful Start installs a fresh Handler with a fresh
// sessionReadFence and a fresh http.Server, but only after the previous
// incarnation's admitted handlers joined during Shutdown. Each admitted
// handler and mux captures its own incarnation pointer, so an old release
// can never alter the new incarnation and retired admission stays closed. A
// failed Start installs nothing and stays retryable.
type Server struct {
	opts    Options
	handler *Handler
	coord   ReloadCoordinator

	// shutdownMu serializes Start against Shutdown and Shutdown against
	// itself: successful transitions never interleave. mu guards the
	// state fields; the lock order is always shutdownMu before mu.
	shutdownMu sync.Mutex
	mu         sync.Mutex
	httpServer *http.Server
	listener   net.Listener
	serveErr   chan error
	started    bool
}

// New constructs a validated management server around coord.
func New(opts Options, coord ReloadCoordinator) (*Server, error) {
	h, err := NewHandler(opts, coord)
	if err != nil {
		return nil, err
	}
	return &Server{opts: h.opts, handler: h, coord: coord}, nil
}

// Handler returns the management HTTP handler (for httptest without Listen).
func (s *Server) Handler() http.Handler {
	if s == nil {
		return http.NotFoundHandler()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handler == nil {
		return http.NotFoundHandler()
	}
	return s.handler.Mux()
}

// Addr returns the bound address after Start, or the configured address before.
func (s *Server) Addr() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.opts.Address
}

// Start binds the startup-fixed listener and serves in a background worker.
// On successful bind it installs a fresh Handler (fresh admission fence and
// mux) with a fresh http.Server; the previous incarnation was already joined
// by Shutdown, which is serialized against this Start. A failed bind or a
// failed Handler build installs nothing: the server stays stopped with its
// previous (standalone-usable) Handler, and Start stays retryable.
func (s *Server) Start(ctx context.Context) error {
	if s == nil {
		return errors.New("configreload management: nil server")
	}
	if ctx == nil {
		return errors.New("configreload management: nil context")
	}
	s.shutdownMu.Lock()
	defer s.shutdownMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return errors.New("configreload management: already started")
	}
	ln, err := net.Listen("tcp", s.opts.Address)
	if err != nil {
		return fmt.Errorf("configreload management: listen %s: %w", s.opts.Address, err)
	}
	fresh, err := NewHandler(s.opts, s.coord)
	if err != nil {
		_ = ln.Close()
		return err
	}
	if s.handler != nil {
		fresh.log = s.handler.log
	}
	srv := &http.Server{
		Handler:           fresh.Mux(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	s.handler = fresh
	s.listener = ln
	s.httpServer = srv
	s.serveErr = make(chan error, 1)
	s.started = true
	go func() {
		err := func() (err error) {
			defer func() {
				if p := recover(); p != nil {
					err = safety.Capture(safety.BoundaryWorker, "management_listen_and_serve", p)
				}
			}()
			return srv.Serve(ln)
		}()
		s.serveErr <- err
	}()
	return nil
}

// Shutdown stops the management listener with a bounded drain.
//
// Terminal admission withdrawal and cancellation of every admitted
// visibility read context precede the HTTP drain, so watches
// racing Shutdown are refused (or admitted-then-terminated) and admitted
// handlers observe stop immediately, including a read already inside
// CallVisibility. On a failed/deadline drain Shutdown force-interrupts
// ONLY already-admitted visibility reads/writes through their
// listener-incarnation-owned cancellation and native response write
// deadlines, then joins ALL admitted visibility handlers BEFORE returning
// the original drain error on every path, including the drain error path
// that proceeds to Host.Close. No admitted visibility handler survives
// into Host/storage close, and ordinary in-flight requests keep the
// preserved retryable drain: no transport force-close (a Shutdown error
// still returns its original error and the same closed watch scope stays
// retryable until a successful drain clears it for a fresh Start).
func (s *Server) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.shutdownMu.Lock()
	defer s.shutdownMu.Unlock()

	s.mu.Lock()
	srv := s.httpServer
	started := s.started
	var fence *sessionReadFence
	if s.handler != nil {
		fence = s.handler.readFence
	}
	timeout := s.opts.ShutdownTimeout
	ch := s.serveErr
	s.mu.Unlock()
	if !started || srv == nil {
		return nil
	}
	if fence != nil {
		fence.closeTerminal()
	}
	if timeout <= 0 {
		timeout = DefaultShutdownTimeout
	}
	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	shutdownCtx, cancel := context.WithTimeout(baseCtx, timeout)
	defer cancel()

	shutdownErr := srv.Shutdown(shutdownCtx)
	err := shutdownErr
	if ch != nil {
		select {
		case serveErr := <-ch:
			s.mu.Lock()
			if s.serveErr == ch {
				s.serveErr = nil
			}
			s.mu.Unlock()
			if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				err = errors.Join(err, serveErr)
			}
		case <-shutdownCtx.Done():
			err = errors.Join(err, shutdownCtx.Err())
		}
	}
	if shutdownErr != nil && fence != nil {
		// Failed/deadline drain: force-interrupt only admitted visibility
		// IO (derived read contexts are already canceled; now latch past
		// native write deadlines so blocked frame writes are interrupted)
		// before joining. Successful drains need no forced IO.
		fence.forcePastDeadline()
	}
	if fence != nil {
		fence.join()
	}
	if shutdownErr == nil {
		s.mu.Lock()
		if s.httpServer == srv {
			s.started = false
			s.httpServer = nil
			s.listener = nil
			s.serveErr = nil
		}
		s.mu.Unlock()
	}
	return err
}
