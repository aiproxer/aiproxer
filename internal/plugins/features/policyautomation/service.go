package policyautomation

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/aiproxer/aiproxer/pkg/aipsdk/management"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
)

type source struct {
	state       SourceState
	nextAttempt time.Time
	candidates  []netip.Prefix
	promotions  map[netip.Prefix]time.Time
}

type Service struct {
	mu              sync.Mutex
	now             func() time.Time
	parseIPBlock    func(string) (netip.Prefix, error)
	country         CountryLookup
	publish         func(Contributions) error
	validateTargets func(Contributions) error
	critical        func()
	failureOnce     sync.Once
	failed          bool
	cleanupErr      error
	client          http.Client
	fetchTimeout    time.Duration
	ownedTransport  *http.Transport
	logger          *slog.Logger
	sources         map[string]*source
	windows         map[string]*window
	wake            chan struct{}
	cancel          context.CancelFunc
	inflight        *source
	cancelFetch     context.CancelFunc
	closed          bool
	workers         sync.WaitGroup
	cleanup         sync.Once
}

// New is inert. The process owner must register Close before exposing mutations.
func New(in Inputs) (*Service, error) {
	if in.Publish == nil || in.ParseIPBlock == nil || in.CriticalFailure == nil {
		return nil, ErrInvalidSource
	}
	if in.Now == nil {
		in.Now = time.Now
	}
	if in.Logger == nil {
		in.Logger = slog.Default()
	}
	s := &Service{now: in.Now, country: in.Country, parseIPBlock: in.ParseIPBlock, publish: in.Publish, validateTargets: in.ValidateTargets, critical: in.CriticalFailure, logger: in.Logger, sources: make(map[string]*source), windows: make(map[string]*window), wake: make(chan struct{}, 1)}
	if in.HTTPClient != nil {
		s.client = *in.HTTPClient
	}
	if s.client.Transport == nil {
		s.ownedTransport = &http.Transport{Proxy: http.ProxyFromEnvironment, DialContext: (&net.Dialer{Timeout: fetchTimeout, KeepAlive: 30 * time.Second}).DialContext, ForceAttemptHTTP2: true, TLSHandshakeTimeout: fetchTimeout, IdleConnTimeout: 90 * time.Second}
		s.client.Transport = s.ownedTransport
	}
	s.client.Jar = nil
	// Keep any shorter borrowed timeout in the owned context, avoiding Client's fallible body-close timer wrapper.
	s.fetchTimeout = fetchTimeout
	if s.client.Timeout > 0 && s.client.Timeout < s.fetchTimeout {
		s.fetchTimeout = s.client.Timeout
	}
	s.client.Timeout = 0
	s.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return s, nil
}

func validActor(actor management.Grant) bool {
	return actor.Valid() && actor.Scope == (scope.Qualifier{})
}

func (s *Service) PutSource(ctx context.Context, id string, in SourceDefinition, actor management.Grant) (state SourceState, err error) {
	defer s.finishOperation(&err)
	if err := ctx.Err(); err != nil {
		return SourceState{}, err
	}
	if !validActor(actor) {
		return SourceState{}, management.ErrForbidden
	}
	in, valid := normalizeDefinition(in)
	if !valid || !validDefinition(id, in) {
		return SourceState{}, ErrInvalidSource
	}
	if in.Mode == "geoip_hosts" && !s.countryReady() {
		return SourceState{}, ErrCountryUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return SourceState{}, ErrClosed
	}
	prior := s.sources[id]
	if prior != nil && sameDefinition(prior.state.Definition, in) {
		return s.stateLocked(prior), nil
	}
	if prior == nil && len(s.sources) >= MaxSources {
		return SourceState{}, ErrSourceCapacity
	}
	next := &source{state: SourceState{ID: id, Definition: in, Actor: actor.Actor, Status: "pending", Pending: true}}
	if err := s.publishReplacementLocked(id, next, "", nil); err != nil {
		return SourceState{}, err
	}
	s.sources[id] = next
	s.cancelObsoleteLocked(prior)
	event := "accepted"
	if prior != nil {
		event = "updated"
	}
	s.audit(next, event, "")
	s.startLocked()
	s.signalLocked()
	return s.stateLocked(next), nil
}

