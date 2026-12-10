package runtime_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/execbackend"
	"github.com/aiproxer/aiproxer/internal/core/extensions"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/runtime"
	"github.com/aiproxer/aiproxer/internal/infra/compactiondetect"
	"github.com/aiproxer/aiproxer/internal/testkit"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/compaction"
	"github.com/aiproxer/aiproxer/pkg/aipsdk/session"
	"github.com/stretchr/testify/require"
)

// admissionPreserver is a full preserver whose registration-time admission
// answer is controllable. Callback counters prove selected consumers only.
type admissionPreserver struct {
	allow    atomic.Bool
	admitted atomic.Int32

	viewMu sync.Mutex
	view   session.SessionView

	beforeRequest atomic.Int32
	opened        atomic.Int32
	beforeRelease atomic.Int32
	afterRelease  atomic.Int32
	requestFailed atomic.Int32
}

func (p *admissionPreserver) ID() string { return "admission-test" }

func (p *admissionPreserver) AdmitCompactionTurn(_ context.Context, view session.SessionView) bool {
	p.admitted.Add(1)
	p.viewMu.Lock()
	p.view = view
	p.viewMu.Unlock()
	return p.allow.Load()
}

func (p *admissionPreserver) BeforeRequest(context.Context, *aipapi.Call, compaction.RequestPreview, compaction.PreservationMeta, compaction.Services) error {
	p.beforeRequest.Add(1)
	return nil
}

func (p *admissionPreserver) RequestOpened(context.Context, aipapi.Call, []compaction.Event, compaction.PreservationMeta, compaction.Services) error {
	p.opened.Add(1)
	return nil
}

func (p *admissionPreserver) RequestOpenFailed(context.Context, compaction.PreservationMeta, compaction.Services) error {
	p.requestFailed.Add(1)
	return nil
}

func (p *admissionPreserver) BeforeResponseRelease(context.Context, *aipapi.Event, compaction.ResponsePreview, compaction.PreservationMeta, compaction.Services) error {
	p.beforeRelease.Add(1)
	return nil
}

func (p *admissionPreserver) AfterResponseRelease(context.Context, aipapi.Event, compaction.PreservationMeta, compaction.Services) error {
	p.afterRelease.Add(1)
	return nil
}

func (p *admissionPreserver) sessionView() session.SessionView {
	p.viewMu.Lock()
	defer p.viewMu.Unlock()
	return p.view
}

// panickingAdmissionPreserver proves a feature admission panic is isolated and
// never runs content-bearing work.
type panickingAdmissionPreserver struct{ admissionPreserver }

func (p *panickingAdmissionPreserver) AdmitCompactionTurn(context.Context, session.SessionView) bool {
	panic("admission boom")
}

// turnAdmissionRecord records the per-turn epoch request the executor made.
type turnAdmissionRecord struct {
	aLegID string
	active bool
}

// turnCountingDetector counts detector entry points and the optional ForTurn
// admission calls. Inactive turns return no view, modelling the real detector.
type turnCountingDetector struct {
	countingCompactionDetector
	mu    sync.Mutex
	turns []turnAdmissionRecord
}

func (d *turnCountingDetector) ForTurn(aLegID string, active bool) any {
	d.mu.Lock()
	d.turns = append(d.turns, turnAdmissionRecord{aLegID: aLegID, active: active})
	d.mu.Unlock()
	if !active {
		return nil
	}
	return d
}

func (d *turnCountingDetector) admissions() []turnAdmissionRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]turnAdmissionRecord(nil), d.turns...)
}

func runAdmissionTurn(t *testing.T, ex *runtime.Executor, continuity string) {
	t.Helper()
	stream, err := ex.Execute(context.Background(), compactCall(continuity, bigItems("CONTEXT CHECKPOINT COMPACTION\ncompact now")))
	require.NoError(t, err)
	drain(t, stream)
}

