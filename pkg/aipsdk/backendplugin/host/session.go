// Package host provides the supported public construction path for executable
// backend-plugin contract clients.
package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/promptcache"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// ProtocolViolationError preserves the distinction between malformed protocol
// frames and transport failures for internal host adapters.
type ProtocolViolationError struct{ Err error }

func (e *ProtocolViolationError) Error() string { return e.Err.Error() }
func (e *ProtocolViolationError) Unwrap() error { return e.Err }

// Session is the public host-facing configured connector boundary.
type Session struct {
	client     backendpluginv1.BackendPluginClient
	conn       *grpc.ClientConn
	instanceID string

	// maxClientFrameBytes is the configured ceiling, capped at the legacy
	// frame limit if the peer did not negotiate larger invocations.
	maxClientFrameBytes uint64

	negotiation backendplugin.Negotiation
	// execMu serializes Execute calls on one session: a pooled session is
	// shared across retained old-generation and new-generation execution, so
	// a second Execute must not enter while the first is held. It is held
	// across the RPC, but Close never takes it: Close waits for the active
	// stream to drain while observing its own context, so a held Execute can
	// no longer wedge Close past the caller's deadline.
	execMu sync.Mutex
	// lifecycleMu is intentionally short-lived: it only guards the lifecycle
	// registration below, never an in-flight RPC.
	lifecycleMu sync.Mutex
	lifecycle   *sessionLifecycle
	closeMu     sync.Mutex
	closed      bool
	closing     bool
	connClosed  bool
}

// sessionLifecycle tracks the one admitted Execute so Close can wait for the
// active stream to drain without holding a mutex across the RPC. Executes
// serialize on execMu, so at most one execution is ever active. A Close whose
// context expires first cancels it and tears down the transport instead of
// waiting forever; the plugin instance itself is left to a retrying Close
// because the server side keeps CloseInstance retryable.
type sessionLifecycle struct {
	done   chan struct{}
	cancel context.CancelFunc
}

func newSessionLifecycle() *sessionLifecycle {
	return &sessionLifecycle{}
}

// ensureLifecycle initializes the execute registry for sessions built outside
// the constructors. Both constructors initialize it eagerly; this only covers
// direct struct literals.
func (s *Session) ensureLifecycle() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.lifecycle == nil {
		s.lifecycle = newSessionLifecycle()
	}
}

// awaitDrain blocks until no Execute is in flight, the context expires, or the
// stream's own world ends. It never holds the session mutex while waiting.
func (s *Session) awaitDrain(ctx context.Context) error {
	for {
		// Cancellation is also a local disposal request for an idle session:
		// do not fall through to an RPC against an already-terminated plugin.
		if err := ctx.Err(); err != nil {
			return err
		}
		s.lifecycleMu.Lock()
		done := s.lifecycle.done
		s.lifecycleMu.Unlock()
		if done == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
		}
	}
}

// cancelInflight cancels the active Execute so a Close whose context expired
// can still release the transport. Later Close calls observe the cancelled
// execution draining and may proceed to CloseInstance.
func (s *Session) cancelInflight() {
	s.ensureLifecycle()
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.lifecycle.cancel != nil {
		s.lifecycle.cancel()
	}
}

// NewSession binds an already-created gRPC client to a host session. It is
// intended for standard-distribution composition tests; connector authors
// should normally use DialConfiguredSession.
func NewSessionForTesting(client backendpluginv1.BackendPluginClient, conn *grpc.ClientConn, instanceID string, negotiation backendplugin.Negotiation) *Session {
	return &Session{
		client: client, conn: conn, instanceID: instanceID,
		negotiation: negotiation,
		lifecycle:   newSessionLifecycle(),
	}
}

