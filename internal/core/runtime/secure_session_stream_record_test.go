package runtime

import (
	"context"
	stdjson "encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/b2bua"
	"github.com/aiproxer/aiproxer/internal/core/execctx"
	"github.com/aiproxer/aiproxer/internal/core/routing"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	secureapp "github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// expectedStreamEventWire is the original map form of the secure-session
// wire snapshot, kept as the byte-equality oracle for streamEventWireJSON
// for valid UTF-8 cases (the invalid-UTF8 delta case is pinned separately).
func expectedStreamEventWire(ev aipapi.Event) map[string]any {
	w := map[string]any{
		"kind":          ev.Kind,
		"message_index": ev.MessageIndex,
	}
	if ev.ToolCallID != "" {
		w["tool_call_id"] = ev.ToolCallID
	}
	if ev.ToolName != "" {
		w["tool_name"] = ev.ToolName
	}
	if ev.Delta != "" {
		if len(ev.Delta) > 4096 {
			w["delta_digest"] = map[string]any{"len": len(ev.Delta)}
		} else {
			w["delta"] = ev.Delta
		}
	}
	if ev.WarningCode != "" {
		w["warning_code"] = ev.WarningCode
	}
	if ev.ErrorCode != "" {
		w["error_code"] = ev.ErrorCode
	}
	if ev.FinishReason != "" {
		w["finish_reason"] = ev.FinishReason
	}
	return w
}

func TestStreamEventWireJSON_ByteIdenticalToMapMarshal(t *testing.T) {
	t.Parallel()
	cases := []aipapi.Event{
		{Kind: aipapi.EventTextDelta, Delta: "0123456789abcdefghijklmnopqrstuvwxyzABCD"},
		{Kind: aipapi.EventTextDelta, Delta: "<tag>&\"quoted\"\\slash\nnewline\ttab"},
		{Kind: aipapi.EventTextDelta, Delta: "uni\U0001F600 \u2028 sep", MessageIndex: 3},
		{Kind: aipapi.EventTextDelta, Delta: "bad\xffutf8"},
		{Kind: aipapi.EventTextDelta, Delta: strings.Repeat("x", 4096)},
		{Kind: aipapi.EventTextDelta, Delta: strings.Repeat("x", 4097)},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "call_1", ToolName: "lookup"},
		{Kind: aipapi.EventWarning, WarningCode: "w1"},
		{Kind: aipapi.EventResponseFinished, FinishReason: "stop", ErrorCode: "e1"},
		{Kind: aipapi.EventResponseStarted},
		{},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c", ToolName: "t", Delta: "{}", MessageIndex: 42, WarningCode: "w", ErrorCode: "e", FinishReason: "f"},
	}
	for i, ev := range cases {
		var want []byte
		if ev.Delta == "bad\xffutf8" {
			// Invalid UTF-8 follows the AppendJSONString contract (each invalid
			// byte is \ufffd), not the stdlib jsonv2 Marshal oracle used for
			// the valid cases below.
			want = []byte(`{"delta":"bad\ufffdutf8","kind":"text_delta","message_index":0}`)
		} else {
			var err error
			want, err = stdjson.Marshal(expectedStreamEventWire(ev))
			if err != nil {
				t.Fatal(err)
			}
		}
		if got := streamEventWireJSON(ev); got != string(want) {
			t.Fatalf("case %d (%s): got %s want %s", i, ev.Kind, got, want)
		}
	}
}

type capturingStreamRecorder struct {
	inputs []secureapp.StreamEventRecordInput
}

func (c *capturingStreamRecorder) RecordClientTurnAfterGate(_ context.Context, _ secureapp.ClientTurnRecordInput) error {
	return nil
}

func (c *capturingStreamRecorder) RecordPostHookStreamEvent(_ context.Context, in secureapp.StreamEventRecordInput) error {
	c.inputs = append(c.inputs, in)
	return nil
}

func streamRecordTestPipeline(mode secureapp.StreamRecordingMode) (*responsePipeline, *capturingStreamRecorder, *attemptSession, responseRequestEvidence) {
	rec := &capturingStreamRecorder{}
	p := newResponsePipeline()
	p.secureSessionRecorder = rec
	p.secureStreamRecording = mode
	attempt := &attemptSession{
		bleg: b2bua.BLegRecord{BLegID: "b1"},
		cand: routing.AttemptCandidate{Primary: routing.Primary{Backend: "be"}},
	}
	evidence := responseRequestEvidence{
		traceID: "tr-1",
		secureTurn: execctx.SecureSessionTurn{
			SessionID: "s1", TurnID: "t1",
			Policy: domain.PolicyMetadata{TranscriptEnabled: true, RedactionProfile: "standard"},
		},
		secureTurnOK: true,
	}
	return p, rec, attempt, evidence
}

