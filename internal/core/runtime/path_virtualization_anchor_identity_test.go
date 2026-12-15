// Shared path-virtualization observers and resolver builders for the
// two-pass ordering, request-part hook regression, and family composition
// characterizations in this package. The legacy-plane anchor-drift seam
// harness that formerly lived here was dead code (no test consumed it) and
// was deleted in 2601-06 round4-prep-2a together with its legacy Subjects;
// the item-authority family and hook regressions above remain.

package runtime_test

import (
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/conversationprojection"
	"github.com/aiproxer/aiproxer/internal/plugins/features/pathvirtualization"
	"github.com/aiproxer/aiproxer/internal/plugins/features/pathvirtualization/rewrite"
)

const driftPathField = "file_path"

const driftResultField = "bytes"

const (
	driftCallSuffix   = "src/anchor_drift_call.go"
	driftResultSuffix = "src/anchor_drift_result.go"
	driftCallLimit    = 10
	driftResultBytes  = 42
)

// driftViewObserver records the bounded conversation-view diagnostics the executor publishes
// for one run. It delegates the stage ordinal to the shared recorder so the denial can be
// located in the same monotonic sequence as every other checkpoint.
type driftViewObserver struct {
	rec  *twoPassRecorder
	view *twoPassViewObserver

	mu             sync.Mutex
	stages         []string
	injected       []int
	afterMessage   []int
	filtered       []int
	failures       []string
	anchorFailures []conversationprojection.AnchorMissingPolicy
	fallbacks      []conversationprojection.AnchorMissingPolicy
}

func (o *driftViewObserver) OnProjection(stage string, summary conversationprojection.ProjectionSummary) {
	o.view.OnProjection(stage, summary)
	o.mu.Lock()
	o.stages = append(o.stages, stage)
	o.injected = append(o.injected, summary.InjectedCount)
	o.afterMessage = append(o.afterMessage, summary.AfterMessageCount)
	o.filtered = append(o.filtered, summary.FilteredCount)
	o.mu.Unlock()
}

func (o *driftViewObserver) OnProjectionFailure(stage string) {
	o.mu.Lock()
	o.failures = append(o.failures, stage)
	o.mu.Unlock()
}

func (o *driftViewObserver) OnAnchorFallback(_ string, policy conversationprojection.AnchorMissingPolicy) {
	o.mu.Lock()
	o.fallbacks = append(o.fallbacks, policy)
	o.mu.Unlock()
}

func (o *driftViewObserver) OnAnchorFailure(policy conversationprojection.AnchorMissingPolicy) {
	o.mu.Lock()
	o.anchorFailures = append(o.anchorFailures, policy)
	o.mu.Unlock()
}

func (o *driftViewObserver) early() (injected int, afterMessage int, filtered int, ok bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i, stage := range o.stages {
		if stage == conversationprojection.StageEarly {
			return o.injected[i], o.afterMessage[i], o.filtered[i], true
		}
	}
	return 0, 0, 0, false
}

func (o *driftViewObserver) failureStages() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.failures...)
}

// finalStageReached reports that the runtime reached the FINAL conversation-view stage at
// all, whether it completed or failed there. A failed reassertion never publishes a
// successful StageFinal projection summary, so a successful-projection-only check would
// report the denial as "the stage was never reached", which is the opposite of what
// happened.
func (o *driftViewObserver) finalStageReached() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if slices.Contains(o.stages, conversationprojection.StageFinal) {
		return true
	}
	return slices.Contains(o.failures, conversationprojection.StageFinal)
}

func (o *driftViewObserver) anchorFailurePolicies() []conversationprojection.AnchorMissingPolicy {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]conversationprojection.AnchorMissingPolicy(nil), o.anchorFailures...)
}

func (o *driftViewObserver) fallbackPolicies() []conversationprojection.AnchorMissingPolicy {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]conversationprojection.AnchorMissingPolicy(nil), o.fallbacks...)
}