// DialConfiguredSession negotiates, configures, and resolves a plugin over an
// already authenticated connection. The caller owns conn until Close.
func DialConfiguredSession(ctx context.Context, conn net.Conn, instanceID, factoryKind string, configYAML []byte, secrets backendplugin.SecretBundle, policy backendplugin.RuntimePolicy) (*Session, backendplugin.ResolvedProfile, error) {
	if conn == nil {
		return nil, backendplugin.ResolvedProfile{}, fmt.Errorf("host: nil conn")
	}
	policy.DisableTransportRetries = true
	var once sync.Once
	dialer := func(context.Context, string) (net.Conn, error) {
		var out net.Conn
		err := net.ErrClosed
		once.Do(func() { out, err = conn, nil })
		if out == nil {
			return nil, err
		}
		return out, nil
	}
	// gRPC's idle timeout would close the only authenticated connection.
	// The one-shot dialer cannot reconnect; the host owns its lifetime.
	gc, err := grpc.NewClient("passthrough:///backendplugin",
		grpc.WithContextDialer(dialer),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithIdleTimeout(0),
	)
	if err != nil {
		return nil, backendplugin.ResolvedProfile{}, fmt.Errorf("host: grpc dial: %w", err)
	}
	transferred := false
	defer func() {
		if !transferred {
			_ = gc.Close()
		}
	}()
	client := backendpluginv1.NewBackendPluginClient(gc)
	offer := backendplugin.ProtocolOffer{
		Major: backendplugin.ProtocolMajorV2, Minor: backendplugin.ProtocolMinorRawToolResult,
		Features: []backendplugin.Feature{
			{Name: backendplugin.FeatureExactReasoningParts},
			{Name: backendplugin.FeatureOrderedItems},
			{Name: backendplugin.FeatureExactOpenResponsesFields},
			{Name: backendplugin.FeatureProxyOwnedSessionID},
			{Name: backendplugin.FeatureAccountingEvidence},
			{Name: backendplugin.FeatureAccountingEvidenceV2},
			{Name: backendplugin.FeatureSemanticExtensions},
			{Name: backendplugin.FeaturePromptCacheResidency},
			{Name: backendplugin.FeatureCancellationHandshake},
			{Name: backendplugin.FeatureReasoningEffortValues},
			{Name: backendplugin.FeatureStreamingBlobs},
			{Name: backendplugin.FeatureRawToolResult},
			{Name: backendplugin.FeatureConfiguredInvocationFrames},
			// The host-bound economic evidence contract is additive and never
			// required: a peer that predates it keeps negotiating the older
			// minor, and only a peer that opts in has its claim bound into the
			// host namespace.
			{Name: backendplugin.FeatureHostBoundEconomicEvidenceV2},
		},
		DisableTransportRetries: true,
	}
	negotiateRequest, err := backendplugin.ProtocolOfferToNegotiateRequest(offer)
	if err != nil {
		return nil, backendplugin.ResolvedProfile{}, fmt.Errorf("host: negotiation offer: %w", err)
	}
	resp, err := client.Negotiate(ctx, negotiateRequest)
	if err != nil {
		return nil, backendplugin.ResolvedProfile{}, fmt.Errorf("host: negotiate: %w", err)
	}
	if !resp.GetCompatible() {
		return nil, backendplugin.ResolvedProfile{}, fmt.Errorf("host: negotiate incompatible: %w: %s", backendplugin.ErrIncompatibleMajor, resp.GetRejectReason())
	}
	negotiated, err := backendplugin.NegotiationFromNegotiateResponse(resp)
	if err != nil {
		return nil, backendplugin.ResolvedProfile{}, fmt.Errorf("host: negotiate response: %w", err)
	}
	negotiated.NegotiatedMajor = negotiated.PluginMajor
	if err := backendplugin.ValidateNegotiationResult(offer, negotiated); err != nil {
		return nil, backendplugin.ResolvedProfile{}, fmt.Errorf("host: negotiate response validation: %w", err)
	}
	neg := resp
	_, err = client.Configure(ctx, backendplugin.ConfigureRequestToProto(backendplugin.ConfigureRequest{
		InstanceID: instanceID, FactoryKind: factoryKind, ConfigYAML: configYAML,
		Secrets: secrets, RuntimePolicy: policy, NegotiationToken: neg.GetNegotiationToken(),
	}))
	if err != nil {
		return nil, backendplugin.ResolvedProfile{}, fmt.Errorf("host: configure: %w", err)
	}
	negotiatedEnabled := append([]string(nil), negotiated.EnabledFeatures...)
	slices.Sort(negotiatedEnabled)
	frameCeiling := policy.ClientFrameCeiling()
	if !slices.Contains(negotiatedEnabled, backendplugin.FeatureConfiguredInvocationFrames) {
		frameCeiling = min(frameCeiling, backendplugin.DefaultMaxStreamFrameBytes)
	}
	s := &Session{client: client, conn: gc, instanceID: instanceID, maxClientFrameBytes: frameCeiling, lifecycle: newSessionLifecycle(), negotiation: backendplugin.Negotiation{
		Compatible: negotiated.Compatible, NegotiatedMinor: negotiated.NegotiatedMinor, NegotiatedMajor: negotiated.NegotiatedMajor,
		EnabledFeatures: negotiatedEnabled, PluginMajor: negotiated.PluginMajor,
		PluginMinor: negotiated.PluginMinor, PluginFeatures: negotiated.PluginFeatures, TransportPolicy: negotiated.TransportPolicy,
	}}
	profile, err := s.Resolve(ctx, nil)
	if err != nil {
		_ = s.Close(ctx)
		return nil, backendplugin.ResolvedProfile{}, fmt.Errorf("host: resolve: %w", err)
	}
	transferred = true
	return s, profile, nil
}