func TestRecordClientFacing_BoundaryModeSkipsDeltasWithAccumulatedSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p, rec, attempt, evidence := streamRecordTestPipeline(secureapp.StreamRecordingBoundary)

	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "hello "})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "world"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "thinking"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: "lookup", Delta: `{"q":1}`})

	for _, ev := range []aipapi.Event{
		{Kind: aipapi.EventTextDelta, Delta: "more"},
		{Kind: aipapi.EventReasoningDelta, Delta: "more"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", Delta: "more"},
	} {
		res := p.recordClientFacingEvidence(ctx, evidence, attempt, ev, false)
		if res.outcome != responseRecordingSkipped {
			t.Fatalf("delta %s outcome = %v, want skipped", ev.Kind, res.outcome)
		}
	}
	if len(rec.inputs) != 0 {
		t.Fatalf("boundary deltas reached recorder: %+v", rec.inputs)
	}

	res := p.recordClientFacingEvidence(ctx, evidence, attempt, aipapi.Event{
		Kind: aipapi.EventToolCallStarted, ToolCallID: "c1", ToolName: "lookup",
	}, false)
	if res.outcome != responseRecordingRecorded || len(rec.inputs) != 1 {
		t.Fatalf("tool started outcome=%v inputs=%d, want recorded/1", res.outcome, len(rec.inputs))
	}
	in := rec.inputs[0]
	if in.AccumulatedText != "hello world" || in.AccumulatedReasoning != "thinking" || in.AccumulatedToolArgs != `{"q":1}` {
		t.Fatalf("accumulated = (%q,%q,%q), want (hello world, thinking, {\"q\":1})",
			in.AccumulatedText, in.AccumulatedReasoning, in.AccumulatedToolArgs)
	}

	res = p.recordClientFacingEvidence(ctx, evidence, attempt, aipapi.Event{Kind: aipapi.EventUsageDelta, InputTokens: 3}, false)
	if res.outcome != responseRecordingRecorded || len(rec.inputs) != 2 {
		t.Fatalf("usage outcome=%v inputs=%d, want recorded/2", res.outcome, len(rec.inputs))
	}
}

func TestRecordClientFacing_PerDeltaModeRecordsDeltasWithoutSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p, rec, attempt, evidence := streamRecordTestPipeline(secureapp.StreamRecordingPerDelta)

	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "hello"})
	res := p.recordClientFacingEvidence(ctx, evidence, attempt, aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "hello"}, false)
	if res.outcome != responseRecordingRecorded || len(rec.inputs) != 1 {
		t.Fatalf("delta outcome=%v inputs=%d, want recorded/1", res.outcome, len(rec.inputs))
	}
	if rec.inputs[0].AccumulatedText != "" {
		t.Fatalf("per-delta mode attached snapshot %q, want empty", rec.inputs[0].AccumulatedText)
	}
}

type recordedStreamRow struct {
	Kind               string `json:"kind"`
	AccumulatedText    string `json:"accumulated_text"`
	AccumulatedReason  string `json:"accumulated_reasoning"`
	AccumulatedToolArg string `json:"accumulated_tool_args"`
	Event              struct {
		Delta string `json:"delta"`
	} `json:"event"`
}

func boundaryRowTestPipeline(t *testing.T, mode secureapp.StreamRecordingMode, sid string) (*responsePipeline, *memory.Store, *attemptSession, recvTurnFacts) {
	t.Helper()
	ctx := context.Background()
	st := memory.New(memory.Options{})
	pol := domain.PolicyMetadata{TranscriptEnabled: true, RedactionProfile: "standard", AuditMode: "best_effort"}
	fp := domain.TokenFingerprint{}
	fp[7] = 3
	if _, err := st.Create(ctx, domain.CreateRecord{
		SessionID: domain.SessionID(sid), ResumeFingerprint: fp,
		Owner: domain.PrincipalRef{ID: "owner-x"}, Workspace: domain.WorkspaceRef{ID: "ws-x"},
		Policy: pol, ALegID: "aleg", ResumeEligible: true, CreatedAt: time.Unix(1, 0),
	}); err != nil {
		t.Fatal(err)
	}
	rec, err := secureapp.NewRecorder(st, secureapp.WithStreamRecordingMode(mode))
	if err != nil {
		t.Fatal(err)
	}
	p := newResponsePipeline()
	p.secureSessionRecorder = rec
	p.secureStreamRecording = mode
	attempt := &attemptSession{
		bleg: b2bua.BLegRecord{BLegID: "b1"},
		cand: routing.AttemptCandidate{Primary: routing.Primary{Backend: "be"}},
	}
	facts := recvTurnFacts{
		traceID: "tr-1",
		secureTurn: execctx.SecureSessionTurn{
			SessionID: domain.SessionID(sid), TurnID: "t1", Policy: pol,
		},
		secureTurnOK: true,
	}
	return p, st, attempt, facts
}

