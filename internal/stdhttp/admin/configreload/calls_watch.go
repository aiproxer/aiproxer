package configreload

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/leglifecycle"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const (
	CallsWatchPath = CallsPath + "/watch"

	// sessionReadSlots bounds simultaneous JSON session reads and watches
	// together on one listener incarnation; the 33rd is refused nonblocking.
	sessionReadSlots = 32
	// watchFrameBytes bounds one SSE frame TOTAL including id/event/data
	// framing overhead. The page budget reserves framing bytes instead of
	// appending unaccounted headers onto a full 2MiB JSON body.
	watchFrameBytes     = 2 << 20
	watchFramingReserve = 1024

	watchRefreshEvery   = 2 * time.Second
	watchHeartbeatEvery = 10 * time.Second
	watchWriteBudget    = 5 * time.Second
	watchLifetime       = 5 * time.Minute

	watchRetryAfter = "2"
)

// sessionReadFence owns admission and withdrawal for one listener incarnation.
// Admission, capacity and join registration are atomic under mu.
type sessionReadFence struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
	claims map[*visibilityClaim]struct{}
}

func newSessionReadFence() *sessionReadFence {
	return &sessionReadFence{claims: make(map[*visibilityClaim]struct{})}
}

// visibilityClaim owns a handler's cancellation and native write-deadline
// handle. The claim lock fences deadline operations against force and release;
// blocking Write/Flush never hold it.
type visibilityClaim struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	w      http.ResponseWriter
	forced bool
	active bool
}

var errVisibilityForced = errors.New("visibility read force-interrupted")

var errVisibilityClaimClosed = errors.New("visibility claim released")

// admitClaim reports terminal withdrawal before capacity, and registers the
// cancellation and join before returning a claim.
func (f *sessionReadFence) admitClaim(cancel context.CancelFunc, w http.ResponseWriter) (claim *visibilityClaim, ok, closing bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, false, true
	}
	if len(f.claims) >= sessionReadSlots {
		return nil, false, false
	}
	if cancel == nil {
		cancel = func() {}
	}
	claim = &visibilityClaim{cancel: cancel, w: w, active: true}
	f.claims[claim] = struct{}{}
	f.wg.Add(1)
	return claim, true, false
}

// closeTerminal prevents future admissions and cancels every admitted handler.
// Joining after withdrawal cannot race a new WaitGroup.Add.
func (f *sessionReadFence) closeTerminal() {
	f.mu.Lock()
	if !f.closed {
		f.closed = true
		for c := range f.claims {
			c.cancel()
		}
	}
	f.mu.Unlock()
}

// forcePastDeadline latches every still-active admitted claim to a past
// native write deadline so handler writes blocked across a failed/deadline
// drain are interrupted. Only admitted visibility claims are touched:
// ordinary connections keep their retryable drain (no Server.Close).
// Blocked Write/Flush observe the expiry without holding any lock.
func (f *sessionReadFence) forcePastDeadline() {
	f.mu.Lock()
	claims := make([]*visibilityClaim, 0, len(f.claims))
	for c := range f.claims {
		claims = append(claims, c)
	}
	f.mu.Unlock()
	past := time.Now().Add(-time.Second)
	for _, c := range claims {
		c.force(past)
	}
}

// releaseClaim marks the owning handler's claim inactive under the claim
// lock BEFORE ServeHTTP returns, unregisters it from the incarnation set,
// then frees the slot and the join registration. Only the owning handler
// calls this, deferred at admission.
func (f *sessionReadFence) releaseClaim(c *visibilityClaim) {
	if c == nil {
		return
	}
	c.cancel()
	c.mu.Lock()
	c.active = false
	c.mu.Unlock()
	f.mu.Lock()
	delete(f.claims, c)
	f.mu.Unlock()
	f.wg.Done()
}

// force latches the claim to a past native write deadline. The expiry runs
// WHILE the claim lock is held and touches only the deadline (never Write
// or Flush); a released claim is skipped, so no controller is used after
// the owning handler returned. Racing later arms or clears cannot undo the
// latched past deadline.
func (c *visibilityClaim) force(past time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active && c.w != nil {
		_ = http.NewResponseController(c.w).SetWriteDeadline(past)
	}
	c.forced = true
}

// armFrame caps one frame's write budget at the given deadline. A latched
// force or a released claim fails instead of arming, so a past deadline is
// never revived by a racing future arm.
func (c *visibilityClaim) armFrame(d time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.active {
		return errVisibilityClaimClosed
	}
	if c.forced {
		return errVisibilityForced
	}
	if c.w == nil {
		return nil
	}
	return http.NewResponseController(c.w).SetWriteDeadline(d)
}

