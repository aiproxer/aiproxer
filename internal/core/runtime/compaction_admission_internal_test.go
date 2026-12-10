package runtime

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/infra/compactiondetect"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	aipfeature "github.com/aiproxer/aiproxer/pkg/aipsdk/feature"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
)

type zeroFeaturePreserver struct {
	beforeRequest int
}

func (zeroFeaturePreserver) ID() string { return "zero-feature-preserver" }

func (zeroFeaturePreserver) AdmitCompactionTurn(context.Context, session.SessionView) bool {
	return false
}

func (p *zeroFeaturePreserver) BeforeRequest(context.Context, *aipapi.Call, compaction.RequestPreview, compaction.PreservationMeta, compaction.Services) error {
	p.beforeRequest++
	return nil
}

func (p *zeroFeaturePreserver) RequestOpened(context.Context, aipapi.Call, []compaction.Event, compaction.PreservationMeta, compaction.Services) error {
	p.beforeRequest++
	return nil
}

func (p *zeroFeaturePreserver) BeforeResponseRelease(context.Context, *aipapi.Event, compaction.ResponsePreview, compaction.PreservationMeta, compaction.Services) error {
	p.beforeRequest++
	return nil
}

func compactionOffPathExecutor(t testing.TB, preserver compaction.Preserver) *Executor {
	t.Helper()
	cs := aipfeature.NewContributionSet()
	if err := aipfeature.Contribute(cs, aipfeature.PlaneCompactionPreservers, "zero-feature-test", []compaction.Preserver{preserver}); err != nil {
		t.Fatal(err)
	}
	ex := TestExecutor()
	ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(nil, extensions.SnapshotOptions{FeaturePlanes: cs.Freeze()})
	ex.CompactionDetector = compactiondetect.New(compactiondetect.Config{})
	return ex
}

func unrelatedLabels(n int) map[string]string {
	labels := make(map[string]string, n)
	for i := range n {
		labels[fmt.Sprintf("other.feature.%d", i)] = "on"
	}
	return labels
}

func offPathCall(size int) aipapi.Call {
	body := ""
	if size > 0 {
		body = strings.Repeat("x", size)
	}
	return aipapi.Call{
		ID:         "call-off-path",
		Session:    aipapi.SessionRef{ContinuityKey: "off-path", AuthoritativeSessionID: "session-1", ALegID: "leg-1"},
		Invocation: aipapi.Invocation{Operation: aipapi.OperationOpenAIChatCompletions, DeliveryMode: aipapi.DeliveryModeStreaming},
		Items: []aipapi.Item{{
			Kind: aipapi.ItemKindMessage, Role: aipapi.RoleUser, Status: aipapi.ItemStatusCompleted,
			Content: []aipapi.ContentPart{{Kind: aipapi.ContentPartText, Text: body}},
		}},
	}
}

// TestCompactionOffPathAddsNoFeatureAllocations proves the request-policy-off
// path performs the admission check and the detector epoch gap with no new heap
// allocation: no label clone, request-fact extraction, or callback work. The
// only allocation is the pre-existing defensive snapshot slice copy, measured
// separately so a regression in the admission path is still visible.
func TestCompactionOffPathAddsNoFeatureAllocations(t *testing.T) {
	preserver := &zeroFeaturePreserver{}
	ex := compactionOffPathExecutor(t, preserver)
	view := session.SessionView{
		AuthoritativeSessionID: "session-1",
		ALegID:                 "leg-1",
		TurnID:                 "turn-1",
		Labels:                 unrelatedLabels(32),
	}
	call := offPathCall(0)

	snapshotCopy := testing.AllocsPerRun(100, func() { _ = ex.compactionPreservers() })
	admission := testing.AllocsPerRun(100, func() {
		_ = ex.admittedCompactionPreservers(context.Background(), view, ex.compactionPreservers())
	})
	if admission > snapshotCopy {
		t.Fatalf("feature admission allocated %v times above the pre-existing snapshot copy %v", admission, snapshotCopy)
	}
	prepare := testing.AllocsPerRun(100, func() {
		if binding := ex.prepareCompactionTurn(context.Background(), view, nil, "trace-off-path", "leg-1", &call); binding != nil {
			t.Fatalf("off turn returned active binding: %+v", binding)
		}
	})
	if prepare > snapshotCopy {
		t.Fatalf("off-path prepare allocated %v times above the pre-existing snapshot copy %v", prepare, snapshotCopy)
	}
	if preserver.beforeRequest != 0 {
		t.Fatalf("off path ran %d preserver callbacks", preserver.beforeRequest)
	}
}

