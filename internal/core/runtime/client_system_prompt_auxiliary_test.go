package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/auxreq"
	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/capsule"
	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/extractor"
	"github.com/aiproxer/aiproxer/internal/plugins/features/compactioncontinuity/source"
	"github.com/aiproxer/aiproxer/internal/plugins/features/proxymemory"
	"github.com/aiproxer/aiproxer/internal/plugins/features/reasoningpreservation"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/auxiliary"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/scope"
	"github.com/stretchr/testify/require"
)

func TestAuxiliaryInstructions_OmissionPreservesFeatureOwnedPrompts(t *testing.T) {
	const route = "backend:auxiliary"
	cfg := proxymemory.DefaultConfig()
	cfg.ExtractRoute, cfg.ConsolidateRoute = route, route
	branch, err := capsule.NewBranchBinding("parent-session", "parent-a-leg", "parent-account")
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		build func() (auxiliary.Request, error)
	}{
		{"extractor", func() (auxiliary.Request, error) {
			return extractor.BuildRequest(extractor.Input{
				Route: route, ParentBranchBinding: branch,
				SanitizedDelta: []source.Entry{{Kind: source.EntryUserDecision, Text: "Keep the bounded adapter."}},
			})
		}},
		{"phase1", func() (auxiliary.Request, error) {
			return proxymemory.BuildPhase1Request(cfg, proxymemory.Phase1Input{
				SessionRef: "session-reference", ProjectLabel: "project", Transcript: "sanitized transcript",
			})
		}},
		{"phase2", func() (auxiliary.Request, error) {
			req, _, err := proxymemory.BuildPhase2Request(cfg, proxymemory.Phase2Input{
				ProjectLabel: "project", CurrentSummary: "sanitized summary",
			})
			return req, err
		}},
		{"compressor", func() (auxiliary.Request, error) {
			return reasoningpreservation.BuildCompressorAuxRequest(reasoningpreservation.CompressorAuxRequestParams{
				Route: route, MaxOutputTokens: 100,
				Segments: []reasoningpreservation.CompressorInputSegment{{Index: 0, Text: "sanitized reasoning"}},
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := tc.build()
			require.NoError(t, err)
			require.NotNil(t, req.Call)
			require.True(t, req.Call.HasItemAuthority())
			require.Len(t, req.Call.Instructions, 1)
			require.Len(t, req.Call.Items, 1)
			want := aipapi.CloneCall(*req.Call)
			clientInstruction := aipapi.Message{Role: aipapi.RoleSystem, Parts: []aipapi.Part{aipapi.TextPart("client-only instruction")}}
			req.Call.Instructions = append([]aipapi.Message{clientInstruction}, req.Call.Instructions...)

			const principal = "aux-instruction-principal"
			ex := newReasoningCompressorExecutor(t, &reasoningCompressorCapture{}, "acct:"+principal)
			var opened []aipapi.Call
			ex.Backends = map[string]execbackend.Backend{
				"backend": {
					Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming, aipapi.CapabilityOrderedItems,
						aipapi.CapabilityReasoning, aipapi.CapabilityStructuredOutputs),
					OmitClientSystemPrompt: true,
					Open: func(_ context.Context, call aipapi.Call, _ routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
						opened = append(opened, aipapi.CloneCall(call))
						return aipapi.NewFixedEventStream([]aipapi.Event{
							{Kind: aipapi.EventResponseStarted},
							{Kind: aipapi.EventMessageStarted},
							{Kind: aipapi.EventTextDelta, Delta: "ok"},
							{Kind: aipapi.EventResponseFinished},
						}), nil
					},
				},
			}
			ctx := scope.WithScope(t.Context(), scope.PrincipalScopeView{
				SubjectKind: scope.SubjectHuman, PrincipalID: scope.Known(principal), Origin: scope.OriginClient,
			})
			collected, err := auxreq.NewClient(func() auxreq.ExecutorRunner { return ex }).Collect(ctx, req)
			require.NoError(t, err)
			require.Equal(t, "ok", collected.Text.String())
			require.Len(t, opened, 1)
			require.Len(t, opened[0].Instructions, 1, "omit only the client instruction, not the feature envelope")
			require.Equal(t, want.Instructions, opened[0].Instructions)
			require.Equal(t, want.Items, opened[0].Items, "preserve exact sanitized input and order")
			require.True(t, opened[0].HasItemAuthority())
			require.Len(t, req.Call.Instructions, 2, "execution must not mutate the submitted envelope")
		})
	}
}
