package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

func seedRecorderSession(ctx context.Context, t *testing.T, st *memory.Store, sid domain.SessionID, pol domain.PolicyMetadata) {
	t.Helper()
	fp := domain.TokenFingerprint{}
	fp[4] = 9
	if _, err := st.Create(ctx, domain.CreateRecord{
		SessionID: sid, ResumeFingerprint: fp,
		Owner: domain.PrincipalRef{ID: "owner-x"}, Workspace: domain.WorkspaceRef{ID: "ws-x"},
		Policy: pol, ALegID: "aleg", ResumeEligible: true, CreatedAt: time.Unix(1, 0),
	}); err != nil {
		t.Fatal(err)
	}
}

func deltaText(i int) string {
	return fmt.Sprintf("%08d", i) + strings.Repeat("x", 32)
}

func TestRecorder_BoundaryMode_onlyBoundariesRecorded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := memory.New(memory.Options{})
	sid := domain.SessionID("sess-boundary")
	pol := domain.PolicyMetadata{TranscriptEnabled: true, RedactionProfile: "standard", AuditMode: "best_effort"}
	seedRecorderSession(ctx, t, st, sid, pol)
	rec, err := app.NewRecorder(st, app.WithStreamRecordingMode(app.StreamRecordingBoundary))
	if err != nil {
		t.Fatal(err)
	}

	const textDeltas = 1500
	var fullText strings.Builder
	base := time.Unix(1000, 0)
	record := func(in app.StreamEventRecordInput) {
		t.Helper()
		if err := rec.RecordPostHookStreamEvent(ctx, in); err != nil {
			t.Fatalf("record %s: %v", in.EventKind, err)
		}
	}
	record(app.StreamEventRecordInput{
		Now: base, SessionID: sid, TurnID: "t1", BLegID: "b1", BackendID: "be",
		Policy: pol, EventKind: "response_started", EventPayloadJSON: `{"kind":"response_started","message_index":0}`,
	})
	for i := 0; i < textDeltas; i++ {
		d := deltaText(i)
		fullText.WriteString(d)
		record(app.StreamEventRecordInput{
			Now: base.Add(time.Duration(i) * time.Millisecond), SessionID: sid, TurnID: "t1", BLegID: "b1", BackendID: "be",
			Policy: pol, EventKind: "text_delta",
			EventPayloadJSON: fmt.Sprintf(`{"delta":%q,"kind":"text_delta","message_index":0}`, d),
		})
	}
	var fullReasoning strings.Builder
	for i := 0; i < 5; i++ {
		d := fmt.Sprintf("reason-%d", i)
		fullReasoning.WriteString(d)
		record(app.StreamEventRecordInput{
			Now: base.Add(time.Hour), SessionID: sid, TurnID: "t1", BLegID: "b1", BackendID: "be",
			Policy: pol, EventKind: "reasoning_delta",
			EventPayloadJSON: fmt.Sprintf(`{"delta":%q,"kind":"reasoning_delta","message_index":0}`, d),
		})
	}
	record(app.StreamEventRecordInput{
		Now: base.Add(2 * time.Hour), SessionID: sid, TurnID: "t1", BLegID: "b1", BackendID: "be",
		Policy: pol, EventKind: "tool_call_started",
		EventPayloadJSON:     `{"kind":"tool_call_started","message_index":0,"tool_call_id":"c1","tool_name":"lookup"}`,
		AccumulatedText:      fullText.String(),
		AccumulatedReasoning: fullReasoning.String(),
	})
	var fullArgs strings.Builder
	for _, frag := range []string{`{"q":`, `"needle"`, `}`} {
		fullArgs.WriteString(frag)
		record(app.StreamEventRecordInput{
			Now: base.Add(3 * time.Hour), SessionID: sid, TurnID: "t1", BLegID: "b1", BackendID: "be",
			Policy: pol, EventKind: "tool_call_args_delta",
			EventPayloadJSON: fmt.Sprintf(`{"delta":%q,"kind":"tool_call_args_delta","message_index":0,"tool_call_id":"c1","tool_name":"lookup"}`, frag),
		})
	}
	record(app.StreamEventRecordInput{
		Now: base.Add(4 * time.Hour), SessionID: sid, TurnID: "t1", BLegID: "b1", BackendID: "be",
		Policy: pol, EventKind: "tool_call_finished",
		EventPayloadJSON:     `{"kind":"tool_call_finished","message_index":0,"tool_call_id":"c1","tool_name":"lookup"}`,
		AccumulatedText:      fullText.String(),
		AccumulatedReasoning: fullReasoning.String(),
		AccumulatedToolArgs:  fullArgs.String(),
	})
	record(app.StreamEventRecordInput{
		Now: base.Add(5 * time.Hour), SessionID: sid, TurnID: "t1", BLegID: "b1", BackendID: "be",
		Policy: pol, EventKind: "usage_delta", IsUsageEvent: true,
		InputTokens: 11, OutputTokens: 22,
		EventPayloadJSON:     `{"kind":"usage_delta","message_index":0}`,
		AccumulatedText:      fullText.String(),
		AccumulatedReasoning: fullReasoning.String(),
		AccumulatedToolArgs:  fullArgs.String(),
	})
	record(app.StreamEventRecordInput{
		Now: base.Add(6 * time.Hour), SessionID: sid, TurnID: "t1", BLegID: "b1", BackendID: "be",
		Policy: pol, EventKind: "response_finished", IsUsageEvent: true,
		EventPayloadJSON:     `{"finish_reason":"stop","kind":"response_finished","message_index":0}`,
		AccumulatedText:      fullText.String(),
		AccumulatedReasoning: fullReasoning.String(),
		AccumulatedToolArgs:  fullArgs.String(),
	})

	tx, err := st.Transcript(ctx, sid, domain.ReadOptions{Limit: 5000})
	if err != nil {
		t.Fatal(err)
	}
	wantKinds := []string{"response_started", "tool_call_started", "tool_call_finished", "usage_delta", "response_finished"}
	if len(tx) != len(wantKinds) {
		t.Fatalf("want %d boundary transcript rows, got %d", len(wantKinds), len(tx))
	}
	var finishPayload map[string]any
	for i, row := range tx {
		var env map[string]any
		if err := json.Unmarshal([]byte(row.PayloadRef), &env); err != nil {
			t.Fatalf("row %d payload: %v", i, err)
		}
		if env["kind"] != wantKinds[i] {
			t.Fatalf("row %d kind = %v, want %s", i, env["kind"], wantKinds[i])
		}
		if i == len(tx)-1 {
			finishPayload = env
		}
	}
	if got := finishPayload["accumulated_text"]; got != fullText.String() {
		t.Fatalf("finish accumulated_text mismatch: got %d bytes, want %d", len(fmt.Sprint(got)), fullText.Len())
	}
	if got := finishPayload["accumulated_reasoning"]; got != fullReasoning.String() {
		t.Fatalf("finish accumulated_reasoning = %v, want %q", got, fullReasoning.String())
	}
	if got := finishPayload["accumulated_tool_args"]; got != fullArgs.String() {
		t.Fatalf("finish accumulated_tool_args = %v, want %q", got, fullArgs.String())
	}

	audits, err := st.Audit(ctx, sid, domain.ReadOptions{Limit: 5000})
	if err != nil {
		t.Fatal(err)
	}
	streamAudits := 0
	for _, row := range audits {
		if row.Action != "stream_post_hook" {
			continue
		}
		streamAudits++
		if strings.Contains(row.Result, fullText.String()) {
			t.Fatal("audit row leaked accumulated text in digest mode")
		}
		if !strings.Contains(row.Result, `"event_digest"`) {
			t.Fatalf("audit row missing event_digest: %s", row.Result)
		}
	}
	if streamAudits != len(wantKinds) {
		t.Fatalf("want %d boundary audit rows, got %d", len(wantKinds), streamAudits)
	}

	rollup, ok := any(st).(app.SessionUsageRollup)
	if !ok {
		t.Fatal("memory store does not implement SessionUsageRollup")
	}
	inTok, outTok, err := rollup.UsageTokenTotals(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if inTok != 11 || outTok != 22 {
		t.Fatalf("usage totals = (%d,%d), want (11,22)", inTok, outTok)
	}
}