func (s *Service) DeleteSource(ctx context.Context, id string, actor management.Grant) (didRemove bool, err error) {
	defer s.finishOperation(&err)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !validActor(actor) {
		return false, management.ErrForbidden
	}
	if !scope.IsSafeScopeID(id) {
		return false, ErrInvalidSource
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, ErrClosed
	}
	prior := s.sources[id]
	if prior == nil {
		return false, nil
	}
	if err := s.publishReplacementLocked(id, nil, "", nil); err != nil {
		return false, err
	}
	delete(s.sources, id)
	s.cancelObsoleteLocked(prior)
	removed := &source{state: SourceState{ID: id, Actor: actor.Actor}}
	s.audit(removed, "removed", "")
	s.signalLocked()
	return true, nil
}

// Publication and desired-state acceptance share the terminal fence. Publish is
// bounded preparation/install only, never HTTP/lookup I/O or a reentrant callback.
func (s *Service) publishReplacementLocked(id string, replacement *source, windowID string, replacementWindow *window) (err error) {
	defer func() {
		if recover() != nil {
			s.terminalLocked()
			err = ErrCritical
		}
	}()
	now := s.now()
	merged := make(map[netip.Prefix]time.Time)
	candidates := make(map[netip.Prefix]struct{})
	add := func(src *source) {
		if src == nil || !now.Before(src.state.FreshUntil) {
			return
		}
		for _, prefix := range src.candidates {
			candidates[prefix] = struct{}{}
		}
		for _, prefix := range src.state.Prefixes {
			deadline := src.deadline(prefix)
			if prior := merged[prefix]; now.Before(deadline) && prior.Before(deadline) {
				merged[prefix] = deadline
			}
		}
	}
	for key, src := range s.sources {
		if key != id {
			add(src)
		}
	}
	add(replacement)
	if len(candidates) > MaxAutomaticPrefixes {
		return ErrSourceCapacity
	}
	aggregate := Contributions{IPBlocks: make([]IPContribution, 0, len(merged))}
	for prefix, deadline := range merged {
		aggregate.IPBlocks = append(aggregate.IPBlocks, IPContribution{Prefix: prefix, ExpiresAt: deadline})
	}
	slices.SortFunc(aggregate.IPBlocks, func(a, b IPContribution) int { return a.Prefix.Compare(b.Prefix) })
	s.appendWindowsLocked(&aggregate, windowID, replacementWindow, now)
	if err := s.publish(aggregate); err != nil {
		return ErrPublish
	}
	if replacement != nil && !replacement.state.FreshUntil.IsZero() && !now.Before(replacement.state.FreshUntil) {
		replacement.candidates, replacement.promotions = nil, nil
		replacement.state.Prefixes, replacement.state.Promotions = nil, nil
	}
	s.retireExpiredSourcesLocked(id, now)
	s.appliedWindowsLocked(windowID, replacementWindow, now)
	return nil
}

func (s *Service) retireExpiredSourcesLocked(replacedID string, now time.Time) {
	for id, src := range s.sources {
		if id == replacedID || src.state.FreshUntil.IsZero() || now.Before(src.state.FreshUntil) || src.candidates == nil {
			continue
		}
		next := &source{state: src.state, nextAttempt: src.nextAttempt}
		next.state.Status, next.state.Prefixes, next.state.Promotions = "expired", nil, nil
		if s.inflight == src {
			s.cancelObsoleteLocked(src)
			next.state.Pending = false
			next.nextAttempt = now
		}
		// Reuse source-version fencing for any result carrying the retired cache.
		s.sources[id] = next
		s.audit(next, "expired", "stale")
	}
}