// driftResolver builds one compiled policy for the fixture.
//
// Passing no operator profile yields exactly the conservative policy a deployment gets
// with no operator configuration: the shipped built-in layer alone. Passing an operator
// profile adds one exact-name profile, which REPLACES the built-in layer for the name it
// claims (requirements.md 3.7), so such a profile must declare the argument selector it
// wants as well as the result selector or opaque mode it adds.
func driftResolver(t *testing.T, operator ...pathvirtualization.ToolProfile) *pathvirtualization.Resolver {
	t.Helper()
	builtin, reject := pathvirtualization.CompileToolProfiles(pathvirtualization.BuiltinToolProfiles())
	if reject != pathvirtualization.SelectorRejectNone {
		t.Fatalf("CompileToolProfiles(builtin) reject = %q, want none", reject)
	}
	var compiled []pathvirtualization.CompiledProfile
	if len(operator) > 0 {
		compiled, reject = pathvirtualization.CompileToolProfiles(operator)
		if reject != pathvirtualization.SelectorRejectNone {
			t.Fatalf("CompileToolProfiles(operator) reject = %q, want none", reject)
		}
	}
	resolver, reject := pathvirtualization.NewResolver(compiled, builtin, nil)
	if reject != pathvirtualization.SelectorRejectNone {
		t.Fatalf("NewResolver reject = %q, want none", reject)
	}
	return resolver
}

// driftStructuredResultResolver selects the legacy PartToolResult structured Content
// surface.
func driftStructuredResultResolver(t *testing.T) *pathvirtualization.Resolver {
	t.Helper()
	return driftResolver(t, pathvirtualization.ToolProfile{
		Names:              []string{twoPassToolName},
		ArgPointers:        []string{"/" + driftPathField},
		ResultJSONPointers: []string{"/" + driftPathField},
	})
}

// driftRewriter binds the feature's real pure outbound rewriter to the fixture's
// authoritative project root, in rewrite mode.
func driftRewriter(t *testing.T, resolver *pathvirtualization.Resolver) *rewrite.Rewriter {
	t.Helper()
	mapping, reason := pathvirtualization.DeriveMapping(twoPassRealRoot)
	if reason != pathvirtualization.SkipReasonNone || mapping.VirtualRoot == "" {
		t.Fatalf("fixture: the fixture project root must derive an active mapping; the refusal reason is a bounded, content-free code")
	}
	return rewrite.New(mapping, resolver)
}

// driftAliasOf returns the alias the feature publishes for the fixture project root. The
// value is compared, never formatted: requirement 7.7 keeps the workspace identity tag out
// of every observable dimension. It is derived here so this file does not depend on
// another characterization's helper for its own fixtures.
func driftAliasOf(t *testing.T) string {
	t.Helper()
	mapping, reason := pathvirtualization.DeriveMapping(twoPassRealRoot)
	if reason != pathvirtualization.SkipReasonNone || mapping.VirtualRoot == "" {
		t.Fatalf("fixture: the fixture project root must derive an active mapping; the refusal reason is a bounded, content-free code")
	}
	return mapping.VirtualRoot
}

// driftArgumentDocument is the complete PartJSON argument document in real-root form: the
// selected path member plus one non-path sibling.
func driftArgumentDocument() []byte {
	return []byte(`{"` + driftPathField + `":"` + twoPassRealRoot + `/` + driftCallSuffix +
		`","limit":` + strconv.Itoa(driftCallLimit) + `}`)
}

// driftStructuredResultDocument is the complete structured tool-result Content document in
// real-root form: the selected path member plus one non-path sibling.
func driftStructuredResultDocument() []byte {
	return []byte(`{"` + driftPathField + `":"` + twoPassRealRoot + `/` + driftResultSuffix +
		`","` + driftResultField + `":` + strconv.Itoa(driftResultBytes) + `}`)
}