// clearFrame clears the response write deadline after a successful frame.
// A latched force keeps its past deadline (no revival); a released claim
// is a no-op success.
func (c *visibilityClaim) clearFrame() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.active || c.forced || c.w == nil {
		return nil
	}
	return http.NewResponseController(c.w).SetWriteDeadline(time.Time{})
}

// flushFrame flushes one written frame. The active/forced check serializes
// under the claim lock; the blocking flush itself runs after unlock so an
// already-blocked flush stays interruptible by force.
func (c *visibilityClaim) flushFrame() error {
	c.mu.Lock()
	if !c.active {
		c.mu.Unlock()
		return errVisibilityClaimClosed
	}
	if c.forced {
		c.mu.Unlock()
		return errVisibilityForced
	}
	w := c.w
	c.mu.Unlock()
	if w == nil {
		return nil
	}
	return http.NewResponseController(w).Flush()
}

// writeFrame arms min(now+5s, connectionLifetimeDeadline) on the claim,
// writes and flushes WITHOUT holding the claim lock, then clears. A latched
// force fails the arm so the past deadline is never revived and no further
// bytes are written for a withdrawn stream.
func (c *visibilityClaim) writeFrame(w http.ResponseWriter, frame []byte, lifetimeDeadline time.Time) error {
	if err := c.armFrame(watchWriteDeadline(time.Now(), lifetimeDeadline)); err != nil {
		return err
	}
	if _, err := w.Write(frame); err != nil {
		return err
	}
	if err := c.flushFrame(); err != nil {
		return err
	}
	return c.clearFrame()
}

// join waits for admitted handlers AFTER the mutex is released. Every
// admitted handler registered its WaitGroup slot under the same lock as
// admission, so no Add can race this Wait against a concurrent
// closeTerminal. Handlers exit on shutdown cancellation, request cancel, the
// lifetime bound or a bounded write budget, so the join completes without
// killing the transport; ordinary non-watch requests are never in this
// group and keep their own retryable drain.
func (f *sessionReadFence) join() {
	f.wg.Wait()
}

// watchEndDue reports whether the final end frame must go out on this
// tick: the next refresh would land at/past the lifetime deadline, so the
// end is emitted now while a valid (non-past) write deadline can still be
// armed. Emitting early never revives a past deadline.
func watchEndDue(tick, lifetimeDeadline time.Time) bool {
	return !tick.Add(watchRefreshEvery).Before(lifetimeDeadline)
}

// watchDataPage carries the same bounded projection as the JSON session
// route plus an explicit reset flag; Last-Event-ID never replays.
type watchDataPage struct {
	Reset bool `json:"reset"`
	sessionPage
}

// buildWatchFrame encodes one bounded SSE frame from an already-projected
// page. Ownership note: this helper only encodes the page it is passed; the
// caller retains its own view across the call. Callers must therefore route
// fetch→project→encode through fetchWatchFrame, which drops the shared
// VisibilityView and projected page before returning, so slow header/frame
// IO never retains the cache generation. Only the returned frame bytes, the
// change signature and small status strings escape.
func buildWatchFrame(page *sessionPage, reset bool, id uint64, event string) ([]byte, [32]byte, error) {
	data, body, err := encodeBoundedSessionPage(page, watchFrameBytes-watchFramingReserve, func(p sessionPage) ([]byte, error) {
		return jsoncodec.Marshal(watchDataPage{Reset: reset, sessionPage: p})
	})
	if err != nil {
		return nil, [32]byte{}, err
	}
	frame := make([]byte, 0, len(data)+64)
	frame = append(frame, "id: "...)
	frame = strconv.AppendUint(frame, id, 10)
	frame = append(frame, "\nevent: "...)
	frame = append(frame, event...)
	frame = append(frame, "\ndata: "...)
	frame = append(frame, data...)
	frame = append(frame, "\n\n"...)
	if len(frame) > watchFrameBytes {
		return nil, [32]byte{}, errors.New("visibility watch frame too large")
	}
	return frame, watchSig(*page, body), nil
}