func (s *Service) startLocked() {
	if s.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.workers.Add(2)
	go func() { defer s.workers.Done(); defer s.finishOperation(nil); s.feedLoop(ctx) }()
	go func() { defer s.workers.Done(); defer s.finishOperation(nil); s.expiryLoop(ctx) }()
}

func (s *Service) signalLocked() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) cancelObsoleteLocked(src *source) {
	if src != nil && s.inflight == src && s.cancelFetch != nil {
		s.cancelFetch()
	}
}

func (s *Service) feedLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		for s.fetchNext(ctx) {
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-ticker.C:
		}
	}
}

func (s *Service) fetchNext(ctx context.Context) (again bool) {
	defer s.finishOperation(nil)
	var selected *source
	var fetchCtx context.Context
	var address string
	var cancel context.CancelFunc
	var candidate source
	func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return
		}
		now := s.now()
		for _, src := range s.sources {
			if src.nextAttempt.After(now) {
				continue
			}
			if selected == nil || src.nextAttempt.Before(selected.nextAttempt) || (src.nextAttempt.Equal(selected.nextAttempt) && src.state.ID < selected.state.ID) {
				selected = src
			}
		}
		if selected == nil {
			return
		}
		selected.nextAttempt = now.Add(selected.state.Definition.RefreshInterval)
		selected.state.Pending = true
		fetchCtx, cancel = context.WithTimeout(ctx, s.fetchTimeout)
		s.inflight, s.cancelFetch = selected, cancel
		address = selected.state.Definition.URL
		candidate = *selected
	}()
	if cancel == nil {
		return false
	}
	defer cancel()
	prefixes, err := s.acquire(fetchCtx, address)
	if err == nil && candidate.state.Definition.Mode == "geoip_hosts" {
		for _, prefix := range prefixes {
			if prefix.Bits() != prefix.Addr().BitLen() {
				err = ErrInvalidFeed
				break
			}
		}
	}
	if err == nil {
		candidate.candidates = prefixes
		candidate.state.Prefixes = prefixes
		candidate.state.FreshUntil = s.now().Add(candidate.state.Definition.MaxStale).UTC()
	}
	acquired := err == nil
	evaluated := candidate.state.Definition.Mode == "geoip_hosts" && s.now().Before(candidate.state.FreshUntil)
	if evaluated {
		if lookupErr := s.evaluateCountry(fetchCtx, &candidate); err == nil {
			err = lookupErr
		}
	}
	if fetchCtx.Err() != nil {
		acquired, evaluated, err = false, false, ErrFetch
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inflight, s.cancelFetch = nil, nil
	if s.closed || s.sources[selected.state.ID] != selected {
		return !s.closed
	}
	selected.state.Pending = false
	candidate.state.Pending = false
	if acquired || evaluated {
		if publishErr := s.publishReplacementLocked(selected.state.ID, &candidate, "", nil); publishErr != nil {
			err = publishErr
		} else {
			selected.state = candidate.state
			selected.candidates, selected.promotions = candidate.candidates, candidate.promotions
		}
		if s.failed {
			return false
		}
	}
	if err == nil && selected.candidates == nil {
		err = ErrFetch
	}
	if err == nil {
		selected.state.Status, selected.state.Outcome = "current", ""
		s.audit(selected, "active", "")
		return true
	}
	outcome := "acquisition"
	switch err {
	case ErrCountryLookup:
		outcome = "country_lookup"
	case ErrInvalidFeed:
		outcome = "invalid_feed"
	case ErrSourceCapacity:
		outcome = "capacity"
	case ErrPublish:
		outcome = "preparation"
	}
	status := "degraded"
	if !selected.state.FreshUntil.IsZero() && (selected.candidates == nil || !s.now().Before(selected.state.FreshUntil)) {
		status = "expired"
	}
	if selected.state.Status != status || selected.state.Outcome != outcome {
		s.audit(selected, status, outcome)
	}
	selected.state.Status, selected.state.Outcome = status, outcome
	return true
}

