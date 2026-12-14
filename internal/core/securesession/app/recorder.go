package app

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

const (
	auditActionClientTurnMeta      = "client_turn_transcript_meta"
	auditActionPostHookStream      = "stream_post_hook"
	transcriptEventClientInput     = "client.input"
	transcriptEventCanonicalStream = "canonical.stream"
	transcriptPayloadSchemaVersion = 1
)

// StreamRecordingMode selects the granularity of secure-session stream
// evidence rows written by [Recorder.RecordPostHookStreamEvent].
type StreamRecordingMode string

const (
	// StreamRecordingBoundary records rows only at non-delta boundaries
	// (turn/tool/error/finish and usage events), carrying the accumulated
	// content snapshot on each row. Coalesced content deltas create no
	// store operations.
	StreamRecordingBoundary StreamRecordingMode = "boundary"
	// StreamRecordingPerDelta records one transcript+audit row pair per
	// canonical stream event, including every content delta.
	StreamRecordingPerDelta StreamRecordingMode = "per_delta"
)

// IsCoalescedDeltaKind reports whether kind is a progressive content delta
// whose bytes the runtime accumulator coalesces into boundary snapshots:
// text, reasoning, and tool-argument deltas. Every other kind (lifecycle,
// tool boundaries, usage, errors, complete parts and items) is recorded
// individually in both modes.
func IsCoalescedDeltaKind(kind string) bool {
	switch strings.TrimSpace(kind) {
	case "text_delta", "reasoning_delta", "tool_call_args_delta":
		return true
	}
	return false
}

// Recorder persists secure-session transcript, usage, activity, and audit via [Store].
type Recorder struct {
	store Store
	mode  StreamRecordingMode
}

// RecorderOption configures a [Recorder].
type RecorderOption func(*Recorder) error

// WithStreamRecordingMode selects the stream-evidence granularity. The zero
// value (no option) is [StreamRecordingPerDelta], preserving the historical
// recorder behavior for direct callers; process composition passes the
// effective configuration mode explicitly.
func WithStreamRecordingMode(mode StreamRecordingMode) RecorderOption {
	return func(r *Recorder) error {
		switch mode {
		case StreamRecordingBoundary, StreamRecordingPerDelta:
			r.mode = mode
			return nil
		default:
			return fmt.Errorf("securesession/recorder: unknown stream recording mode %q", mode)
		}
	}
}

// StreamRecordingMode returns the recorder's configured mode (per-delta when
// no option selected one).
func (r *Recorder) StreamRecordingMode() StreamRecordingMode {
	if r == nil || r.mode == "" {
		return StreamRecordingPerDelta
	}
	return r.mode
}

// RequiresPerDeltaStreamEvents reports whether the recorder needs one
// RecordPostHookStreamEvent call per coalesced content delta. It is the
// capability consumed by the runtime fast rail: boundary mode coalesces
// deltas into boundary snapshots, so it does not require per-delta events,
// while the zero-value recorder (per-delta) does. A nil receiver reports
// true, conservatively requiring per-delta events.
func (r *Recorder) RequiresPerDeltaStreamEvents() bool {
	if r == nil {
		return true
	}
	return r.mode != StreamRecordingBoundary
}

// NewRecorder constructs a [Recorder]. store must be non-nil.
func NewRecorder(store Store, opts ...RecorderOption) (*Recorder, error) {
	if store == nil {
		return nil, fmt.Errorf("securesession/recorder: nil store")
	}
	r := &Recorder{store: store, mode: StreamRecordingPerDelta}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(r); err != nil {
			return nil, err
		}
	}
	return r, nil
}

var _ GateRecording = (*Recorder)(nil)