// BenchmarkCompactionAdmissionDisabled proves the disabled request path is
// size-independent: it never reads the call body.
func BenchmarkCompactionAdmissionDisabled(b *testing.B) {
	preserver := &zeroFeaturePreserver{}
	ex := compactionOffPathExecutor(b, preserver)
	view := session.SessionView{AuthoritativeSessionID: "session-1", ALegID: "leg-1", TurnID: "turn-1"}
	for _, size := range []int{64 << 10, 1 << 20, 4 << 20} {
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			call := offPathCall(size)
			b.ReportAllocs()
			b.SetBytes(int64(size))
			for b.Loop() {
				if binding := ex.prepareCompactionTurn(context.Background(), view, nil, "trace-off-path", "leg-1", &call); binding != nil {
					b.Fatalf("off turn returned active binding: %+v", binding)
				}
			}
		})
	}
}

// admittingPreserver is the internal all-admitted preserver used to exercise
// nil-entry tolerance in the admission filter.
type admittingPreserver struct{ zeroFeaturePreserver }

func (admittingPreserver) ID() string { return "admitting-preserver" }

func (admittingPreserver) AdmitCompactionTurn(context.Context, session.SessionView) bool { return true }

// TestAdmittedCompactionPreservers_ToleratesNilEntries proves a literal nil
// preserver neither activates detection nor hides its admitted neighbours,
// before or after them.
func TestAdmittedCompactionPreservers_ToleratesNilEntries(t *testing.T) {
	t.Parallel()
	ex := &Executor{}
	view := session.SessionView{}
	a, b := &admittingPreserver{}, &admittingPreserver{}

	cases := []struct {
		name   string
		in     []compaction.Preserver
		want   []compaction.Preserver
		nonNil bool
	}{
		{name: "nil-before-admitted", in: []compaction.Preserver{nil, a}, want: []compaction.Preserver{a}, nonNil: true},
		{name: "nil-after-admitted", in: []compaction.Preserver{a, nil}, want: []compaction.Preserver{a}, nonNil: true},
		{name: "nil-between-admitted", in: []compaction.Preserver{a, nil, b}, want: []compaction.Preserver{a, b}, nonNil: true},
		{name: "nil-only", in: []compaction.Preserver{nil}, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ex.admittedCompactionPreservers(context.Background(), view, tc.in)
			if tc.want == nil {
				if len(got) != 0 {
					t.Fatalf("nil-only input returned %d preservers", len(got))
				}
				return
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d preservers, want %d", len(got), len(tc.want))
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("preserver %d = %v, want %v", i, got[i], tc.want[i])
				}
			}
		})
	}

	all := ex.admittedCompactionPreservers(context.Background(), view, []compaction.Preserver{a, b})
	if len(all) != 2 {
		t.Fatalf("all-admitted input returned %d preservers", len(all))
	}
}

type admissionCtxKey struct{}

// ctxRecordingPreserver records the context its admission decision received, so
// the test can prove the gate resolves policy from the caller's context and not
// from a detached background context.
type ctxRecordingPreserver struct {
	zeroFeaturePreserver
	sawSentinel bool
}

