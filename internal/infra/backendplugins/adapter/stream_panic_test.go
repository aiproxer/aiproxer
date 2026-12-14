package adapter

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	backendpluginv1 "github.com/aiproxer/aiproxer/api/backendplugin/v1"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin/host"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/promptcache"
	"google.golang.org/grpc"
)

func TestManagedStream_ContainsHostPanics(t *testing.T) {
	t.Parallel()
	const env = "AIP_TEST_ADAPTER_HOST_PANIC"
	if fault := os.Getenv(env); fault != "" {
		testAdapterHostPanic(t, fault)
		return
	}
	for _, fault := range []string{"execute_precommit", "execute_postcommit", "invalidation", "stderr"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestManagedStream_ContainsHostPanics$")
			cmd.Env = append(os.Environ(), env+"="+fault)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("host fault %s: %v\n%s", fault, err, out)
			}
		})
	}
}

func TestManagedStream_CanceledSDKPanicStillInvalidates(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{})
	client := canceledPanicClient{entered: entered, cancelRecv: true}
	session := host.NewSessionForTesting(client, nil, "instance", backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems, EnabledFeatures: []string{backendplugin.FeatureOrderedItems}})
	var invalidations atomic.Int32
	stream := openPanicTestStream(ctx, t, executeOnlySession{execute: func(stream backendplugin.ExecuteStream) error {
		return session.Execute(panicClosingStream{ExecuteStream: stream})
	}}, Options{InvalidateGeneration: func() { invalidations.Add(1) }, Negotiation: backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems, EnabledFeatures: []string{backendplugin.FeatureOrderedItems}}})

	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if got := invalidations.Load(); got != 1 {
		t.Fatalf("SDK panic was masked by cancellation: invalidations = %d, want 1", got)
	}
	select {
	case err := <-stream.errCh:
		var failure *ClassifiedError
		if !errors.As(err, &failure) || failure.Code != "canceled" || failure.Retryable {
			t.Fatalf("cleanup panic displaced caller cancellation: %v", err)
		}
	default:
		t.Fatal("Execute failure was not published")
	}
}

type canceledPanicClient struct {
	backendpluginv1.BackendPluginClient
	entered    chan<- struct{}
	cancelRecv bool
}

type panicClosingStream struct{ backendplugin.ExecuteStream }

func (s panicClosingStream) Close() error {
	panic(adapterPanicPayload)
}

func (c canceledPanicClient) Execute(ctx context.Context, _ ...grpc.CallOption) (backendpluginv1.BackendPlugin_ExecuteClient, error) {
	return canceledPanicRPC{ctx: ctx, entered: c.entered, cancelRecv: c.cancelRecv}, nil
}

type canceledPanicRPC struct {
	backendpluginv1.BackendPlugin_ExecuteClient
	ctx        context.Context
	entered    chan<- struct{}
	cancelRecv bool
}

func (s canceledPanicRPC) Send(*backendpluginv1.ExecuteClientFrame) error { return nil }
func (s canceledPanicRPC) CloseSend() error                               { return nil }
func (s canceledPanicRPC) Recv() (*backendpluginv1.ExecuteServerFrame, error) {
	close(s.entered)
	<-s.ctx.Done()
	if s.cancelRecv {
		return nil, s.ctx.Err()
	}
	panic(adapterPanicPayload)
}

const adapterPanicPayload = "test-private-adapter-panic-payload"

