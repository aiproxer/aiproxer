package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/usageevidence"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// TestProviderTransportHandoffRequiresBillingOwner pins the scope of the
// caller-cancel evidence window. Only an executor with an attached billing
// owner settles provider usage, so only it may keep the transport alive past a
// caller cancellation. Without an owner the cancellation keeps the established
// immediate teardown: the provider context is canceled synchronously with the
// request and the stream is not kept for an evidence read.
func TestProviderTransportHandoffRequiresBillingOwner(t *testing.T) {
	t.Parallel()
	t.Run("unbilled", func(t *testing.T) {
		t.Parallel()
		runProviderTransportGateCase(t, "unbilled")
	})
	t.Run("billed-leg-observer", func(t *testing.T) {
		t.Parallel()
		runProviderTransportGateCase(t, "billed-leg-observer")
	})
	t.Run("billed-terminal-sink-only", func(t *testing.T) {
		t.Parallel()
		runProviderTransportGateCase(t, "billed-terminal-sink-only")
	})
}

func runProviderTransportGateCase(t *testing.T, mode string) {
	t.Helper()
	st, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ex := TestExecutor()
	switch mode {
	case "unbilled":
		// No settlement owner at all.
		ex.TerminalUsageSink = nil
		ex.BillingLegObserver = nil
	case "billed-leg-observer":
		// Legacy billing attached through the leg observer only.
		ex.TerminalUsageSink = nil
		ex.BillingLegObserver = BillingLegObserverFunc(func(context.Context, usageevidence.CallLegUsageRecord) {})
	case "billed-terminal-sink-only":
		// TestExecutor already wires the terminal usage sink and no observer.
	default:
		t.Fatalf("unknown gate mode %q", mode)
	}
	billed := mode != "unbilled"
	ex.Store = st
	ex.Bus = hooks.New(hooks.Config{})
	ex.Rand = routing.NewSeededRng(1)

	var openCtx context.Context
	ex.Backends = map[string]execbackend.Backend{
		"b": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(ctx context.Context, _ aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				openCtx = ctx
				return &gateStallingStream{openCtx: ctx}, nil
			},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := ex.Execute(ctx, &aipapi.Call{
		Session: aipapi.SessionRef{ContinuityKey: "transport-gate"},
		Route:   aipapi.RouteIntent{Selector: "b:m"},
		Items:   []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	defer func() { _ = stream.Close() }()
	if openCtx == nil {
		t.Fatal("backend Open was never reached")
	}

	cancel()
	if billed {
		// The transport is detached and the evidence window is open: it must
		// not follow the caller cancellation immediately.
		if err := openCtx.Err(); err != nil {
			t.Fatalf("billed transport canceled immediately: %v", err)
		}
		select {
		case <-openCtx.Done():
		case <-time.After(cancelProviderEvidenceBudget + time.Second):
			t.Fatal("billed transport was not canceled at the evidence bound")
		}
		return
	}
	if err := openCtx.Err(); err == nil {
		t.Fatal("unbilled transport did not cancel with the request context")
	}
}

// gateStallingStream blocks until the transport it was opened on is canceled,
// so the only actor that can end it is the transport owner under test.
type gateStallingStream struct {
	openCtx context.Context
}

func (s *gateStallingStream) Recv(context.Context) (aipapi.Event, error) {
	<-s.openCtx.Done()
	return aipapi.Event{}, s.openCtx.Err()
}

func (s *gateStallingStream) Close() error { return nil }

func (s *gateStallingStream) Cancel(context.Context, aipapi.CancelCause) aipapi.CancelResult {
	return aipapi.CancelResult{Mode: aipapi.CancelModeCloseOnly}
}