// TestCompactionAdmission_disabledTurnSkipsDetectionAndCallbacks proves a
// request-policy-off turn performs no detector work, no preserver callbacks,
// and no failed-open callback while the client stream is unchanged.
func TestCompactionAdmission_disabledTurnSkipsDetectionAndCallbacks(t *testing.T) {
	t.Parallel()
	detector := &turnCountingDetector{}
	preserver := &admissionPreserver{}
	ex := configureBeforeRequestExecutor(t, detector, []compaction.Preserver{preserver}, nil)
	ex.Backends = stubBeforeRequestBackend()

	runAdmissionTurn(t, ex, "admission-off")

	require.Equal(t, []turnAdmissionRecord{{aLegID: firstAdmissionALeg(t, detector), active: false}}, detector.admissions())
	require.Zero(t, detector.previewRequest.Load(), "disabled turn must not preview the request")
	require.Zero(t, detector.requestOpened.Load(), "disabled turn must not commit request facts")
	require.Zero(t, detector.previewResponse.Load(), "disabled turn must not preview the response")
	require.Zero(t, detector.released.Load(), "disabled turn must not observe released events")
	require.Zero(t, preserver.beforeRequest.Load())
	require.Zero(t, preserver.opened.Load())
	require.Zero(t, preserver.beforeRelease.Load())
	require.Zero(t, preserver.afterRelease.Load())
	require.Zero(t, preserver.requestFailed.Load())
	require.EqualValues(t, 1, preserver.admitted.Load(), "admission must be decided exactly once per turn")
}

func firstAdmissionALeg(t *testing.T, detector *turnCountingDetector) string {
	t.Helper()
	turns := detector.admissions()
	require.Len(t, turns, 1)
	require.NotEmpty(t, turns[0].aLegID)
	return turns[0].aLegID
}

// TestCompactionAdmission_enabledTurnKeepsDetectionAndCallbacks is the control:
// an admitted turn keeps the existing preview/open/release behavior.
func TestCompactionAdmission_enabledTurnKeepsDetectionAndCallbacks(t *testing.T) {
	t.Parallel()
	detector := &turnCountingDetector{}
	preserver := &admissionPreserver{}
	preserver.allow.Store(true)
	ex := configureBeforeRequestExecutor(t, detector, []compaction.Preserver{preserver}, nil)
	ex.Backends = stubBeforeRequestBackend()

	runAdmissionTurn(t, ex, "admission-on")

	turns := detector.admissions()
	require.Len(t, turns, 1)
	require.True(t, turns[0].active)
	require.EqualValues(t, 1, detector.previewRequest.Load())
	require.EqualValues(t, 1, detector.requestOpened.Load())
	require.NotZero(t, detector.previewResponse.Load())
	require.NotZero(t, detector.released.Load())
	require.EqualValues(t, 1, preserver.beforeRequest.Load())
	require.EqualValues(t, 1, preserver.opened.Load())
	require.NotZero(t, preserver.beforeRelease.Load())
	require.NotZero(t, preserver.afterRelease.Load())
}

// TestCompactionAdmission_selectionKeepsAdmittedPrefix proves admission
// filtering is registration-order independent: every admitted preserver keeps
// its callbacks regardless of a later (or earlier) decline, and a nil-only
// result deactivates detection.
func TestCompactionAdmission_selectionKeepsAdmittedPrefix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		allow      []bool
		wantActive bool
		wantCalls  []int32
	}{
		{name: "admit-then-decline", allow: []bool{true, false}, wantActive: true, wantCalls: []int32{1, 0}},
		{name: "decline-then-admit", allow: []bool{false, true}, wantActive: true, wantCalls: []int32{0, 1}},
		{name: "admit-decline-admit", allow: []bool{true, false, true}, wantActive: true, wantCalls: []int32{1, 0, 1}},
		{name: "all-decline", allow: []bool{false, false}, wantActive: false, wantCalls: []int32{0, 0}},
		{name: "all-admit", allow: []bool{true, true}, wantActive: true, wantCalls: []int32{1, 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			detector := &turnCountingDetector{}
			spies := make([]*admissionPreserver, len(tc.allow))
			preservers := make([]compaction.Preserver, len(tc.allow))
			for i := range tc.allow {
				spies[i] = &admissionPreserver{}
				spies[i].allow.Store(tc.allow[i])
				preservers[i] = spies[i]
			}
			ex := configureBeforeRequestExecutor(t, detector, preservers, nil)
			ex.Backends = stubBeforeRequestBackend()

			runAdmissionTurn(t, ex, "admission-prefix-"+tc.name)

			turns := detector.admissions()
			require.Len(t, turns, 1)
			require.Equal(t, tc.wantActive, turns[0].active, "detector activation must follow the admitted set")
			for i, spy := range spies {
				require.EqualValues(t, tc.wantCalls[i], spy.beforeRequest.Load(), "preserver %d BeforeRequest", i)
				require.EqualValues(t, tc.wantCalls[i], spy.opened.Load(), "preserver %d RequestOpened", i)
			}
		})
	}
}