func (p *ctxRecordingPreserver) AdmitCompactionTurn(ctx context.Context, _ session.SessionView) bool {
	p.sawSentinel = ctx != nil && ctx.Value(admissionCtxKey{}) != nil
	return false
}

// TestCompactionAdmission_gateSeesCallerContext proves the per-turn gate
// resolves policy from the caller's context. A trusted override or any other
// trusted value carried there must reach the admission decision, otherwise the
// gate could admit a turn that the callbacks then decline.
func TestCompactionAdmission_gateSeesCallerContext(t *testing.T) {
	t.Parallel()
	preserver := &ctxRecordingPreserver{}
	ex := compactionOffPathExecutor(t, preserver)
	view := session.SessionView{AuthoritativeSessionID: "session-1", ALegID: "leg-1", TurnID: "turn-1"}
	call := offPathCall(0)
	ctx := context.WithValue(context.Background(), admissionCtxKey{}, "trusted")

	if binding := ex.prepareCompactionTurn(ctx, view, nil, "trace-ctx", "leg-1", &call); binding != nil {
		t.Fatalf("declining preserver returned an active binding: %+v", binding)
	}
	if !preserver.sawSentinel {
		t.Fatal("admission did not receive the caller's context")
	}
}

// labelRecordingPreserver records the trusted labels its admission decision saw.
type labelRecordingPreserver struct {
	zeroFeaturePreserver
	labels map[string]string
}

func (p *labelRecordingPreserver) AdmitCompactionTurn(_ context.Context, view session.SessionView) bool {
	p.labels = maps.Clone(view.Labels)
	return false
}

// TestCompactionAdmission_seesEffectivePolicyLabels proves the gate resolves
// policy from the same label set the preservation callbacks later observe: the
// session-open upserts plus the effective-policy labels that attach to the
// execctx session view. A policy label that disables continuity must disable
// the gate, not only the callbacks.
func TestCompactionAdmission_seesEffectivePolicyLabels(t *testing.T) {
	t.Parallel()
	preserver := &labelRecordingPreserver{}
	ex := compactionOffPathExecutor(t, preserver)
	view := session.SessionView{
		AuthoritativeSessionID: "session-1",
		ALegID:                 "leg-1",
		TurnID:                 "turn-1",
		Labels:                 map[string]string{"session.open": "1"},
	}
	call := offPathCall(0)
	policyLabels := map[string]string{"transcript_enabled": "true", "policy_version": "v3", "session.open": "policy"}

	if binding := ex.prepareCompactionTurn(context.Background(), view, policyLabels, "trace-policy-labels", "leg-1", &call); binding != nil {
		t.Fatalf("declining preserver returned an active binding: %+v", binding)
	}
	for key, want := range policyLabels {
		if key == "session.open" {
			continue
		}
		if got := preserver.labels[key]; got != want {
			t.Fatalf("gate did not see effective-policy label %q=%q (got %q); gate and callbacks would resolve different policy", key, want, got)
		}
	}
	if got := preserver.labels["session.open"]; got != "1" {
		t.Fatalf("session-open label lost or overridden: %q", got)
	}
}

// TestMergeCompactionPolicyLabels pins the composition rule: it must match the
// execctx session view, where effective-policy labels land first and session
// labels win, and it must not copy when there is nothing to merge.
func TestMergeCompactionPolicyLabels(t *testing.T) {
	t.Parallel()
	merged := mergeCompactionPolicyLabels(
		map[string]string{"shared": "session", "session.only": "1"},
		map[string]string{"shared": "policy", "policy.only": "2"},
	)
	if merged["shared"] != "session" || merged["session.only"] != "1" || merged["policy.only"] != "2" {
		t.Fatalf("merge does not match execctx precedence: %v", merged)
	}
	base := map[string]string{"k": "v"}
	if got := mergeCompactionPolicyLabels(base, nil); len(got) != 1 || got["k"] != "v" {
		t.Fatalf("nil policy labels changed the session labels: %v", got)
	}
}