func (s *Service) expiryLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !s.expire() {
			return
		}
	}
}

func (s *Service) expire() bool {
	defer s.finishOperation(nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	now := s.now()
	changed := false
	for _, src := range s.sources {
		if !src.state.FreshUntil.IsZero() && !now.Before(src.state.FreshUntil) && src.candidates != nil {
			changed = true
		}
	}
	s.evaluateWindowsLocked(now, changed)
	return !s.closed
}

func (s *Service) stateLocked(src *source) SourceState {
	state := src.state
	state.Definition.Countries = slices.Clone(state.Definition.Countries)
	state.Prefixes = nil
	state.Promotions = nil
	now := s.now()
	if !state.FreshUntil.IsZero() && !now.Before(state.FreshUntil) {
		// Admission already stopped at the absolute deadline; say so instead
		// of a stale current/active label until the next reevaluation.
		state.Status = "expired"
		return state
	}
	for _, prefix := range src.state.Prefixes {
		if now.Before(src.deadline(prefix)) {
			state.Prefixes = append(state.Prefixes, prefix)
			if state.Definition.Mode == "geoip_hosts" {
				state.Promotions = append(state.Promotions, IPContribution{Prefix: prefix, ExpiresAt: src.deadline(prefix)})
			}
		}
	}
	return state
}

func (s *Service) Snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := State{Lifetime: "process_local", Closed: s.closed, Sources: make([]SourceState, 0, len(s.sources)), Windows: s.windowsLocked()}
	if s.failed {
		out.Outcome = "publication_uncertain"
	}
	for _, src := range s.sources {
		out.Sources = append(out.Sources, s.stateLocked(src))
	}
	slices.SortFunc(out.Sources, func(a, b SourceState) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return out
}

// Now reports the evaluation clock behind the deadline-accurate status
// projections. A consumer that reads admission-owner state after a snapshot
// uses it instead of a second wall clock, so an injected clock stays the
// single authority for whether an absolute deadline has passed.
func (s *Service) Now() time.Time {
	if s == nil {
		return time.Now()
	}
	return s.now()
}

func (s *Service) audit(src *source, event, outcome string) {
	count := len(s.stateLocked(src).Prefixes)
	guarded(func() {
		s.logger.Info("policy_automation", "event", event, "source", src.state.ID, "actor", src.state.Actor, "outcome", outcome, "prefixes", count)
	})
}

// Close fences publication before cancellation, joins outside policy/owner locks,
// and leaves installed absolute restrictions intact during process drain.
func (s *Service) Close() error {
	s.mu.Lock()
	s.closed = true
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	s.workers.Wait()
	s.cleanup.Do(func() {
		if s.ownedTransport != nil {
			if guarded(s.ownedTransport.CloseIdleConnections) {
				s.cleanupErr = ErrCleanup
			}
		}
	})
	return s.cleanupErr
}

// guarded deliberately discards panic values: Error and String may expose secrets.
func guarded(fn func()) (panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	fn()
	return false
}

func (s *Service) terminalLocked() {
	s.closed, s.failed = true, true
	for _, w := range s.windows {
		w.state.Status, w.state.Outcome = "degraded", "publication_uncertain"
	}
	if s.cancel != nil {
		s.cancel()
	}
}

func (s *Service) finishOperation(err *error) {
	fault := recover() != nil
	s.mu.Lock()
	if fault {
		s.terminalLocked()
	}
	failed := s.failed
	s.mu.Unlock()
	if !failed {
		return
	}
	if err != nil && (*err == nil || fault) {
		*err = ErrCritical
	}
	s.failureOnce.Do(func() {
		guarded(s.critical)
		guarded(func() { s.logger.Error("policy_automation", "event", "degraded", "outcome", "publication_uncertain") })
	})
}