func readRecordedStreamRows(t *testing.T, st *memory.Store, sid string) []recordedStreamRow {
	t.Helper()
	tx, err := st.Transcript(context.Background(), domain.SessionID(sid), domain.ReadOptions{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	rows := make([]recordedStreamRow, 0, len(tx))
	for _, item := range tx {
		var row recordedStreamRow
		if err := stdjson.Unmarshal([]byte(item.PayloadRef), &row); err != nil {
			t.Fatalf("transcript row: %v (%s)", err, item.PayloadRef)
		}
		rows = append(rows, row)
	}
	return rows
}

func TestRecordClientFacingStaged_BoundaryFoldsBatchPrefix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p, st, attempt, facts := boundaryRowTestPipeline(t, secureapp.StreamRecordingBoundary, "sess-staged")

	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "prior-"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventReasoningDelta, Delta: "priorR-"})
	p.rememberClientEvent(aipapi.Event{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c0", Delta: "priorArgs-"})

	batch := []aipapi.Event{
		{Kind: aipapi.EventTextDelta, Delta: "A"},
		{Kind: aipapi.EventReasoningDelta, Delta: "R1"},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "c1", ToolName: "lookup"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: "lookup", Delta: `{"q":`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "c1", ToolName: "lookup"},
		{Kind: aipapi.EventTextDelta, Delta: "B"},
		{Kind: aipapi.EventResponseFinished, FinishReason: "stop"},
	}
	for i, ev := range batch {
		res := p.recordClientFacingStaged(ctx, facts, attempt, ev, false, batch[:i])
		if res.err != nil || res.mandatory() {
			t.Fatalf("staged record %d (%s): outcome=%v err=%v", i, ev.Kind, res.outcome, res.err)
		}
	}

	rows := readRecordedStreamRows(t, st, "sess-staged")
	wantKinds := []string{"tool_call_started", "tool_call_finished", "response_finished"}
	if len(rows) != len(wantKinds) {
		t.Fatalf("want %d boundary rows, got %d: %+v", len(wantKinds), len(rows), rows)
	}
	for i, want := range wantKinds {
		if rows[i].Kind != want {
			t.Fatalf("row %d kind=%q, want %q", i, rows[i].Kind, want)
		}
	}
	if rows[0].AccumulatedText != "prior-A" || rows[0].AccumulatedReason != "priorR-R1" || rows[0].AccumulatedToolArg != "priorArgs-" {
		t.Fatalf("tool_started snapshot=(%q,%q,%q), want (prior-A,priorR-R1,priorArgs-)", rows[0].AccumulatedText, rows[0].AccumulatedReason, rows[0].AccumulatedToolArg)
	}
	if rows[1].AccumulatedText != "prior-A" || rows[1].AccumulatedReason != "priorR-R1" || rows[1].AccumulatedToolArg != "priorArgs-{\"q\":" {
		t.Fatalf("tool_finished snapshot=(%q,%q,%q)", rows[1].AccumulatedText, rows[1].AccumulatedReason, rows[1].AccumulatedToolArg)
	}

	var wantText, wantReasoning, wantToolArgs strings.Builder
	wantText.WriteString("prior-")
	wantReasoning.WriteString("priorR-")
	wantToolArgs.WriteString("priorArgs-")
	for _, ev := range batch {
		switch ev.Kind {
		case aipapi.EventTextDelta:
			wantText.WriteString(ev.Delta)
		case aipapi.EventReasoningDelta:
			wantReasoning.WriteString(ev.Delta)
		case aipapi.EventToolCallArgsDelta:
			wantToolArgs.WriteString(ev.Delta)
		}
	}
	finish := rows[2]
	if finish.AccumulatedText != wantText.String() || finish.AccumulatedReason != wantReasoning.String() || finish.AccumulatedToolArg != wantToolArgs.String() {
		t.Fatalf("finish snapshot=(%q,%q,%q), want per-delta assembly (%q,%q,%q)", finish.AccumulatedText, finish.AccumulatedReason, finish.AccumulatedToolArg, wantText.String(), wantReasoning.String(), wantToolArgs.String())
	}
	if n := strings.Count(finish.AccumulatedText, "prior-"); n != 1 {
		t.Fatalf("accumulator prefix folded %d times, want exactly 1", n)
	}
	text, reasoning, toolArgs := p.boundaryContentSnapshot()
	if text != "prior-" || reasoning != "priorR-" || toolArgs != "priorArgs-" {
		t.Fatalf("staged folding mutated accumulator: (%q,%q,%q)", text, reasoning, toolArgs)
	}
}

