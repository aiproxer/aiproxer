package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/diag"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/workspace"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/execview"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/metering"
	aipworkspace "github.com/aiproxer/aiproxer/pkg/aipsdk/workspace"
)

// TestSharedCheckpointAcrossFrontendOperations proves that
// supported frontend call shapes share the same executor checkpoint contract
// (frontend_ingress boundary) rather than pairwise protocol translators
// (Phase 12.3 / requirements 17.1, 17.3). Anthropic/Gemini currently omit
// Invocation.Operation; empty operation covers that wire path.
func TestSharedCheckpointAcrossFrontendOperations(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		op   aipapi.Operation
	}{
		{name: "openai_chat", op: aipapi.OperationOpenAIChatCompletions},
		{name: "openai_responses", op: aipapi.OperationOpenAIResponses},
		{name: "anthropic_or_gemini_empty_op", op: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b2, err := b2bua.NewMemoryStore(b2bua.MemoryStoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			memSS := memory.New(memory.Options{SimulateDurable: true})
			mgr := testSecureManager(t, memSS, b2)
			snap := extensions.NewRequestRuntimeSnapshot(hooks.New(hooks.Config{}), extensions.SnapshotOptions{
				Workspace: workspace.NewResolverChain([]aipworkspace.Resolver{voidWS{}}),
			})
			ex := setSecureSessionDenialMapper(TestExecutor())
			ex.Store = b2
			ex.Bus = hooks.New(hooks.Config{})
			ex.RuntimeSnapshot = snap
			ex.SecureSession = mgr
			ex.Now = func() time.Time { return time.Unix(1800, 0) }

			ctx := execview.WithPrincipal(context.Background(), execview.PrincipalView{ID: "user-cross-fe"})
			call := &aipapi.Call{
				Invocation: aipapi.Invocation{
					Operation: tc.op,
				},
				Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "cross-fe"}}}},
			}
			for _, detached := range []bool{false, true} {
				seen := map[string]bool{}
				for _, explicit := range []string{"", "", "req-" + tc.name} {
					fresh := aipapi.CloneCall(*call)
					fresh.ID = explicit
					var outCtx context.Context
					var traceID string
					if detached {
						ibt, _, childCtx, err := ex.prepareSubmitAndALegDetached(ctx, ex.Bus, &fresh)
						if err != nil {
							t.Fatal(err)
						}
						traceID, outCtx = ibt.traceID, childCtx
					} else {
						var err error
						traceID, _, _, _, outCtx, err = ex.prepareSubmitAndALeg(ctx, ex.Bus, &fresh)
						if err != nil {
							t.Fatal(err)
						}
					}
					if traceID == "" || seen[traceID] || fresh.ID != traceID || diag.TraceID(outCtx) != traceID || (explicit != "" && explicit != traceID) {
						t.Fatalf("detached=%t call ID=%q trace=%q context trace=%q explicit=%q seen=%v", detached, fresh.ID, traceID, diag.TraceID(outCtx), explicit, seen)
					}
					seen[traceID] = true
					holder := meteringHolderFrom(outCtx)
					if holder == nil || holder.FrontendIngress == nil {
						t.Fatal("expected frontend ingress checkpoint on context")
					}
					pub := holder.FrontendIngress.Public
					if pub.Boundary != metering.BoundaryFrontendIngress || pub.Lifecycle != metering.LifecycleLogicalRequest {
						t.Fatalf("boundary=%q lifecycle=%q", pub.Boundary, pub.Lifecycle)
					}
					if pub.Correlation.RequestID != traceID || pub.Correlation.TraceID != traceID {
						t.Fatalf("checkpoint correlation=%+v, want request and trace ID %q", pub.Correlation, traceID)
					}
				}
			}
		})
	}
}