// TestCompactionAdmission_unknownBeforeDeclineStaysAdmitted proves an unknown
// third-party preserver keeps its callbacks when the decline comes later.
func TestCompactionAdmission_unknownBeforeDeclineStaysAdmitted(t *testing.T) {
	t.Parallel()
	detector := &turnCountingDetector{}
	unknown := &spyBeforeRequestPreserver{}
	declining := &admissionPreserver{}
	ex := configureBeforeRequestExecutor(t, detector, []compaction.Preserver{unknown, declining}, nil)
	ex.Backends = stubBeforeRequestBackend()

	runAdmissionTurn(t, ex, "admission-unknown-first")

	turns := detector.admissions()
	require.Len(t, turns, 1)
	require.True(t, turns[0].active)
	_, calls, _, _ := unknown.snapshot()
	require.Equal(t, 1, calls, "unknown preserver registered before the decline must remain admitted")
	require.Zero(t, declining.beforeRequest.Load())
}

// TestCompactionAdmission_unknownPreserverStaysAdmitted proves a third-party
// preserver without the optional method keeps running when another preserver
// declines the turn.
func TestCompactionAdmission_unknownPreserverStaysAdmitted(t *testing.T) {
	t.Parallel()
	detector := &turnCountingDetector{}
	declining := &admissionPreserver{}
	unknown := &spyBeforeRequestPreserver{}
	ex := configureBeforeRequestExecutor(t, detector, []compaction.Preserver{declining, unknown}, nil)
	ex.Backends = stubBeforeRequestBackend()

	runAdmissionTurn(t, ex, "admission-unknown")

	turns := detector.admissions()
	require.Len(t, turns, 1)
	require.True(t, turns[0].active)
	require.NotZero(t, detector.requestOpened.Load())
	require.Zero(t, declining.beforeRequest.Load(), "declining preserver must be skipped")
	require.EqualValues(t, 1, declining.admitted.Load())
	_, calls, _, _ := unknown.snapshot()
	require.Equal(t, 1, calls, "unknown preserver must remain admitted")
}

// TestCompactionAdmission_observerKeepsDetectionActive proves a bound metadata
// observer still receives events while the only preserver declines the turn.
func TestCompactionAdmission_observerKeepsDetectionActive(t *testing.T) {
	t.Parallel()
	observer := &recordingCompactionObserver{}
	preserver := &admissionPreserver{}
	ex := configureRuntimeCompactionPreserver(t, compactiondetect.New(compactiondetect.Config{}), observer, preserver, nil, nil)
	ex.Backends = zeroConsumerBackend()

	stream, err := ex.Execute(context.Background(), compactCall("admission-observer", bigItems("CONTEXT CHECKPOINT COMPACTION\ncompact now")))
	require.NoError(t, err)
	drain(t, stream)

	require.NotEmpty(t, observer.snapshot(), "observer must keep observing when the preserver declines the turn")
	require.Zero(t, preserver.beforeRequest.Load())
	require.Zero(t, preserver.opened.Load())
	require.Zero(t, preserver.beforeRelease.Load())
	require.Zero(t, preserver.afterRelease.Load())
}

