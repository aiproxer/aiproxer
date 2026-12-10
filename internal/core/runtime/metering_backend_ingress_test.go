package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/metering/checkpoint"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	accountingapp "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/app"
	accountingpreflight "github.com/aiproxer/aiproxer/internal/core/tokenaccounting/preflight"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
)

func TestFreezeBackendIngress_RejectsWidening(t *testing.T) {
	t.Parallel()
	authorized := aipapi.Call{
		ID: "r",
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("ok")},
		}},
	}
	snap, err := checkpoint.CaptureBackendIngress(checkpoint.BackendIngressInput{
		Call:         authorized,
		AttemptID:    "att",
		BLegID:       "b",
		CheckpointID: "cp",
		StreamID:     "s",
	})
	if err != nil {
		t.Fatal(err)
	}
	wide := aipapi.CloneCall(authorized)
	wide.Messages[0].Parts[0].Text = "widened"
	if err := snap.Billable.AssertNotWidened(wide); !errors.Is(err, checkpoint.ErrUnmeasuredWidening) {
		t.Fatalf("got %v", err)
	}
}

func TestMeteringCheckpoint_NormalOpenVersions(t *testing.T) {
	for _, mutate := range []bool{false, true} {
		name := "unchanged"
		if mutate {
			name = "post-ingress mutation"
		}
		t.Run(name, func(t *testing.T) {
			ex := TestExecutor()
			store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ex.Store = store
			ex.Bus = hooks.New(hooks.Config{SubmitHooks: []sdkhooks.SubmitHook{mutateSubmitHook{}}})
			holder := &checkpoint.RequestHolder{}
			countedBackend := false
			ex.Preflight = accountingpreflight.NewChecker(authorityAdmissionCountFunc(func(_ context.Context, in accountingapp.CountCallInput) (accountingapp.CountResult, error) {
				if len(holder.BackendIngress) > 0 {
					countedBackend = true
					for _, snap := range holder.BackendIngress {
						if err := snap.Billable.AssertNotWidened(in.Call); err != nil {
							t.Errorf("preflight received unexpected call version: %v", err)
						}
					}
					if mutate {
						in.Call.Messages[0].Parts[0].Text = "after-ingress"
					}
				}
				return accountingapp.CountResult{InputTokens: 3}, nil
			}), accountingpreflight.Config{Enabled: true, Mode: accountingpreflight.ModeStrict})
			opened := false
			ex.Backends = map[string]execbackend.Backend{
				"test": {Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming), Open: func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
					opened = true
					if got := call.Messages[0].Parts[0].Text; got != "after-submit" {
						t.Errorf("backend text = %q", got)
					}
					return aipapi.NewFixedEventStream([]aipapi.Event{{Kind: aipapi.EventResponseStarted}, {Kind: aipapi.EventResponseFinished}}), nil
				}},
			}
			ctx := withMeteringHolder(execctx.WithDetachedSession(t.Context(), execctx.DetachedSession{}), holder)
			stream, err := ex.Execute(ctx, &aipapi.Call{Route: aipapi.RouteIntent{Selector: "test:model"}, Messages: []aipapi.Message{{Role: aipapi.RoleUser, Parts: []aipapi.Part{aipapi.TextPart("before-submit")}}}})
			if err == nil {
				_, err = aipapi.Collect(ctx, stream)
			}
			if mutate {
				if !errors.Is(err, checkpoint.ErrUnmeasuredWidening) || opened {
					t.Fatalf("mutation: err=%v opened=%t", err, opened)
				}
			} else if err != nil || !opened {
				t.Fatalf("unchanged: err=%v opened=%t", err, opened)
			}
			if !countedBackend || holder.FrontendIngress == nil || len(holder.BackendIngress) != 1 {
				t.Fatal("expected both ingress versions and a post-capture count")
			}
			if got, ok := checkpoint.QuantityComponentValue(holder.FrontendIngress.Public.Quantities, metering.ComponentRequest); !ok || got != 1 {
				t.Fatalf("FE public request quantity=%d present=%t", got, ok)
			}
			for _, snap := range holder.BackendIngress {
				if snap.Billable.Version == 0 {
					t.Fatal("exposed preflight attempt must keep its backend content proof")
				}
			}
		})
	}
}

func TestOpenPathWidening_IndependentFingerprint(t *testing.T) {
	t.Parallel()
	openCall := aipapi.Call{
		ID: "r",
		Messages: []aipapi.Message{{
			Role:  aipapi.RoleUser,
			Parts: []aipapi.Part{aipapi.TextPart("ok")},
		}},
	}
	holder := &checkpoint.RequestHolder{}
	snap, err := holder.StoreBackendIngress(checkpoint.BackendIngressInput{
		Call:         openCall,
		AttemptID:    "b1",
		BLegID:       "b1",
		CheckpointID: "be",
		StreamID:     "be",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := snap.Billable.AssertNotWidened(openCall); err != nil {
		t.Fatalf("pre-mutation: %v", err)
	}
	openCall.Messages[0].Parts[0].Text = "widened after freeze"
	if err := holder.BackendIngressFor("b1").Billable.AssertNotWidened(openCall); !errors.Is(err, checkpoint.ErrUnmeasuredWidening) {
		t.Fatalf("post-mutation got %v", err)
	}
}