func TestRecorder_BoundaryMode_matchesPerDeltaAssembled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pol := domain.PolicyMetadata{TranscriptEnabled: true, RedactionProfile: "standard", AuditMode: "full"}

	// Per-delta: assemble content from the recorded delta rows.
	stDelta := memory.New(memory.Options{})
	sidDelta := domain.SessionID("sess-per-delta")
	seedRecorderSession(ctx, t, stDelta, sidDelta, pol)
	recDelta, err := app.NewRecorder(stDelta, app.WithStreamRecordingMode(app.StreamRecordingPerDelta))
	if err != nil {
		t.Fatal(err)
	}
	deltas := []string{"alpha ", "beta", "gamma"}
	for i, d := range deltas {
		if err := recDelta.RecordPostHookStreamEvent(ctx, app.StreamEventRecordInput{
			Now: time.Unix(int64(100+i), 0), SessionID: sidDelta, TurnID: "t1", BLegID: "b1", BackendID: "be",
			Policy: pol, EventKind: "text_delta",
			EventPayloadJSON: fmt.Sprintf(`{"delta":%q,"kind":"text_delta","message_index":0}`, d),
		}); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := stDelta.Transcript(ctx, sidDelta, domain.ReadOptions{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var assembled strings.Builder
	for _, row := range tx {
		var env struct {
			Event struct {
				Delta string `json:"delta"`
			} `json:"event"`
		}
		if err := json.Unmarshal([]byte(row.PayloadRef), &env); err != nil {
			t.Fatal(err)
		}
		assembled.WriteString(env.Event.Delta)
	}

	// Boundary: same deltas produce no rows; the finish row carries the
	// accumulated text byte-identical to the per-delta assembly.
	stBoundary := memory.New(memory.Options{})
	sidBoundary := domain.SessionID("sess-boundary-eq")
	seedRecorderSession(ctx, t, stBoundary, sidBoundary, pol)
	recBoundary, err := app.NewRecorder(stBoundary, app.WithStreamRecordingMode(app.StreamRecordingBoundary))
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range deltas {
		if err := recBoundary.RecordPostHookStreamEvent(ctx, app.StreamEventRecordInput{
			Now: time.Unix(int64(100+i), 0), SessionID: sidBoundary, TurnID: "t1", BLegID: "b1", BackendID: "be",
			Policy: pol, EventKind: "text_delta",
			EventPayloadJSON: fmt.Sprintf(`{"delta":%q,"kind":"text_delta","message_index":0}`, d),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := recBoundary.RecordPostHookStreamEvent(ctx, app.StreamEventRecordInput{
		Now: time.Unix(200, 0), SessionID: sidBoundary, TurnID: "t1", BLegID: "b1", BackendID: "be",
		Policy: pol, EventKind: "response_finished", IsUsageEvent: true,
		EventPayloadJSON:    `{"finish_reason":"stop","kind":"response_finished","message_index":0}`,
		AccumulatedText:     assembled.String(),
		AccumulatedToolArgs: `{"q":"needle"}`,
	}); err != nil {
		t.Fatal(err)
	}
	txB, err := stBoundary.Transcript(ctx, sidBoundary, domain.ReadOptions{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(txB) != 1 {
		t.Fatalf("want 1 boundary transcript row, got %d", len(txB))
	}
	var finish struct {
		AccumulatedText string `json:"accumulated_text"`
	}
	if err := json.Unmarshal([]byte(txB[0].PayloadRef), &finish); err != nil {
		t.Fatal(err)
	}
	if finish.AccumulatedText != assembled.String() {
		t.Fatalf("boundary accumulated_text %q != per-delta assembled %q", finish.AccumulatedText, assembled.String())
	}

	// AuditMode full: the audit row also carries the accumulated text.
	audits, err := stBoundary.Audit(ctx, sidBoundary, domain.ReadOptions{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range audits {
		if row.Action == "stream_post_hook" && strings.Contains(row.Result, `"accumulated_text":"alpha betagamma"`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("full audit row missing accumulated_text: %+v", audits)
	}
}

func TestRecorder_BoundaryMode_capHoldsMoreTurns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pol := domain.PolicyMetadata{TranscriptEnabled: true, RedactionProfile: "standard", AuditMode: "best_effort"}
	const (
		turns         = 300
		deltasPerTurn = 20
		evidenceCap   = 1 << 20
	)
	run := func(t *testing.T, mode app.StreamRecordingMode) (completedTurns int, failed bool) {
		t.Helper()
		st := memory.New(memory.Options{MaxEvidenceBytes: evidenceCap})
		sid := domain.SessionID("sess-cap-" + string(mode))
		seedRecorderSession(ctx, t, st, sid, pol)
		rec, err := app.NewRecorder(st, app.WithStreamRecordingMode(mode))
		if err != nil {
			t.Fatal(err)
		}
		for turn := 0; turn < turns; turn++ {
			turnID := domain.TurnID(fmt.Sprintf("turn-%d", turn))
			var text strings.Builder
			for i := 0; i < deltasPerTurn; i++ {
				d := deltaText(i)
				text.WriteString(d)
				if err := rec.RecordPostHookStreamEvent(ctx, app.StreamEventRecordInput{
					Now: time.Unix(int64(1000+turn*100+i), 0), SessionID: sid, TurnID: turnID, BLegID: "b1", BackendID: "be",
					Policy: pol, EventKind: "text_delta",
					EventPayloadJSON: fmt.Sprintf(`{"delta":%q,"kind":"text_delta","message_index":0}`, d),
				}); err != nil {
					return turn, true
				}
			}
			if err := rec.RecordPostHookStreamEvent(ctx, app.StreamEventRecordInput{
				Now: time.Unix(int64(2000+turn*100), 0), SessionID: sid, TurnID: turnID, BLegID: "b1", BackendID: "be",
				Policy: pol, EventKind: "response_finished", IsUsageEvent: true,
				EventPayloadJSON: `{"finish_reason":"stop","kind":"response_finished","message_index":0}`,
				AccumulatedText:  text.String(),
			}); err != nil {
				return turn, true
			}
			completedTurns = turn + 1
		}
		return completedTurns, false
	}

	boundaryDone, boundaryFailed := run(t, app.StreamRecordingBoundary)
	if boundaryFailed || boundaryDone != turns {
		t.Fatalf("boundary mode completed %d/%d turns (failed=%v), want all", boundaryDone, turns, boundaryFailed)
	}
	deltaDone, deltaFailed := run(t, app.StreamRecordingPerDelta)
	if !deltaFailed || deltaDone >= turns {
		t.Fatalf("per-delta mode completed %d/%d turns (failed=%v), want retention failure before all turns", deltaDone, turns, deltaFailed)
	}
}

// TestRecorder_BoundaryMode_toolHeavyTurnCapCharge characterizes the
// aggregate cap charge for a tool-heavy turn (review M2): boundary rows
// re-charge the full accumulated snapshot at every boundary, so for large
// accumulated text with many boundaries the aggregate can exceed the
// per-delta charge for the identical stream. The pinned property is the
// bound, not the ratio: the evidence cap still bounds total retained
// charge and the recorder surfaces the retention sentinel (the pipeline
// maps it to its mandatory/best-effort outcomes; the stream itself is
// unaffected by the recorder). Mitigation was rejected for this slice:
// suppressing unchanged snapshots would distort row semantics (every
// boundary row must carry the snapshot its readers expect), so the
// caveat is documented at the configuration surface instead.
func TestRecorder_BoundaryMode_toolHeavyTurnCapCharge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pol := domain.PolicyMetadata{TranscriptEnabled: true, RedactionProfile: "standard", AuditMode: "best_effort"}
	const (
		textDeltas  = 4
		chunkBytes  = 8 << 10
		toolPairs   = 60
		evidenceCap = 1 << 20
	)
	accumulated := strings.Repeat("x", textDeltas*chunkBytes)
	chunk := strings.Repeat("x", chunkBytes)

	buildEvents := func(mode app.StreamRecordingMode) []app.StreamEventRecordInput {
		collect := func(in app.StreamEventRecordInput) app.StreamEventRecordInput {
			if mode == app.StreamRecordingBoundary && !app.IsCoalescedDeltaKind(in.EventKind) {
				in.AccumulatedText = accumulated
			}
			return in
		}
		events := make([]app.StreamEventRecordInput, 0, textDeltas+2*toolPairs+1)
		for i := 0; i < textDeltas; i++ {
			events = append(events, collect(app.StreamEventRecordInput{
				Now: time.Unix(int64(1000+i), 0), SessionID: "placeholder", TurnID: "t1", BLegID: "b1", BackendID: "be",
				Policy: pol, EventKind: "text_delta",
				EventPayloadJSON: fmt.Sprintf(`{"delta":%q,"kind":"text_delta","message_index":0}`, chunk),
			}))
		}
		for i := 0; i < toolPairs; i++ {
			callID := fmt.Sprintf("c%d", i)
			for _, kind := range []string{"tool_call_started", "tool_call_finished"} {
				events = append(events, collect(app.StreamEventRecordInput{
					Now: time.Unix(int64(2000+i*2), 0), SessionID: "placeholder", TurnID: "t1", BLegID: "b1", BackendID: "be",
					Policy: pol, EventKind: kind,
					EventPayloadJSON: fmt.Sprintf(`{"kind":%q,"message_index":0,"tool_call_id":%q,"tool_name":"lookup"}`, kind, callID),
				}))
			}
		}
		events = append(events, collect(app.StreamEventRecordInput{
			Now: time.Unix(9000, 0), SessionID: "placeholder", TurnID: "t1", BLegID: "b1", BackendID: "be",
			Policy: pol, EventKind: "response_finished", IsUsageEvent: true,
			EventPayloadJSON: `{"finish_reason":"stop","kind":"response_finished","message_index":0}`,
		}))
		return events
	}

	run := func(t *testing.T, mode app.StreamRecordingMode) (completed int, retainedStrings int64, st *memory.Store, retentionErr error) {
		t.Helper()
		st = memory.New(memory.Options{MaxEvidenceBytes: evidenceCap})
		sid := domain.SessionID("sess-cap-toolheavy-" + string(mode))
		seedRecorderSession(ctx, t, st, sid, pol)
		rec, err := app.NewRecorder(st, app.WithStreamRecordingMode(mode))
		if err != nil {
			t.Fatal(err)
		}
		events := buildEvents(mode)
		for i := range events {
			events[i].SessionID = sid
			if err := rec.RecordPostHookStreamEvent(ctx, events[i]); err != nil {
				if !errors.Is(err, domain.ErrEvidenceRetentionLimit) {
					t.Fatalf("%s event %d (%s): unexpected error %v", mode, i, events[i].EventKind, err)
				}
				retentionErr = err
				break
			}
			completed++
		}
		tx, err := st.Transcript(ctx, sid, domain.ReadOptions{Limit: 10000})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range tx {
			retainedStrings += int64(len(row.PayloadRef))
		}
		audits, err := st.Audit(ctx, sid, domain.ReadOptions{Limit: 10000})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range audits {
			retainedStrings += int64(len(row.Result))
		}
		return completed, retainedStrings, st, retentionErr
	}

	perDeltaCompleted, perDeltaStrings, _, perDeltaErr := run(t, app.StreamRecordingPerDelta)
	wantEvents := textDeltas + 2*toolPairs + 1
	if perDeltaErr != nil || perDeltaCompleted != wantEvents {
		t.Fatalf("per-delta completed %d/%d (err=%v), want the identical stream to fit the same cap", perDeltaCompleted, wantEvents, perDeltaErr)
	}

	boundaryCompleted, boundaryStrings, stBoundary, boundaryErr := run(t, app.StreamRecordingBoundary)
	boundaryTools := boundaryCompleted - textDeltas
	t.Logf("tool-heavy cap charge: snapshot=%dB boundaries=%d cap=%dB per-delta completed=%d/%d retainedStrings=%d; boundary completed=%d (tools=%d) retainedStrings=%d retention=%v",
		len(accumulated), 2*toolPairs, evidenceCap, perDeltaCompleted, wantEvents, perDeltaStrings, boundaryCompleted, boundaryTools, boundaryStrings, boundaryErr != nil)
	if boundaryErr == nil || !errors.Is(boundaryErr, domain.ErrEvidenceRetentionLimit) {
		t.Fatalf("boundary err=%v, want ErrEvidenceRetentionLimit", boundaryErr)
	}
	if boundaryTools <= 0 || boundaryTools >= 2*toolPairs {
		t.Fatalf("boundary recorded %d tool-boundary events before retention, want some but fewer than %d", boundaryTools, 2*toolPairs)
	}
	if boundaryStrings > evidenceCap {
		t.Fatalf("retained strings %d exceed evidence cap %d; cap must bound total charge", boundaryStrings, evidenceCap)
	}

	// The store stays readable and bounded after retention: a further
	// boundary record is rejected with the same sentinel, not a panic or
	// a partial-charge escape.
	rec, err := app.NewRecorder(stBoundary, app.WithStreamRecordingMode(app.StreamRecordingBoundary))
	if err != nil {
		t.Fatal(err)
	}
	err = rec.RecordPostHookStreamEvent(ctx, app.StreamEventRecordInput{
		Now: time.Unix(9100, 0), SessionID: "sess-cap-toolheavy-boundary", TurnID: "t1", BLegID: "b1", BackendID: "be",
		Policy: pol, EventKind: "tool_call_started",
		EventPayloadJSON: `{"kind":"tool_call_started","message_index":0,"tool_call_id":"late","tool_name":"lookup"}`,
		AccumulatedText:  accumulated,
	})
	if !errors.Is(err, domain.ErrEvidenceRetentionLimit) {
		t.Fatalf("post-retention boundary err=%v, want ErrEvidenceRetentionLimit", err)
	}
}

func TestRecorder_RequiresPerDeltaStreamEvents(t *testing.T) {
	t.Parallel()
	st := memory.New(memory.Options{})

	boundary, err := app.NewRecorder(st, app.WithStreamRecordingMode(app.StreamRecordingBoundary))
	if err != nil {
		t.Fatal(err)
	}
	if boundary.RequiresPerDeltaStreamEvents() {
		t.Fatal("boundary recorder must not require per-delta stream events")
	}

	perDelta, err := app.NewRecorder(st, app.WithStreamRecordingMode(app.StreamRecordingPerDelta))
	if err != nil {
		t.Fatal(err)
	}
	if !perDelta.RequiresPerDeltaStreamEvents() {
		t.Fatal("per-delta recorder must require per-delta stream events")
	}

	zeroValue, err := app.NewRecorder(st)
	if err != nil {
		t.Fatal(err)
	}
	if !zeroValue.RequiresPerDeltaStreamEvents() {
		t.Fatal("zero-value recorder (NewRecorder without option) must require per-delta stream events")
	}

	var nilRecorder *app.Recorder
	if !nilRecorder.RequiresPerDeltaStreamEvents() {
		t.Fatal("nil recorder must conservatively require per-delta stream events")
	}
}