// TestCompactionAdmission_panicIsIsolated proves a panicking admission decision
// is contained, skips content work, and does not fail the request.
func TestCompactionAdmission_panicIsIsolated(t *testing.T) {
	t.Parallel()
	detector := &turnCountingDetector{}
	preserver := &panickingAdmissionPreserver{}
	ex := configureBeforeRequestExecutor(t, detector, []compaction.Preserver{preserver}, nil)
	ex.Backends = stubBeforeRequestBackend()

	runAdmissionTurn(t, ex, "admission-panic")

	turns := detector.admissions()
	require.Len(t, turns, 1)
	require.False(t, turns[0].active)
	require.Zero(t, detector.previewRequest.Load())
	require.Zero(t, detector.requestOpened.Load())
	require.Zero(t, preserver.beforeRequest.Load())
}

// TestCompactionAdmission_failedOpenSkipsCallbacks proves the failed-open seam
// honors the same per-turn gate.
func TestCompactionAdmission_failedOpenSkipsCallbacks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		admitted  bool
		wantCalls int32
	}{
		{name: "declined", admitted: false, wantCalls: 0},
		{name: "admitted", admitted: true, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			detector := &turnCountingDetector{}
			preserver := &admissionPreserver{}
			preserver.allow.Store(tc.admitted)
			ex := configureBeforeRequestExecutor(t, detector, []compaction.Preserver{preserver}, nil)
			ex.Backends = map[string]execbackend.Backend{
				"openai": {
					Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
					Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
						return nil, errors.New("upstream open failed")
					},
				},
			}

			_, err := ex.Execute(context.Background(), compactCall("admission-open-failed", bigItems("CONTEXT CHECKPOINT COMPACTION")))
			require.Error(t, err)
			require.Equal(t, tc.wantCalls, preserver.requestFailed.Load())
			if !tc.admitted {
				require.Zero(t, preserver.beforeRequest.Load())
				require.Zero(t, detector.requestOpened.Load())
			}
		})
	}
}

// TestCompactionAdmission_frozenAcrossRetry proves the per-turn selection is
// decided once and carried across failover replacement B-legs.
func TestCompactionAdmission_frozenAcrossRetry(t *testing.T) {
	t.Parallel()
	detector := &turnCountingDetector{}
	preserver := &admissionPreserver{}
	preserver.allow.Store(true)
	ex := configureBeforeRequestExecutor(t, detector, []compaction.Preserver{preserver}, nil)
	ex.Backends = map[string]execbackend.Backend{
		"bad": {
			Caps: aipapi.NewBackendCaps(aipapi.CapabilityStreaming),
			Open: func(context.Context, aipapi.Call, routing.AttemptCandidate) (aipapi.ManagedEventStream, error) {
				return nil, aipapi.RecoverablePreOutputError(errors.New("bad upstream"))
			},
		},
		"good": stubBeforeRequestBackend()["openai"],
	}
	call := compactCall("admission-retry", bigItems("CONTEXT CHECKPOINT COMPACTION\ncompact now"))
	call.Route = aipapi.RouteIntent{Selector: "bad:m|good:m"}
	stream, err := ex.Execute(context.Background(), call)
	require.NoError(t, err)
	drain(t, stream)

	turns := detector.admissions()
	require.Len(t, turns, 1, "admission must be frozen once per logical request")
	require.True(t, turns[0].active)
	require.EqualValues(t, 1, detector.previewRequest.Load())
	require.EqualValues(t, 1, detector.requestOpened.Load())
}