// Negotiation returns the protocol outcome bound at dial time.
func (s *Session) Negotiation() backendplugin.Negotiation { return s.negotiation }

// Describe returns the plugin's runtime factory descriptor over the
// configured session. Hosts compare it against the packaged manifest at
// activation so a process whose runtime exports disagree with its admission
// metadata fails closed before publication.
func (s *Session) Describe(ctx context.Context) (backendplugin.PluginDescriptor, error) {
	resp, err := s.client.Describe(ctx, &backendpluginv1.DescribeRequest{})
	if err != nil {
		return backendplugin.PluginDescriptor{}, err
	}
	descriptor, err := backendplugin.PluginDescriptorFromProto(resp.GetDescriptor_())
	if err != nil {
		return backendplugin.PluginDescriptor{}, err
	}
	return descriptor, nil
}

func (s *Session) Resolve(ctx context.Context, modelID *string) (backendplugin.ResolvedProfile, error) {
	req := &backendpluginv1.ResolveProfileRequest{InstanceId: s.instanceID}
	if modelID != nil {
		req.ModelId = modelID
	}
	resp, err := s.client.ResolveProfile(ctx, req)
	if err != nil {
		return backendplugin.ResolvedProfile{}, err
	}
	// Strip unsolicited facts before conversion: an unnegotiated peer's
	// declaration is unproven and may be malformed. Decoding it first would
	// turn unsolicited bytes into a legacy ResolveProfile failure instead of
	// ignoring the unsolicited declaration. The host is the trust boundary
	// for third-party executable plugins.
	if wire := resp.GetProfile(); wire != nil && !backendplugin.ReasoningEffortValuesNegotiated(s.negotiation) {
		wire.ReasoningEffortValues = nil
	}
	profile, err := backendplugin.ResolvedProfileFromProto(resp.GetProfile())
	if err != nil {
		return backendplugin.ResolvedProfile{}, err
	}
	// Defense in depth: the converted profile must never carry unnegotiated
	// facts even if a future conversion path preserves them.
	if !backendplugin.ReasoningEffortValuesNegotiated(s.negotiation) {
		profile.ReasoningEffortValues = nil
	}
	return profile, nil
}

func (s *Session) ListModels(ctx context.Context, maxModels uint32) (backendplugin.ListModelsResponse, error) {
	resp, err := s.client.ListModels(ctx, &backendpluginv1.ListModelsRequest{InstanceId: s.instanceID, MaxModels: maxModels})
	if err != nil {
		return backendplugin.ListModelsResponse{}, err
	}
	return backendplugin.ListModelsResponseFromProto(resp)
}

