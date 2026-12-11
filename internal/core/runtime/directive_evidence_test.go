package runtime

import (
	"context"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	corehooks "github.com/aiproxer/aiproxer/internal/core/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/policydecision"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/prerequest"
)

type directiveConsumerFixture struct {
	enabled, panics bool
	calls           *int
}

func (directiveConsumerFixture) ID() string                     { return "directive-consumer-fixture" }
func (directiveConsumerFixture) Order() int                     { return 0 }
func (directiveConsumerFixture) FailureMode() hooks.FailureMode { return hooks.FailClosed }
func (directiveConsumerFixture) Handle(context.Context, *aipapi.Call, prerequest.Meta, prerequest.Services) (prerequest.Decision, error) {
	return prerequest.Allow(), nil
}

func (f directiveConsumerFixture) NeedsDirectiveEvidence() bool {
	if f.calls != nil {
		*f.calls++
	}
	if f.panics {
		panic("fixture metadata panic")
	}
	return f.enabled
}

func TestDirectiveEvidence_EntryClearsParentAndIsolatesMetadataPanic(t *testing.T) {
	for _, tc := range []struct {
		name     string
		consumer directiveConsumerFixture
	}{
		{"enabled", directiveConsumerFixture{enabled: true}},
		{"disabled", directiveConsumerFixture{}},
		{"metadata panic", directiveConsumerFixture{panics: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			tc.consumer.calls = &calls
			set := feature.NewContributionSet()
			if err := feature.Contribute(set, feature.PlanePreRequestHandlers, tc.consumer.ID(), []prerequest.Handler{tc.consumer}); err != nil {
				t.Fatal(err)
			}
			ex := &Executor{ExtensionRuntime: ExtensionRuntime{RuntimeSnapshot: extensions.NewRequestRuntimeSnapshot(corehooks.New(corehooks.Config{}), extensions.SnapshotOptions{FeaturePlanes: set.Freeze()})}}
			call := aipapi.Call{Items: []aipapi.Item{{Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: "hello"}}}}}
			ctx := policydecision.WithTurn(t.Context(), policydecision.NewTurn(policydecision.TurnFacts{}))
			ctx = policydecision.WithDirectiveOwnership(ctx, policydecision.DirectiveOwnership{Complete: true, SourceMappingComplete: true})
			ctx = conversationprojection.WithDirectiveState(ctx, conversationprojection.NewDirectiveState(call, true))
			child := ex.beginDirectiveEvidence(ctx, &call)
			if policydecision.DirectiveOwnershipFromContext(child).SourceMappingComplete {
				t.Fatal("new logical call inherited parent snapshot")
			}
			state := conversationprojection.DirectiveStateFromContext(child)
			if (state != nil) != tc.consumer.enabled {
				t.Fatalf("unexpected capture: %v", state != nil)
			}
			if facts := state.Facts(call); facts.SourceMappingComplete {
				t.Fatal("missing new ingress inherited source proof")
			}
			if tc.consumer.enabled {
				fresh := ex.beginDirectiveEvidence(policydecision.WithDirectiveIngress(ctx, &call, true), &call)
				if !conversationprojection.DirectiveStateFromContext(fresh).Facts(call).SourceMappingComplete {
					t.Fatal("exact fresh ingress lost proof")
				}
			}
			if calls != 1 {
				t.Fatalf("generation demand evaluated %d times; want one", calls)
			}
		})
	}
}
