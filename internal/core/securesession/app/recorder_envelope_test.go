package app_test

import (
	"context"
	stdjson "encoding/json"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

func newEnvelopeRecorder(t *testing.T, sid domain.SessionID, pol domain.PolicyMetadata) (*app.Recorder, *memory.Store) {
	t.Helper()
	ctx := context.Background()
	st := memory.New(memory.Options{})
	fp := domain.TokenFingerprint{}
	fp[3] = 3
	if _, err := st.Create(ctx, domain.CreateRecord{
		SessionID: sid, ResumeFingerprint: fp, Owner: domain.PrincipalRef{ID: "o"},
		Policy: pol, ALegID: "a", ResumeEligible: true, CreatedAt: time.Unix(1, 0),
	}); err != nil {
		t.Fatal(err)
	}
	rec, err := app.NewRecorder(st, app.WithStreamRecordingMode(app.StreamRecordingPerDelta))
	if err != nil {
		t.Fatal(err)
	}
	return rec, st
}

func TestRecorder_transcriptAndAuditExactBytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pol := domain.PolicyMetadata{
		TranscriptEnabled: true, AuditMode: "optional", RedactionProfile: "standard",
	}
	rec, st := newEnvelopeRecorder(t, "sess-env", pol)
	if err := rec.RecordPostHookStreamEvent(ctx, app.StreamEventRecordInput{
		Now: time.Unix(2, 0), SessionID: "sess-env", TurnID: "t1",
		TraceID: " tr1 ", BLegID: "b1", BackendID: "bk", Policy: pol,
		EventKind:               "text_delta ",
		EventPayloadJSON:        `{"delta":"hi"}`,
		ProviderCorrelationJSON: `{"x":1}`,
	}); err != nil {
		t.Fatal(err)
	}
	tx, err := st.Transcript(ctx, "sess-env", domain.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tx) != 1 {
		t.Fatalf("transcript items = %d, want 1", len(tx))
	}
	wantTx := `{"aip_transcript_v":1,"b_leg_id":"b1","backend_id":"bk","event":{"delta":"hi"},"kind":"text_delta","provider_correlation":{"x":1},"redaction_profile":"standard","trace_id":"tr1","transcript_enabled":true}`
	if tx[0].PayloadRef != wantTx {
		t.Fatalf("transcript payload:\n got %s\nwant %s", tx[0].PayloadRef, wantTx)
	}
	aud, err := st.Audit(ctx, "sess-env", domain.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(aud) != 1 {
		t.Fatalf("audit items = %d, want 1", len(aud))
	}
	wantAud := `{"audit_mode":"optional","b_leg_id":"b1","backend_id":"bk","event_digest":"{\"byte_len\":14,\"field_keys\":[\"delta\"]}","kind":"text_delta","provider_correlation":{"x":1},"raw_payload_denied":true,"redaction_profile":"standard","trace_id":"tr1","usage":false}`
	if aud[0].Result != wantAud {
		t.Fatalf("audit result:\n got %s\nwant %s", aud[0].Result, wantAud)
	}
}

func TestRecorder_auditFullModeExactBytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pol := domain.PolicyMetadata{
		TranscriptEnabled: false, AuditMode: "full", RedactionProfile: "",
	}
	rec, st := newEnvelopeRecorder(t, "sess-env-full", pol)
	if err := rec.RecordPostHookStreamEvent(ctx, app.StreamEventRecordInput{
		Now: time.Unix(2, 0), SessionID: "sess-env-full", TurnID: "t1",
		TraceID: "tr1", BLegID: "b1", BackendID: "bk", Policy: pol,
		EventKind:        "text_delta",
		EventPayloadJSON: `{"delta":"hi"}`,
	}); err != nil {
		t.Fatal(err)
	}
	aud, err := st.Audit(ctx, "sess-env-full", domain.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(aud) != 1 {
		t.Fatalf("audit items = %d, want 1", len(aud))
	}
	wantAud := `{"audit_mode":"full","b_leg_id":"b1","backend_id":"bk","event":{"delta":"hi"},"kind":"text_delta","raw_payload_denied":false,"redaction_profile":"","trace_id":"tr1","usage":false}`
	if aud[0].Result != wantAud {
		t.Fatalf("audit result:\n got %s\nwant %s", aud[0].Result, wantAud)
	}
}

// The audit envelope must be byte-identical to marshaling the equivalent map
// with encoding/json (sorted keys).
func TestRecorder_auditBytesMatchStdlibMapMarshal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pol := domain.PolicyMetadata{
		TranscriptEnabled: true, AuditMode: "optional", RedactionProfile: "standard",
	}
	rec, st := newEnvelopeRecorder(t, "sess-env-oracle", pol)
	if err := rec.RecordPostHookStreamEvent(ctx, app.StreamEventRecordInput{
		Now: time.Unix(2, 0), SessionID: "sess-env-oracle", TurnID: "t1",
		TraceID: " tr1 ", BLegID: "b1", BackendID: "bk", Policy: pol,
		EventKind:               "text_delta ",
		EventPayloadJSON:        `{"delta":"hi"}`,
		ProviderCorrelationJSON: `{"x":1}`,
	}); err != nil {
		t.Fatal(err)
	}
	aud, err := st.Audit(ctx, "sess-env-oracle", domain.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(aud) != 1 {
		t.Fatalf("audit items = %d, want 1", len(aud))
	}
	want, err := stdjson.Marshal(map[string]any{
		"audit_mode":           "optional",
		"b_leg_id":             "b1",
		"backend_id":           "bk",
		"event_digest":         `{"byte_len":14,"field_keys":["delta"]}`,
		"kind":                 "text_delta",
		"provider_correlation": stdjson.RawMessage(`{"x":1}`),
		"raw_payload_denied":   true,
		"redaction_profile":    "standard",
		"trace_id":             "tr1",
		"usage":                false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if aud[0].Result != string(want) {
		t.Fatalf("audit result:\n got %s\nwant %s", aud[0].Result, want)
	}
}