// Execute forwards the public DTO stream through the gRPC host session.
//
// Executes serialize on one session and with Close through the session
// lifecycle: Close waits for the active stream to drain before tearing down
// the transport, and each Execute registers a cancellation that a
// deadline-bound Close can trigger. The lifecycle mutex is only held for
// registration, never across the RPC; the execMu serialization below is what
// Close deliberately does not take.
func (s *Session) Execute(stream backendplugin.ExecuteStream) (err error) {
	defer recoverExecutePanic("execute_receive", &err)
	s.closeMu.Lock()
	closed := s.closed || s.closing
	s.closeMu.Unlock()
	if closed {
		return fmt.Errorf("host: session is closed")
	}

	s.execMu.Lock()
	defer s.execMu.Unlock()

	s.ensureLifecycle()
	callerCtx := stream.Context()
	ctx, cancel := context.WithCancel(callerCtx)
	// Admission and Close's closing gate are one critical section: an Execute
	// either registers its lifecycle claim before Close begins draining, or it
	// observes closing/closed and never enters the configured instance.
	s.closeMu.Lock()
	if s.closed || s.closing {
		s.closeMu.Unlock()
		cancel()
		return fmt.Errorf("host: session is closed")
	}
	s.lifecycleMu.Lock()
	done := make(chan struct{})
	s.lifecycle.done = done
	s.lifecycle.cancel = cancel
	s.lifecycleMu.Unlock()
	s.closeMu.Unlock()
	defer func() {
		cancel()
		s.lifecycleMu.Lock()
		close(done)
		s.lifecycle.done = nil
		s.lifecycle.cancel = nil
		s.lifecycleMu.Unlock()
	}()

	closer, _ := stream.(backendplugin.OptionalExecuteStreamCloser)
	closeStream := sync.OnceValue(func() (closeErr error) {
		defer recoverExecutePanic("execute_stream_close", &closeErr)
		if closer != nil {
			_ = closer.Close()
		}
		return nil
	})
	defer func() {
		if closeErr := closeStream(); closeErr != nil {
			if err == nil {
				err = closeErr
			} else {
				err = executeCleanupPanic{primary: err}
			}
		}
	}()

	gs, err := s.client.Execute(ctx)
	if err != nil {
		return mapSessionError(err, false)
	}
	// The gRPC client stream forbids concurrent SendMsg and CloseSend: the
	// input pump below Sends while the receive loop below CloseSends once the
	// terminal frame arrives. Serialize the two so they never overlap; the
	// Once additionally collapses the pump-deferred and terminal CloseSend
	// into a single call with no change to cancellation or retry semantics.
	var sendMu sync.Mutex
	send := func(msg *backendpluginv1.ExecuteClientFrame) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return gs.Send(msg)
	}
	closeSend := sync.OnceValue(func() (closeErr error) {
		defer recoverExecutePanic("execute_transport_close_send", &closeErr)
		sendMu.Lock()
		defer sendMu.Unlock()
		_ = gs.CloseSend()
		return nil
	})
	// One report from the input loop and one from its half-close. Publish each
	// before cancelling the RPC so Recv can distinguish a fault from cancellation.
	errCh := make(chan error, 2)
	report := func(e error) {
		if e != nil {
			errCh <- e
			cancel()
		}
	}
	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		report(pumpExecuteInput(ctx, s.clientFrameLimit(), s.negotiation, stream, send))
		report(closeSend())
	}()
	closePump := sync.OnceFunc(func() {
		cancel()
		// Only a successful optional close gives us an unblock seam for
		// the caller-owned Recv. A panicking Close must not strand Execute.
		if closeStream() == nil && closer != nil {
			<-pumpDone
		}
	})
	defer closePump()

	terminal := false
	for {
		msg, recvErr := gs.Recv()
		if recvErr != nil {
			closePump()
			peer := executeInputError(errCh)
			if _, panicked := peer.(executeHostPanic); panicked {
				return peer
			}
			if ctxErr := callerCtx.Err(); ctxErr != nil {
				return ctxErr
			}
			if peer != nil {
				return mapSessionError(peer, terminal)
			}
			return mapSessionError(recvErr, terminal)
		}
		frame, convErr := backendplugin.ServerFrameFromProto(msg)
		if convErr != nil {
			closePump()
			return &ProtocolViolationError{Err: convErr}
		}
		if frame.AccountingV2 != nil && !backendplugin.AccountingEvidenceV2Negotiated(s.negotiation) {
			closePump()
			return &ProtocolViolationError{Err: backendplugin.ErrAccountingEvidenceV2Unsupported}
		}
		if terminal {
			closePump()
			return &ProtocolViolationError{Err: fmt.Errorf("session: unexpected server frame after terminal")}
		}
		if frame.Kind == backendplugin.ServerFrameTerminal {
			terminal = true
		}
		if sendErr := stream.Send(frame); sendErr != nil {
			closePump()
			return sendErr
		}
		if terminal {
			if closeErr := closeSend(); closeErr != nil {
				return closeErr
			}
		}
	}
}

func (s *Session) Cancel(ctx context.Context, invocation backendplugin.Invocation) error {
	stream := &cancelStream{ctx: ctx, frames: []backendplugin.ClientFrame{{Kind: backendplugin.ClientFrameStart, InstanceID: s.instanceID, Invocation: &invocation}, {Kind: backendplugin.ClientFrameCancel, InstanceID: s.instanceID, CancelReason: backendplugin.CancelReasonClient}}}
	err := s.Execute(stream)
	if !stream.cancelSent {
		return fmt.Errorf("adapter: cancellation frame was not transmitted")
	}
	return err
}