// RecordClientTurnAfterGate appends accepted client input immediately after secure-session gate success.
func (r *Recorder) RecordClientTurnAfterGate(ctx context.Context, in ClientTurnRecordInput) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil || r.store == nil {
		return nil
	}
	if strings.TrimSpace(string(in.SessionID)) == "" || strings.TrimSpace(string(in.TurnID)) == "" {
		return nil
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	pol := in.Policy

	if !pol.TranscriptEnabled {
		return r.recordTranscriptDisabledMeta(ctx, in, now, pol)
	}

	for _, ln := range in.Lines {
		fields := map[string]any{
			"aip_transcript_v":   transcriptPayloadSchemaVersion,
			"trace_id":           strings.TrimSpace(in.TraceID),
			"role":               strings.TrimSpace(ln.Role),
			"ordinal":            ln.Ordinal,
			"parts":              ln.Parts,
			"transcript_enabled": true,
			"redaction_profile":  strings.TrimSpace(pol.RedactionProfile),
		}
		if in.NativeSessionGroup != "" {
			fields["native_session_group"] = in.NativeSessionGroup
		}
		payload, err := jsoncodec.Marshal(fields)
		if err != nil {
			return err
		}
		item := domain.TranscriptItem{
			SessionID:  in.SessionID,
			TurnID:     in.TurnID,
			EventKind:  transcriptEventClientInput,
			PayloadRef: string(payload),
			CreatedAt:  now,
		}
		if err := r.store.AppendTranscript(ctx, item); err != nil {
			return err
		}
	}
	return nil
}

func (r *Recorder) recordTranscriptDisabledMeta(ctx context.Context, in ClientTurnRecordInput, now time.Time, pol domain.PolicyMetadata) error {
	lines := make([]map[string]any, 0, len(in.Lines))
	for _, ln := range in.Lines {
		lines = append(lines, map[string]any{
			"role":    strings.TrimSpace(ln.Role),
			"ordinal": ln.Ordinal,
			"parts":   ln.Parts,
		})
	}
	res, err := jsoncodec.Marshal(map[string]any{
		"transcript_enabled": false,
		"redaction_profile":  strings.TrimSpace(pol.RedactionProfile),
		"audit_mode":         strings.TrimSpace(pol.AuditMode),
		"lines":              lines,
		"trace_id":           strings.TrimSpace(in.TraceID),
	})
	if err != nil {
		return err
	}
	if err := r.store.AppendAudit(ctx, domain.AuditItem{
		SessionID: in.SessionID,
		TurnID:    in.TurnID,
		Action:    auditActionClientTurnMeta,
		Result:    string(res),
		CreatedAt: now,
	}); err != nil {
		return err
	}
	return nil
}