// TestCompactionAdmission_receivesTrustedSessionView proves admission consumes
// the same trusted pre-open session view as the callback seam.
func TestCompactionAdmission_receivesTrustedSessionView(t *testing.T) {
	t.Parallel()
	detector := &turnCountingDetector{}
	preserver := &admissionPreserver{}
	preserver.allow.Store(true)
	ex := configureBeforeRequestExecutor(t, detector, []compaction.Preserver{preserver}, []session.Opener{
		stubSessionLabelOpener{labels: map[string]string{"test.preopen.marker": "1"}},
	})
	ex.Backends = stubBeforeRequestBackend()

	runAdmissionTurn(t, ex, "admission-view")

	view := preserver.sessionView()
	require.NotEmpty(t, view.AuthoritativeSessionID)
	require.NotEmpty(t, view.ALegID)
	require.Equal(t, "1", view.Labels["test.preopen.marker"])
}

// TestCompactionAdmission_detectorOnlyDirectConstructionKeepsLegacyDetection
// freezes the fallback used by focused detector wiring tests: a manually
// injected detector with no bound consumer keeps observing, while production
// never publishes that combination.
func TestCompactionAdmission_detectorOnlyDirectConstructionKeepsLegacyDetection(t *testing.T) {
	t.Parallel()
	detector := &turnCountingDetector{}
	ex := configureBeforeRequestExecutor(t, detector, nil, nil)
	ex.Backends = stubBeforeRequestBackend()

	runAdmissionTurn(t, ex, "admission-detector-only")

	require.Empty(t, detector.admissions(), "detector-only fallback must not consult turn admission")
	require.EqualValues(t, 1, detector.requestOpened.Load())
}

// policyGapPreserver records the events delivered to RequestOpened so the test
// can distinguish a fresh baseline (no event) from a history heuristic.
type policyGapPreserver struct {
	allow atomic.Bool

	mu     sync.Mutex
	opened int
	events []compaction.Event
}

func (p *policyGapPreserver) ID() string { return "policy-gap-test" }

func (p *policyGapPreserver) AdmitCompactionTurn(context.Context, session.SessionView) bool {
	return p.allow.Load()
}

func (p *policyGapPreserver) BeforeRequest(context.Context, *aipapi.Call, compaction.RequestPreview, compaction.PreservationMeta, compaction.Services) error {
	return nil
}

func (p *policyGapPreserver) RequestOpened(_ context.Context, _ aipapi.Call, events []compaction.Event, _ compaction.PreservationMeta, _ compaction.Services) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opened++
	p.events = append(p.events, events...)
	return nil
}

func (p *policyGapPreserver) BeforeResponseRelease(context.Context, *aipapi.Event, compaction.ResponsePreview, compaction.PreservationMeta, compaction.Services) error {
	return nil
}

func (p *policyGapPreserver) snapshot() (opened int, events []compaction.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opened, append([]compaction.Event(nil), p.events...)
}

// forTurnRecordingDetector records the runtime's per-request epoch decision and
// delegates to the real detector.
type forTurnRecordingDetector struct {
	*compactiondetect.Detector

	mu    sync.Mutex
	turns []turnAdmissionRecord
}

func (d *forTurnRecordingDetector) ForTurn(aLegID string, active bool) any {
	d.mu.Lock()
	d.turns = append(d.turns, turnAdmissionRecord{aLegID: aLegID, active: active})
	d.mu.Unlock()
	return d.Detector.ForTurn(aLegID, active)
}

func (d *forTurnRecordingDetector) admissions() []turnAdmissionRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]turnAdmissionRecord(nil), d.turns...)
}

// policyGapExecutor wires the real detector and one preserver with no metadata
// observer. A bound observer keeps detection active by design, so binding one
// here would hide the per-turn epoch gap instead of exercising it.
func policyGapExecutor(t *testing.T, detector runtime.CompactionDetector, preserver compaction.Preserver) *runtime.Executor {
	t.Helper()
	ex := compactionTestExecutor(t, detector, nil)
	ex.RuntimeSnapshot = extensions.NewRequestRuntimeSnapshot(ex.Bus, extensions.SnapshotOptions{
		FeaturePlanes: testkit.FreezeTestBundle(testkit.TestFeatureBundle{
			CompactionPreservers: []compaction.Preserver{preserver},
		}),
	})
	ex.CompactionDetector = detector
	ex.Backends = stubBeforeRequestBackend()
	return ex
}