func testAdapterHostPanic(t *testing.T, fault string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	postCommit := fault == "execute_postcommit"
	ready := make(chan struct{})
	unrelatedReady := make(chan struct{})
	unrelatedRelease := make(chan struct{})
	unrelated := openPanicTestStream(ctx, t, executeOnlySession{execute: func(stream backendplugin.ExecuteStream) error {
		close(unrelatedReady)
		select {
		case <-unrelatedRelease:
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
		if err := stream.Send(backendplugin.ServerFrame{Kind: backendplugin.ServerFrameAccepted}); err != nil {
			return err
		}
		return stream.Send(backendplugin.ServerFrame{
			Kind: backendplugin.ServerFrameTerminal, Sequence: 1,
			Terminal: &backendplugin.Terminal{Status: backendplugin.TerminalSuccess},
		})
	}}, Options{InvalidateGeneration: func() { panic("unrelated generation invalidated") }, Negotiation: backendplugin.Negotiation{Compatible: true, NegotiatedMajor: backendplugin.ProtocolMajorV2, PluginMajor: backendplugin.ProtocolMajorV2, NegotiatedMinor: backendplugin.ProtocolMinorOrderedItems, EnabledFeatures: []string{backendplugin.FeatureOrderedItems}}})
	select {
	case <-unrelatedReady:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var invalidations atomic.Int32
	neg := hostBoundNegotiation()
	neg.EnabledFeatures = append(neg.EnabledFeatures, backendplugin.FeatureAccountingEvidence, backendplugin.FeaturePromptCacheResidency)
	bound := make(chan struct{})
	claim := hostBoundClaim(t, "observed-local-id", "observed-source-event")
	opt := Options{InvalidateGeneration: func() {
		invalidations.Add(1)
		if fault == "invalidation" {
			panic(adapterPanicPayload)
		}
	}, Negotiation: neg}
	if fault == "stderr" {
		opt.Stderr = panicStderr{ready: ready}
	}
	affected := openPanicTestStream(ctx, t, executeOnlySession{execute: func(stream backendplugin.ExecuteStream) error {
		close(ready)
		if postCommit {
			select {
			case <-bound:
			case <-stream.Context().Done():
				return stream.Context().Err()
			}
			if err := sendPanicTestEvidence(stream, &claim); err != nil {
				return err
			}
		}
		switch fault {
		case "stderr":
			<-stream.Context().Done()
			return stream.Context().Err()
		case "invalidation":
			return io.ErrUnexpectedEOF
		default:
			panic(adapterPanicPayload)
		}
	}}, opt)

	if postCommit {
		affected.BindEconomicEvidence(hostBoundIdentity())
		close(bound)
		event, err := affected.Recv(ctx)
		if err != nil || event.Kind != aipapi.EventTextDelta {
			t.Fatalf("already observed content was lost: kind=%q err=%v", event.Kind, err)
		}
	}
	_, err := affected.Recv(ctx)
	var failure *ClassifiedError
	if !errors.As(err, &failure) || failure.Code != "transport" || failure.Retryable == postCommit ||
		failure.OutputCommitted != postCommit || strings.Contains(err.Error(), adapterPanicPayload) {
		t.Fatalf("want safe transport failure (committed=%v), got %v", postCommit, err)
	}
	if err := affected.Close(); err != nil {
		t.Fatal(err)
	}
	if got := invalidations.Load(); got != 1 {
		t.Fatalf("invalidated affected generation %d times, want 1", got)
	}
	select {
	case <-affected.promptCacheOutcomeClosed:
	default:
		t.Fatal("prompt-cache outcome still open after Execute failure")
	}
	if postCommit {
		ev := affected.DrainUsageEvidence()
		if len(ev) != 1 || ev[0].InputTokens != 13 || ev[0].Accounting.DedupeKey != "observed-provider-usage" {
			t.Fatalf("observed provider usage lost: %+v", ev)
		}
		v2 := affected.DrainAccountingEvidenceV2()
		if len(v2) != 1 || len(v2[0].Observation.Measures) != 1 ||
			v2[0].Observation.Measures[0].Value == nil || v2[0].Observation.Measures[0].Value.Coefficient != "2" {
			t.Fatalf("observed V2 usage lost: %+v", v2)
		}
		if got := affected.DrainPromptCacheObservations(); len(got) != 0 {
			t.Fatalf("attempt without a successful terminal exposed cache observations: %+v", got)
		}
	}
	close(unrelatedRelease)
	if _, err := unrelated.Recv(ctx); !errors.Is(err, io.EOF) || !unrelated.terminalSeen.Load() {
		t.Fatalf("unrelated connector did not complete: %v", err)
	}
}

func sendPanicTestEvidence(stream backendplugin.ExecuteStream, claim *backendplugin.AccountingEvidenceV2) error {
	tokens := int64(13)
	delta := "delivered"
	frames := []backendplugin.ServerFrame{
		{Kind: backendplugin.ServerFrameAccepted},
		{Kind: backendplugin.ServerFrameAccountingEvidence, Sequence: 1, Accounting: &backendplugin.AccountingEvidence{
			InputTokens: &tokens, Presence: backendplugin.UsagePresence{InputTokens: true},
			Source: backendplugin.AccountingSourceProviderReported, Authority: backendplugin.AccountingAuthorityAuthoritative,
			Plane: backendplugin.AccountingPlaneProviderBillable, DedupeKey: "observed-provider-usage",
		}},
	}
	if claim != nil {
		start, err := stream.Recv()
		if err != nil {
			return err
		}
		inv := start.Invocation
		claim.Observation.Subject.BLegID = inv.BLegID
		claim.Observation.Correlation.BLegID = inv.BLegID
		frames = append(frames,
			backendplugin.ServerFrame{Kind: backendplugin.ServerFrameAccountingEvidence, AccountingV2: claim},
			backendplugin.ServerFrame{Kind: backendplugin.ServerFramePromptCacheObservation, PromptCacheObservation: &promptcache.Observation{
				ALegID: inv.ALegID, BLegID: inv.BLegID, BackendInstanceID: "instance",
				TargetID: "observed-cache", GenerationID: "generation",
				Lifecycle: promptcache.LifecycleSlidingExpiry, Timing: promptcache.Timing{ObservedAt: time.Unix(1, 0).UTC()},
				Renewable: true, Handle: promptcache.Handle("observed-handle"), Evidence: promptcache.CacheEvidence{TotalTokens: &tokens},
			}},
		)
	}
	frames = append(frames, backendplugin.ServerFrame{Kind: backendplugin.ServerFrameEvent, Event: &backendplugin.CanonicalEvent{Kind: backendplugin.EventTextDelta, Delta: &delta}})
	for i, frame := range frames {
		frame.Sequence = uint64(i)
		if err := stream.Send(frame); err != nil {
			return err
		}
	}
	return nil
}

func openPanicTestStream(ctx context.Context, t *testing.T, session ExecuteSession, opt Options) *managedStream {
	t.Helper()
	opt.InstanceID = "instance"
	s, err := openStream(ctx, session, opt, testCallWithMessages("panic-request"), routing.AttemptCandidate{
		Key: "fake:fake-model", Primary: routing.Primary{Backend: "fake", Model: "fake-model"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	stream, ok := s.(*managedStream)
	if !ok {
		t.Fatalf("unexpected stream type %T", s)
	}
	return stream
}

type executeOnlySession struct {
	ExecuteSession
	execute func(backendplugin.ExecuteStream) error
}

func (s executeOnlySession) Execute(stream backendplugin.ExecuteStream) error {
	return s.execute(stream)
}

type panicStderr struct{ ready <-chan struct{} }

func (s panicStderr) Read([]byte) (int, error) {
	<-s.ready
	panic(adapterPanicPayload)
}