func (s *Session) Close(ctx context.Context) error {
	// Close serializes with active executes: it waits for the in-flight
	// stream to drain before entering the configured instance, so the
	// transport is never torn down underneath a running Execute. Unlike the
	// previous mutex-held design, the wait observes the caller's context: a
	// Close whose deadline expires first cancels the in-flight executes,
	// releases the transport, and returns the context error without closing
	// the plugin instance. The server keeps CloseInstance retryable, so a
	// later Close can still complete the instance close.
	s.ensureLifecycle()
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil
	}
	s.closing = true
	s.closeMu.Unlock()
	if err := s.awaitDrain(ctx); err != nil {
		s.cancelInflight()
		s.closeTransport()
		return err
	}
	if _, err := s.client.CloseInstance(ctx, &backendpluginv1.CloseInstanceRequest{InstanceId: s.instanceID}); err != nil {
		return err
	}
	s.closeMu.Lock()
	s.closed = true
	s.closeMu.Unlock()
	s.closeTransport()
	return nil
}

// closeTransport releases the gRPC client connection exactly once. It is safe
// to call while RPCs are in flight: they fail with cancellation errors that
// the session error mapping already handles.
func (s *Session) closeTransport() {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.connClosed || s.conn == nil {
		return
	}
	s.connClosed = true
	_ = s.conn.Close()
}

// CountTokens forwards the optional token-counting operation.
func (s *Session) CountTokens(ctx context.Context, req backendplugin.CountTokensRequest) (backendplugin.CountTokensResponse, error) {
	wire, err := backendplugin.CountTokensRequestToProto(req)
	if err != nil {
		return backendplugin.CountTokensResponse{}, err
	}
	resp, err := s.client.CountTokens(ctx, wire)
	if err != nil {
		return backendplugin.CountTokensResponse{}, err
	}
	return backendplugin.CountTokensResponseFromProto(resp)
}

// RenewPromptCache forwards the optional instance-scoped control operation.
func (s *Session) RenewPromptCache(ctx context.Context, req promptcache.RenewRequest) (promptcache.RenewResponse, error) {
	if !backendplugin.PromptCacheNegotiated(s.negotiation) {
		return promptcache.RenewResponse{Result: promptcache.RenewResult{Status: promptcache.Unsupported}}, backendplugin.ErrPromptCacheUnsupported
	}
	if err := req.Validate(); err != nil {
		return promptcache.RenewResponse{}, err
	}
	resp, err := s.client.RenewPromptCache(ctx, &backendpluginv1.RenewPromptCacheRequest{InstanceId: s.instanceID, Handle: append([]byte(nil), req.Handle...), OperationId: req.OperationID})
	if err != nil {
		return promptcache.RenewResponse{}, err
	}
	return backendplugin.PromptCacheRenewResponseFromProto(resp)
}

// ReleasePromptCache forwards the optional local-forget operation.
func (s *Session) ReleasePromptCache(ctx context.Context, req promptcache.ReleaseRequest) error {
	if !backendplugin.PromptCacheNegotiated(s.negotiation) {
		return backendplugin.ErrPromptCacheUnsupported
	}
	if err := req.Validate(); err != nil {
		return err
	}
	_, err := s.client.ReleasePromptCache(ctx, &backendpluginv1.ReleasePromptCacheRequest{InstanceId: s.instanceID, Handle: append([]byte(nil), req.Handle...)})
	return err
}

// FinalizeBilling forwards the optional billing-finalization operation.
func (s *Session) FinalizeBilling(ctx context.Context, req backendplugin.FinalizeBillingRequest) (backendplugin.FinalizeBillingResponse, error) {
	resp, err := s.client.FinalizeBilling(ctx, backendplugin.FinalizeBillingRequestToProto(req))
	if err != nil {
		return backendplugin.FinalizeBillingResponse{}, err
	}
	out, err := backendplugin.FinalizeBillingResponseFromProto(resp)
	if err != nil {
		return backendplugin.FinalizeBillingResponse{}, err
	}
	if len(out.AccountingV2) != 0 && !backendplugin.AccountingEvidenceV2Negotiated(s.negotiation) {
		return backendplugin.FinalizeBillingResponse{}, backendplugin.ErrAccountingEvidenceV2Unsupported
	}
	return out, nil
}