// watchSig hashes coverage, status, truncation/unknown flags, source
// identity/status and encoded rows. AsOf, source ages and publication
// revisions are renewal metadata and do not trigger replacements;
// only the 32-byte digest is retained, never a previous frame. Callers
// compare digests for equality.
func watchSig(page sessionPage, body []byte) [32]byte {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x00%t\x00%t\x00", page.Scope, page.Coverage, page.Status, page.Truncated, page.ActivityUnknown)
	for _, s := range page.Instances {
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00", s.ID, s.Status)
	}
	_, _ = h.Write(body)
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// watchFlushSupported reports whether the writer supports the standard
// flush capability contract before any header is written: either
// http.Flusher.Flush or FlushError() error, following the standard Unwrap
// chain without an arbitrary depth cap (mirroring ResponseController,
// which traverses Unwrap itself). A writer supporting neither is
// classified unsupported; nothing is written by this probe.
func watchFlushSupported(w http.ResponseWriter) bool {
	for w != nil {
		if _, ok := w.(http.Flusher); ok {
			return true
		}
		if _, ok := w.(interface{ FlushError() error }); ok {
			return true
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		w = u.Unwrap()
	}
	return false
}

// watchTransportSupported probes native response-controller deadline AND
// flush support before headers. Unsupported writers are classified 501
// explicitly; nothing is written before this returns true.
func watchTransportSupported(w http.ResponseWriter) bool {
	if !watchFlushSupported(w) {
		return false
	}
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(watchWriteBudget)); err != nil {
		return false
	}
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		return false
	}
	return true
}

// watchWriteDeadline caps one frame's write budget at the connection
// lifetime deadline. An expired lifetime yields a past deadline, so the
// write fails fast instead of reviving a fresh 5s past the 5m lifetime.
func watchWriteDeadline(now, lifetimeDeadline time.Time) time.Time {
	budget := now.Add(watchWriteBudget)
	if budget.After(lifetimeDeadline) {
		return lifetimeDeadline
	}
	return budget
}

// fetchWatchFrame performs fetch→qualify→project→encode in one scope and
// returns ONLY the bounded detached frame, its change signature and small
// scope/coverage/status strings. The shared VisibilityView and the
// projected page are dropped before return, so the caller performs slow
// header/frame IO without retaining the cache generation across blocked
// network writes. Qualification runs between fetch and project, so the
// signature only moves on authorized or shared-health changes: foreign-only
// data changes never produce a replacement frame (dropped sources vanish;
// mixed retained sources keep authorized rows with redacted Revision).
// No previous frame is retained, only the digest.
func fetchWatchFrame(ctx context.Context, reader callVisibilityReader, grant management.Grant, q url.Values, limit int, view, scope string, now time.Time, reset bool, id uint64) (frame []byte, sig [32]byte, coverage, invScope, status string, err error) {
	values, err := reader.CallVisibility(ctx, scope == "cluster")
	if err != nil {
		return nil, [32]byte{}, "", "", "", err
	}
	values = qualifyVisibilityView(values, grant)
	page := listCallSessions(values, q, limit, view, now)
	frame, sig, err = buildWatchFrame(&page, reset, id, "snapshot")
	if err != nil {
		return nil, [32]byte{}, "", "", "", err
	}
	return frame, sig, page.Coverage, values.Scope, page.Status, nil
}

func (h *Handler) handleCallsWatch(w http.ResponseWriter, r *http.Request) {
	reader, ok := h.coord.(callVisibilityReader)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	grant, ok := h.authorizeOp(w, r, management.OpReadCalls)
	if !ok || !h.browserGuard(w, r, true) {
		return
	}
	q, limit, view, scope, ok := parseSessionFilters(r.URL.RawQuery)
	if !ok {
		writeCategory(w, http.StatusBadRequest, "invalid-filter")
		return
	}
	if _, explicit := r.URL.Query()["scope"]; !explicit {
		if configured, ok := h.coord.(interface{ ClusterVisibilityConfigured() bool }); ok && configured.ClusterVisibilityConfigured() {
			scope = "cluster"
		}
	}
	if !watchTransportSupported(w) {
		writeCategory(w, http.StatusNotImplemented, "watch-unsupported")
		return
	}
	// Terminal admission on the immutable handler incarnation fence: admit
	// already registered the join plus exactly one private visibility claim
	// under the same lock, so no separate Add can race a Task 6 stop-close.
	// Both JSON reads and watches share this path.
	fence := h.readFence
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	claim, admitted, closing := fence.admitClaim(cancel, w)
	if closing {
		writeCategory(w, http.StatusServiceUnavailable, "visibility-unavailable")
		return
	}
	if !admitted {
		w.Header().Set("Retry-After", watchRetryAfter)
		writeCategory(w, http.StatusTooManyRequests, "visibility-read-capacity")
		return
	}
	defer fence.releaseClaim(claim)
	h.serveCallsWatch(ctx, w, r, claim, reader, grant, q, limit, view, scope, watchLifetime)
}

