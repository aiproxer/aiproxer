package runtime_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	aipcont "github.com/aiproxer/aiproxer/pkg/aipsdk/continuation"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
)

type disableAdminPinnedProviderHook struct{ disabled *atomic.Bool }

func (disableAdminPinnedProviderHook) ID() string { return "disable-admin-pinned-provider" }
func (disableAdminPinnedProviderHook) Order() int { return 0 }
func (disableAdminPinnedProviderHook) FailureMode() sdkhooks.FailureMode {
	return sdkhooks.FailClosed
}

func (h disableAdminPinnedProviderHook) HandleRequestParts(context.Context, *aipapi.Call, sdkhooks.PartMeta) error {
	h.disabled.Store(true)
	return nil
}

// TestPinnedContinuationAdminSkippedProviderIsNotPinRejection proves an
// administratively disabled pinned candidate is not reported as a missing
// parent: the route included a matching candidate and the rejection came from
// the fallback candidate's pin check after the matching candidate was skipped.
func TestPinnedContinuationAdminSkippedProviderIsNotPinRejection(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"before-plan", "request-hook"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			store, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var disabled atomic.Bool
			var reqHooks []sdkhooks.RequestPartHook
			if stage == "before-plan" {
				disabled.Store(true)
			} else {
				reqHooks = append(reqHooks, disableAdminPinnedProviderHook{disabled: &disabled})
			}
			var opensA, opensB atomic.Int32
			ex := runtime.TestExecutor()
			ex.Store = store
			ex.Bus = hooks.New(hooks.Config{RequestPartHooks: reqHooks})
			ex.Rand = routing.NewSeededRng(1)
			ex.Backends = map[string]execbackend.Backend{
				"provider-a": {
					Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
					Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
						opensA.Add(1)
						return aipapi.NewFixedEventStream([]aipapi.Event{
							{Kind: aipapi.EventResponseStarted},
							{Kind: aipapi.EventMessageStarted},
							{Kind: aipapi.EventTextDelta, Delta: "answer"},
							{Kind: aipapi.EventResponseFinished},
						}), nil
					},
				},
				"provider-b": {
					Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
					Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
						opensB.Add(1)
						return aipapi.NewFixedEventStream([]aipapi.Event{
							{Kind: aipapi.EventResponseStarted},
							{Kind: aipapi.EventMessageStarted},
							{Kind: aipapi.EventTextDelta, Delta: "answer"},
							{Kind: aipapi.EventResponseFinished},
						}), nil
					},
				},
			}
			ex.AdminExclusions = func() routing.AdminExclusions {
				if disabled.Load() {
					return routing.AdminExclusions{Backends: map[string]struct{}{"provider-a": {}}}
				}
				return routing.AdminExclusions{}
			}
			call := affinityTestCall("provider-a:m|provider-b:m", uniqueSessionID(t))
			ctx := routing.WithContinuationConstraint(context.Background(), &routing.ContinuationConstraint{
				Lineage: aipcont.Lineage{ProviderBound: true, ProviderID: "provider-a", Model: "m", CandidateKey: "provider-a:m"},
			})
			stream, err := ex.Execute(ctx, call)
			if stream != nil {
				_ = stream.Close()
			}
			if err == nil {
				t.Fatal("expected route failure after the pinned provider was administratively disabled")
			}
			if routing.IsContinuationRejection(err) {
				t.Fatalf("admin-disabled pinned candidate was classified as a continuation pin rejection: %v", err)
			}
			if opensA.Load() != 0 || opensB.Load() != 0 {
				t.Fatalf("opens a=%d b=%d, want 0/0", opensA.Load(), opensB.Load())
			}
		})
	}
}