// executeHostPanic is deliberately private: it crosses the SDK boundary as a
// safe Execute error, not a wire error or a new plugin ABI type.
type executeHostPanic string

func (p executeHostPanic) Error() string { return "host: isolated panic in " + string(p) }

// ConnectorHostPanic distinguishes a local fault from caller cancellation.
func (executeHostPanic) ConnectorHostPanic() {}

// executeCleanupPanic keeps the primary error authoritative while allowing
// the host to invalidate the generation independently of its classification.
type executeCleanupPanic struct{ primary error }

func (p executeCleanupPanic) Error() string     { return p.primary.Error() }
func (p executeCleanupPanic) Unwrap() error     { return p.primary }
func (executeCleanupPanic) ConnectorHostPanic() {}

func recoverExecutePanic(operation string, err *error) {
	if recover() != nil {
		*err = executeHostPanic(operation)
	}
}

// clientFrameLimit resolves the declared client-frame ceiling. A session built
// without a configured policy (tests, legacy callers) keeps the ABI default.
func (s *Session) clientFrameLimit() uint64 {
	if s == nil || s.maxClientFrameBytes == 0 {
		return backendplugin.DefaultMaxMessageBytes
	}
	return s.maxClientFrameBytes
}

func pumpExecuteInput(ctx context.Context, maxClientFrameBytes uint64, neg backendplugin.Negotiation, stream backendplugin.ExecuteStream, send func(*backendpluginv1.ExecuteClientFrame) error) (err error) {
	defer recoverExecutePanic("execute_input", &err)
	for ctx.Err() == nil {
		frame, err := stream.Recv()
		if err == nil {
			err = backendplugin.ValidateClientFrameSize(frame, maxClientFrameBytes)
		}
		if err == nil {
			var msg *backendpluginv1.ExecuteClientFrame
			msg, err = backendplugin.ClientFrameToProto(frame)
			if err == nil {
				err = send(msg)
			}
		}
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
	return nil
}

func executeInputError(ch <-chan error) error {
	var first error
	for {
		select {
		case err := <-ch:
			if _, panicked := err.(executeHostPanic); panicked {
				return err
			}
			if first == nil {
				first = err
			}
		default:
			return first
		}
	}
}

func mapSessionError(err error, terminal bool) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if st, ok := status.FromError(err); ok {
		if st.Code() == codes.Canceled {
			return context.Canceled
		}
		if st.Code() == codes.DeadlineExceeded && !terminal {
			return context.DeadlineExceeded
		}
		if terminal && (st.Code() == codes.Unavailable || st.Code() == codes.DeadlineExceeded || st.Code() == codes.Unknown || st.Code() == codes.Internal || st.Code() == codes.Aborted) {
			return nil
		}
	}
	if errors.Is(err, io.EOF) {
		if terminal {
			return nil
		}
		return backendplugin.ModeError{Code: "transport_death"}
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.Unavailable, codes.DeadlineExceeded, codes.Unknown, codes.Internal, codes.Aborted:
			if terminal {
				return nil
			}
			return backendplugin.ModeError{Code: "transport_death"}
		}
	}
	if !terminal {
		return backendplugin.ModeError{Code: "transport_death"}
	}
	return err
}

type cancelStream struct {
	ctx        context.Context
	frames     []backendplugin.ClientFrame
	pos        int
	cancelSent bool
}

func (s *cancelStream) Context() context.Context { return s.ctx }
func (s *cancelStream) Recv() (backendplugin.ClientFrame, error) {
	if s.pos >= len(s.frames) {
		return backendplugin.ClientFrame{}, io.EOF
	}
	frame := s.frames[s.pos]
	s.pos++
	if frame.Kind == backendplugin.ClientFrameCancel {
		s.cancelSent = true
	}
	return frame, nil
}
func (s *cancelStream) Send(backendplugin.ServerFrame) error { return nil }

var _ interface {
	Resolve(context.Context, *string) (backendplugin.ResolvedProfile, error)
	ListModels(context.Context, uint32) (backendplugin.ListModelsResponse, error)
	Execute(backendplugin.ExecuteStream) error
	Cancel(context.Context, backendplugin.Invocation) error
	Close(context.Context) error
	Negotiation() backendplugin.Negotiation
} = (*Session)(nil)

var (
	_ backendplugin.TokenCounter          = (*Session)(nil)
	_ backendplugin.BillingFinalizer      = (*Session)(nil)
	_ backendplugin.PromptCacheController = (*Session)(nil)
)