func (h *Handler) serveCallsWatch(ctx context.Context, w http.ResponseWriter, r *http.Request, claim *visibilityClaim, reader callVisibilityReader, grant management.Grant, q url.Values, limit int, view, scope string, lifetime time.Duration) {
	// The lifetime bounds visibility reads as well as frame writes: the
	// handler-local derived claim context (parent request cancel still
	// propagates via WithCancel, and terminal withdrawal invokes
	// the registered cancel before the HTTP drain) drives every later
	// cache read, and every frame write caps its budget at the same
	// deadline. Standard owned cancellation only: no helper goroutine,
	// no retained context field. The explicit ctx arrives FIRST; the claim
	// carries only the cancel func plus write/latch state.
	now := time.Now()
	lifetimeDeadline := now.Add(lifetime)
	lifetimeCtx, cancel := context.WithDeadline(ctx, lifetimeDeadline)
	defer cancel()
	frame, prevSig, coverage, invScope, status, err := fetchWatchFrame(lifetimeCtx, reader, grant, q, limit, view, scope, now.UTC(), true, 1)
	if err != nil {
		category := "visibility-unavailable"
		if errors.Is(err, leglifecycle.ErrVisibilityClusterNotConfigured) {
			category = "cluster-not-configured"
		}
		writeCategory(w, http.StatusServiceUnavailable, category)
		return
	}
	if status == "unavailable" {
		writeCategory(w, http.StatusServiceUnavailable, "visibility-unavailable")
		return
	}
	if ctx.Err() != nil {
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Del("Access-Control-Allow-Origin")
	w.Header().Del("Access-Control-Allow-Credentials")
	w.Header().Del("Access-Control-Allow-Headers")
	w.Header().Del("Access-Control-Allow-Methods")
	w.Header().Set("X-AIProxer-Inventory-Scope", invScope)
	w.WriteHeader(http.StatusOK)
	if err := claim.writeFrame(w, frame, lifetimeDeadline); err != nil {
		return
	}
	lastWrite, nextID := now, uint64(2)
	ticker := time.NewTicker(watchRefreshEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-lifetimeCtx.Done():
			if ctx.Err() != nil {
				return
			}
			end := append([]byte("id: "), strconv.FormatUint(nextID, 10)...)
			end = append(end, "\nevent: end\ndata: {\"reason\":\"reconnect\"}\n\n"...)
			_ = claim.writeFrame(w, end, lifetimeDeadline)
			return
		case tick := <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			// Finite-lifetime end: emit one tick early while a valid
			// (non-past) write deadline can still be armed. The
			// lifetimeCtx.Done branch below stays as a best-effort
			// fallback for clock skew; its past-deadline write may
			// still fail fast, which also ends the stream.
			if watchEndDue(tick, lifetimeDeadline) {
				end := append([]byte("id: "), strconv.FormatUint(nextID, 10)...)
				end = append(end, "\nevent: end\ndata: {\"reason\":\"reconnect\"}\n\n"...)
				_ = claim.writeFrame(w, end, lifetimeDeadline)
				return
			}
			frame, sig, cov, _, _, ferr := fetchWatchFrame(lifetimeCtx, reader, grant, q, limit, view, scope, tick.UTC(), false, nextID)
			if ferr != nil {
				if ctx.Err() != nil || lifetimeCtx.Err() != nil {
					return
				}
				// Honest degraded envelope after establishment: never a
				// local fallback, and the stream continues bounded checks.
				degraded := sessionPage{Scope: scope, Coverage: coverage, Status: "unavailable", AsOf: tick.UTC(), ActivityUnknown: true, Instances: []sessionInstance{}, Sessions: []sessionRow{}}
				frame, sig, ferr = buildWatchFrame(&degraded, false, nextID, "snapshot")
				if ferr != nil {
					return
				}
			} else {
				coverage = cov
			}
			if sig != prevSig {
				if err := claim.writeFrame(w, frame, lifetimeDeadline); err != nil {
					return
				}
				prevSig, lastWrite, nextID = sig, tick, nextID+1
			} else if tick.Sub(lastWrite) >= watchHeartbeatEvery {
				if err := claim.writeFrame(w, []byte(": keepalive\n\n"), lifetimeDeadline); err != nil {
					return
				}
				lastWrite = tick
			}
		}
	}
}