func TestObserveClientFacing_BoundarySnapshotTimingMatchesPerDelta(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	stream := []aipapi.Event{
		{Kind: aipapi.EventTextDelta, Delta: "hello "},
		{Kind: aipapi.EventTextDelta, Delta: "world"},
		{Kind: aipapi.EventReasoningDelta, Delta: "think-"},
		{Kind: aipapi.EventReasoningDelta, Delta: "more"},
		{Kind: aipapi.EventToolCallStarted, ToolCallID: "c1", ToolName: "lookup"},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: "lookup", Delta: `{"q":`},
		{Kind: aipapi.EventToolCallArgsDelta, ToolCallID: "c1", ToolName: "lookup", Delta: `"x"}`},
		{Kind: aipapi.EventToolCallFinished, ToolCallID: "c1", ToolName: "lookup"},
		{Kind: aipapi.EventTextDelta, Delta: "!"},
		{Kind: aipapi.EventResponseFinished, FinishReason: "stop"},
	}
	drive := func(t *testing.T, mode secureapp.StreamRecordingMode, sid string) []recordedStreamRow {
		t.Helper()
		p, st, attempt, facts := boundaryRowTestPipeline(t, mode, sid)
		for i, ev := range stream {
			out, _, err := p.observeClientFacing(ctx, ev, responseEventInput{
				facts: facts, attempt: attempt, finalObserved: true,
				now: time.Unix(int64(100+i), 0),
			})
			if err != nil {
				t.Fatalf("%s observe %d (%s): %v", mode, i, ev.Kind, err)
			}
			if out.Kind != ev.Kind || out.Delta != ev.Delta {
				t.Fatalf("%s observe %d released (%s,%q), want (%s,%q)", mode, i, out.Kind, out.Delta, ev.Kind, ev.Delta)
			}
		}
		return readRecordedStreamRows(t, st, sid)
	}

	boundaryRows := drive(t, secureapp.StreamRecordingBoundary, "sess-observe-boundary")
	if len(boundaryRows) != 3 {
		t.Fatalf("boundary rows=%d, want 3: %+v", len(boundaryRows), boundaryRows)
	}
	started, finished, finish := boundaryRows[0], boundaryRows[1], boundaryRows[2]
	if started.Kind != "tool_call_started" || started.AccumulatedText != "hello world" || started.AccumulatedReason != "think-more" || started.AccumulatedToolArg != "" {
		t.Fatalf("tool_started row=%+v, want snapshot of exactly the deltas released before it", started)
	}
	if finished.Kind != "tool_call_finished" || finished.AccumulatedText != "hello world" || finished.AccumulatedToolArg != `{"q":"x"}` {
		t.Fatalf("tool_finished row=%+v, want args released before it and no later text", finished)
	}
	if finish.Kind != "response_finished" || finish.AccumulatedText != "hello world!" || finish.AccumulatedReason != "think-more" || finish.AccumulatedToolArg != `{"q":"x"}` {
		t.Fatalf("finish row=%+v, want snapshot including final delta", finish)
	}

	perDeltaRows := drive(t, secureapp.StreamRecordingPerDelta, "sess-observe-per-delta")
	if len(perDeltaRows) != len(stream) {
		t.Fatalf("per-delta rows=%d, want %d (one per event)", len(perDeltaRows), len(stream))
	}
	var text, reasoning, toolArgs strings.Builder
	for _, row := range perDeltaRows {
		switch row.Kind {
		case "text_delta":
			text.WriteString(row.Event.Delta)
		case "reasoning_delta":
			reasoning.WriteString(row.Event.Delta)
		case "tool_call_args_delta":
			toolArgs.WriteString(row.Event.Delta)
		}
	}
	if finish.AccumulatedText != text.String() || finish.AccumulatedReason != reasoning.String() || finish.AccumulatedToolArg != toolArgs.String() {
		t.Fatalf("boundary finish=(%q,%q,%q), per-delta assembly=(%q,%q,%q)", finish.AccumulatedText, finish.AccumulatedReason, finish.AccumulatedToolArg, text.String(), reasoning.String(), toolArgs.String())
	}
}