// TestCompactionAdmission_policyGapDoesNotLeakStaleObservation proves the
// per-turn detector epoch boundary through the executor: a policy-off turn in
// the same A-leg clears the epoch, so the first re-enabled turn installs a
// fresh baseline instead of inferring compaction from pre-gap history. The
// control repeats the same reduction with no gap and must emit, so an empty
// result above is not explained by a non-matching request shape.
func TestCompactionAdmission_policyGapDoesNotLeakStaleObservation(t *testing.T) {
	t.Parallel()
	detector := &forTurnRecordingDetector{Detector: compactiondetect.New(compactiondetect.Config{})}
	preserver := &policyGapPreserver{}
	preserver.allow.Store(true)
	ex := policyGapExecutor(t, detector, preserver)

	run := func(call *aipapi.Call) {
		stream, err := ex.Execute(context.Background(), call)
		require.NoError(t, err)
		drain(t, stream)
	}
	newCall := func(prefix string) *aipapi.Call {
		return compactCall("admission-policy-gap", bigItems(prefix, "tail-one", "tail-two"))
	}
	// Carry the authoritative session and resume token so every turn resolves to
	// the same A-leg: the observation epoch is per A-leg, so a new A-leg would
	// make the gap assertion meaningless.
	resume := func(from, to *aipapi.Call) {
		to.Session.AuthoritativeSessionID = from.Session.AuthoritativeSessionID
		to.Session.ResumeToken = from.Session.ResumeToken
	}

	first := newCall(bigText(40000))
	run(first)
	turns := detector.admissions()
	require.Len(t, turns, 1)
	require.True(t, turns[0].active)
	opened, events := preserver.snapshot()
	require.Equal(t, 1, opened, "baseline turn must open exactly one preserver callback")
	require.Empty(t, events, "baseline turn emitted a compaction event")

	preserver.allow.Store(false)
	second := newCall(bigText(6000))
	resume(first, second)
	run(second)
	turns = detector.admissions()
	require.Len(t, turns, 2)
	require.False(t, turns[1].active, "policy-off turn must clear the observation epoch")
	require.Equal(t, turns[0].aLegID, turns[1].aLegID, "the gap must occur in the same A-leg")
	opened, _ = preserver.snapshot()
	require.Equal(t, 1, opened, "policy-off turn must not run preserver callbacks")

	preserver.allow.Store(true)
	third := newCall(bigText(6000))
	resume(first, third)
	run(third)
	turns = detector.admissions()
	require.Len(t, turns, 3)
	require.True(t, turns[2].active)
	require.Equal(t, turns[0].aLegID, turns[2].aLegID, "the re-enabled turn must stay in the same A-leg")
	opened, events = preserver.snapshot()
	require.Equal(t, 2, opened, "re-enabled turn must open one preserver callback")
	require.Empty(t, events, "first re-enabled turn compared against pre-gap history")

	controlDetector := &forTurnRecordingDetector{Detector: compactiondetect.New(compactiondetect.Config{})}
	controlPreserver := &policyGapPreserver{}
	controlPreserver.allow.Store(true)
	control := policyGapExecutor(t, controlDetector, controlPreserver)
	controlFirst := compactCall("admission-policy-control", bigItems(bigText(40000), "tail-one", "tail-two"))
	controlStream, err := control.Execute(context.Background(), controlFirst)
	require.NoError(t, err)
	drain(t, controlStream)
	controlSecond := compactCall("admission-policy-control", bigItems(bigText(6000), "tail-one", "tail-two"))
	resume(controlFirst, controlSecond)
	controlStream, err = control.Execute(context.Background(), controlSecond)
	require.NoError(t, err)
	drain(t, controlStream)
	_, controlEvents := controlPreserver.snapshot()
	require.Len(t, controlEvents, 1, "control: the contiguous reduction must emit a history heuristic")
	require.Equal(t, compaction.EvidenceHistoryHeuristic, controlEvents[0].Evidence)
}