// RecordPostHookStreamEvent records one post-hook canonical client-facing stream slice.
// In boundary mode, coalesced content deltas return before any context walk,
// store operation, envelope rendering, or digest: their bytes reach the
// evidence rows through the accumulated snapshot on the next boundary event.
func (r *Recorder) RecordPostHookStreamEvent(ctx context.Context, in StreamEventRecordInput) error {
	if r != nil && r.mode == StreamRecordingBoundary && !in.IsUsageEvent && IsCoalescedDeltaKind(in.EventKind) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil || r.store == nil {
		return nil
	}
	if strings.TrimSpace(string(in.SessionID)) == "" || strings.TrimSpace(string(in.TurnID)) == "" {
		return nil
	}
	if strings.TrimSpace(in.EventKind) == "" && !in.IsUsageEvent {
		return nil
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	pol := in.Policy

	if k := strings.TrimSpace(in.EventKind); k != "" {
		if err := r.store.TouchActivity(ctx, in.SessionID, now, domain.ActivityRemoteEvent); err != nil {
			return err
		}
	}

	var retentionErr error
	if in.IsUsageEvent {
		delta := domain.UsageDelta{
			SessionID:                in.SessionID,
			TurnID:                   in.TurnID,
			BLegID:                   strings.TrimSpace(in.BLegID),
			InputTokens:              in.InputTokens,
			OutputTokens:             in.OutputTokens,
			CacheReadTokens:          in.CacheReadTokens,
			CacheWriteTokens:         in.CacheWriteTokens,
			NonCachedInputTokens:     in.NonCachedInputTokens,
			ReasoningTokens:          in.ReasoningTokens,
			NonReasoningOutputTokens: in.NonReasoningOutputTokens,
			TotalTokens:              in.TotalTokens,
			CostNanoUnits:            in.CostNanoUnits,
			CostMinorUnits:           in.CostMinorUnits,
			Currency:                 strings.TrimSpace(in.Currency),
			CostSource:               strings.TrimSpace(in.CostSource),
			RawUsageJSON:             strings.TrimSpace(in.RawUsageJSON),
			BillingUnavailable:       in.BillingUnavailable,
			RequestStartedAt:         in.RequestStartedAt,
			FirstRemoteEventAt:       in.FirstRemoteEventAt,
			FirstMeaningfulTokenAt:   in.FirstMeaningfulTokenAt,
			RemoteCompletedAt:        in.RemoteCompletedAt,
			ProxyCompletedAt:         in.ProxyCompletedAt,
			TTFTMillis:               in.TTFTMillis,
			RemoteDurationMillis:     in.RemoteDurationMillis,
			CompletionDurationMillis: in.CompletionDurationMillis,
			CompletionTPSMilli:       in.CompletionTPSMilli,
		}
		if err := r.store.AddUsage(ctx, delta); err != nil {
			if !errors.Is(err, domain.ErrEvidenceRetentionLimit) {
				return err
			}
			retentionErr = err
		}
	}

	if pol.TranscriptEnabled && strings.TrimSpace(in.EventKind) != "" {
		env := newJSONEnvelope()
		r.writeAccumulatedFields(env, in)
		env.fieldInt("aip_transcript_v", transcriptPayloadSchemaVersion)
		env.fieldString("b_leg_id", strings.TrimSpace(in.BLegID))
		env.fieldString("backend_id", strings.TrimSpace(in.BackendID))
		if strings.TrimSpace(in.EventPayloadJSON) != "" {
			if err := env.fieldRaw("event", []byte(in.EventPayloadJSON)); err != nil {
				return err
			}
		}
		env.fieldString("kind", strings.TrimSpace(in.EventKind))
		if strings.TrimSpace(in.ProviderCorrelationJSON) != "" {
			if err := env.fieldRaw("provider_correlation", []byte(in.ProviderCorrelationJSON)); err != nil {
				return err
			}
		}
		env.fieldString("redaction_profile", strings.TrimSpace(pol.RedactionProfile))
		env.fieldString("trace_id", strings.TrimSpace(in.TraceID))
		env.fieldBool("transcript_enabled", true)
		b := env.done()
		if err := r.store.AppendTranscript(ctx, domain.TranscriptItem{
			SessionID:  in.SessionID,
			TurnID:     in.TurnID,
			EventKind:  transcriptEventCanonicalStream,
			PayloadRef: b,
			CreatedAt:  now,
		}); err != nil {
			if !errors.Is(err, domain.ErrEvidenceRetentionLimit) {
				return err
			}
			retentionErr = err
		}
	}

	// Operator-visible audit row for stream slice (redacted envelope).
	if err := r.appendStreamAudit(ctx, in, now, pol); err != nil {
		return err
	}
	return retentionErr
}

func (r *Recorder) appendStreamAudit(ctx context.Context, in StreamEventRecordInput, now time.Time, pol domain.PolicyMetadata) error {
	rawAllowed := RawAuditAllowed(pol)
	env := newJSONEnvelope()
	if rawAllowed {
		// Accumulated content is raw payload: it rides the audit row only
		// under the same full-audit gate as the event payload itself.
		r.writeAccumulatedFields(env, in)
	}
	env.fieldString("audit_mode", strings.TrimSpace(pol.AuditMode))
	env.fieldString("b_leg_id", strings.TrimSpace(in.BLegID))
	env.fieldString("backend_id", strings.TrimSpace(in.BackendID))
	if rawAllowed && strings.TrimSpace(in.EventPayloadJSON) != "" {
		if err := env.fieldRaw("event", []byte(in.EventPayloadJSON)); err != nil {
			return err
		}
	} else if strings.TrimSpace(in.EventPayloadJSON) != "" {
		env.fieldString("event_digest", DigestJSONFields(in.EventPayloadJSON, pol))
	}
	env.fieldString("kind", strings.TrimSpace(in.EventKind))
	if pc := strings.TrimSpace(in.ProviderCorrelationJSON); pc != "" {
		rc := RedactCorrelationJSON(pc, pol)
		if jsoncodec.Valid([]byte(rc)) {
			if err := env.fieldRaw("provider_correlation", []byte(rc)); err != nil {
				return err
			}
		} else {
			env.fieldString("provider_correlation", rc)
		}
	}
	env.fieldBool("raw_payload_denied", !rawAllowed)
	env.fieldString("redaction_profile", strings.TrimSpace(pol.RedactionProfile))
	env.fieldString("trace_id", strings.TrimSpace(in.TraceID))
	env.fieldBool("usage", in.IsUsageEvent)
	b := env.done()
	return r.store.AppendAudit(ctx, domain.AuditItem{
		SessionID: in.SessionID,
		TurnID:    in.TurnID,
		Action:    auditActionPostHookStream,
		Result:    b,
		CreatedAt: now,
	})
}

// writeAccumulatedFields writes the boundary-mode accumulated-content
// snapshot fields (in sorted key order, ahead of aip_transcript_v /
// audit_mode) when any snapshot string is present. Per-delta mode and empty
// snapshots write nothing, keeping existing rows byte-identical.
func (r *Recorder) writeAccumulatedFields(env *jsonEnvelope, in StreamEventRecordInput) {
	if r == nil || r.mode != StreamRecordingBoundary {
		return
	}
	if in.AccumulatedReasoning != "" {
		env.fieldString("accumulated_reasoning", in.AccumulatedReasoning)
	}
	if in.AccumulatedText != "" {
		env.fieldString("accumulated_text", in.AccumulatedText)
	}
	if in.AccumulatedToolArgs != "" {
		env.fieldString("accumulated_tool_args", in.AccumulatedToolArgs)
	}
}

// jsonEnvelope builds a flat JSON object whose keys are written in the
// caller-given (sorted) order. The result is byte-identical to
// encoding/json marshaling the equivalent map: sorted keys, standard string
// encoding, and RawMessage compaction for embedded payloads.
type jsonEnvelope struct {
	buf []byte
}

func newJSONEnvelope() *jsonEnvelope {
	buf := make([]byte, 1, 512)
	buf[0] = '{'
	return &jsonEnvelope{buf: buf}
}

func (e *jsonEnvelope) fieldKey(key string) {
	if len(e.buf) > 1 {
		e.buf = append(e.buf, ',')
	}
	e.buf = append(e.buf, '"')
	e.buf = append(e.buf, key...)
	e.buf = append(e.buf, `":`...)
}

func (e *jsonEnvelope) fieldString(key, val string) {
	e.fieldKey(key)
	e.buf = jsoncodec.AppendJSONString(e.buf, val)
}

func (e *jsonEnvelope) fieldBool(key string, val bool) {
	e.fieldKey(key)
	if val {
		e.buf = append(e.buf, "true"...)
	} else {
		e.buf = append(e.buf, "false"...)
	}
}

func (e *jsonEnvelope) fieldInt(key string, val int64) {
	e.fieldKey(key)
	e.buf = strconv.AppendInt(e.buf, val, 10)
}

func (e *jsonEnvelope) fieldRaw(key string, raw []byte) error {
	if raw == nil {
		e.fieldKey(key)
		e.buf = append(e.buf, "null"...)
		return nil
	}
	if !stdjson.Valid(raw) {
		enc, err := stdjson.Marshal(stdjson.RawMessage(raw))
		if err != nil {
			return err
		}
		e.fieldKey(key)
		e.buf = append(e.buf, enc...)
		return nil
	}
	e.fieldKey(key)
	e.buf = appendCompactEscapedRaw(e.buf, raw)
	return nil
}

func appendCompactEscapedRaw(dst, raw []byte) []byte {
	const hex = "0123456789abcdef"
	inString := false
	for i := 0; i < len(raw); {
		if inString {
			start := i
			for i < len(raw) {
				c := raw[i]
				if c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
					break
				}
				if c == 0xe2 && i+2 < len(raw) && raw[i+1] == 0x80 && (raw[i+2] == 0xa8 || raw[i+2] == 0xa9) {
					break
				}
				i++
			}
			dst = append(dst, raw[start:i]...)
			if i >= len(raw) {
				break
			}
			c := raw[i]
			switch c {
			case '\\':
				dst = append(dst, c)
				i++
				if i < len(raw) {
					dst = append(dst, raw[i])
					i++
				}
			case '"':
				dst = append(dst, c)
				i++
				inString = false
			case 0xe2:
				dst = append(dst, `\u202`...)
				dst = append(dst, hex[raw[i+2]&0x0f])
				i += 3
			default:
				dst = append(dst, `\u00`...)
				dst = append(dst, hex[(c>>4)&0x0f], hex[c&0x0f])
				i++
			}
			continue
		}
		start := i
		for i < len(raw) && raw[i] != '"' && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r' {
			i++
		}
		dst = append(dst, raw[start:i]...)
		if i >= len(raw) {
			break
		}
		if raw[i] == '"' {
			dst = append(dst, '"')
			i++
			inString = true
		} else {
			i++
		}
	}
	return dst
}

func (e *jsonEnvelope) done() string {
	e.buf = append(e.buf, '}')
	return string(e.buf)
}
