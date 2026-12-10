package extensions

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/testkit/blobfixture"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	sdkhooks "github.com/aiproxer/aiproxer/pkg/aipsdk/hooks"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/request"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/routehint"
)

type routeSpillProbe struct{ spillTransform }

func (routeSpillProbe) AcceptsContentBlobs() bool { return true }
func (p routeSpillProbe) Hint(ctx context.Context, in routehint.Input) (routehint.Result, error) {
	return routehint.Result{}, p.handle(ctx, in.Call)
}

type countingBudget struct{ calls int }

func (b *countingBudget) TimeoutFor(string, string) time.Duration {
	b.calls++
	return time.Second
}

func TestRouteHintSpillUsesOneLifetimeBudget(t *testing.T) {
	blob, _ := blobfixture.New(t, "fixture")
	call := runnerTestCall("")
	call.Messages[0].Parts[0].TextBlob = blob
	budget := &countingBudget{}
	ctx := WithDecisionEvidence(t.Context(), &DecisionEvidence{TimeoutBudget: budget})
	seen := make(chan bool, 1)
	p := routeSpillProbe{spillTransform{handle: func(ctx context.Context, call *aipapi.Call) error {
		_, bounded := ctx.Deadline()
		part := call.Messages[0].Parts[0]
		seen <- bounded && part.TextBlob == nil && part.Text == "fixture"
		return nil
	}}}
	if _, err := RunRouteHintStage(ctx, nil, []routehint.Provider{p}, call, routehint.Input{Call: call}); err != nil {
		t.Fatal(err)
	}
	if !<-seen || budget.calls != 1 || call.Messages[0].Parts[0].TextBlob != blob {
		t.Fatalf("route hint did not use a single lifetime decision: budget calls=%d", budget.calls)
	}
}

type spillTransform struct {
	handle func(context.Context, *aipapi.Call) error
}

func (spillTransform) ID() string                        { return "inline" }
func (spillTransform) Order() int                        { return 0 }
func (spillTransform) FailureMode() sdkhooks.FailureMode { return sdkhooks.FailOpen }
func (r spillTransform) Handle(ctx context.Context, call *aipapi.Call, _ request.RequestMeta, _ request.Services) error {
	return r.handle(ctx, call)
}

func TestRequestTransformSpillSurvivesCompatibilityCallback(t *testing.T) {
	text := strings.Repeat("hello ", 20<<10)
	for _, tc := range []struct {
		name    string
		budget  time.Duration
		timeout bool
		change  bool
	}{
		{name: "synchronous"},
		{name: "bounded", budget: time.Second},
		{name: "timeout", budget: 50 * time.Millisecond, timeout: true},
		{name: "mutation", budget: time.Second, change: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blob, _ := blobfixture.New(t, text)
			call := runnerTestCall("")
			call.Messages[0].Parts[0].TextBlob = blob
			seen := make(chan bool, 1)
			transform := spillTransform{handle: func(ctx context.Context, target *aipapi.Call) error {
				part := &target.Messages[0].Parts[0]
				seen <- part.Text == text && part.TextBlob == nil
				if tc.timeout {
					<-ctx.Done()
					part.Text = "discarded"
					return ctx.Err()
				}
				if tc.change {
					part.Text = "changed"
				}
				target.Route.Selector = "selected"
				return nil
			}}
			ctx := WithDecisionEvidence(t.Context(), &DecisionEvidence{TimeoutBudget: StaticTimeoutBudgetSource{Budget: tc.budget}})
			if err := RunRequestTransformStage(ctx, nil, nil, []request.Transform{transform}, call, request.RequestMeta{}, request.Services{}); err != nil {
				t.Fatal(err)
			}
			if !<-seen {
				t.Fatal("inline callback did not see complete content")
			}
			part := call.Messages[0].Parts[0]
			if tc.change {
				if part.Text != "changed" || part.TextBlob != nil {
					t.Fatal("callback content mutation was lost")
				}
			} else if part.Text != "" || part.TextBlob != blob {
				t.Fatal("unchanged content lost its original spill backing")
			}
			wantRoute := "selected"
			if tc.timeout {
				wantRoute = ""
			}
			if call.Route.Selector != wantRoute {
				t.Fatalf("route = %q, want %q", call.Route.Selector, wantRoute)
			}
		})
	}
}
