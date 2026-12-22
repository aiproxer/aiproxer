package aipapi_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestValidateEventEnvelope_deltaWithinLimit(t *testing.T) {
	t.Parallel()
	ev := &aipapi.Event{Kind: aipapi.EventTextDelta, Delta: "ok"}
	if err := aipapi.ValidateEventEnvelope(ev); err != nil {
		t.Fatal(err)
	}
}

func TestValidateEventEnvelope_deltaTooLarge(t *testing.T) {
	t.Parallel()
	ev := &aipapi.Event{
		Kind:  aipapi.EventTextDelta,
		Delta: strings.Repeat("x", aipapi.MaxEventDeltaBytes+1),
	}
	if err := aipapi.ValidateEventEnvelope(ev); err == nil {
		t.Fatal("expected error")
	}
}

func TestValidateEventEnvelope_assistantImageRequiresRef(t *testing.T) {
	t.Parallel()
	ev := &aipapi.Event{Kind: aipapi.EventAssistantImageRef, AssistantRef: " "}
	if err := aipapi.ValidateEventEnvelope(ev); err == nil {
		t.Fatal("expected error")
	}
}

func TestValidateEventEnvelope_errorMessageTooLarge(t *testing.T) {
	t.Parallel()
	ev := &aipapi.Event{
		Kind:         aipapi.EventError,
		ErrorCode:    "x",
		ErrorMessage: strings.Repeat("e", aipapi.MaxEventDiagMessageBytes+1),
	}
	if err := aipapi.ValidateEventEnvelope(ev); err == nil {
		t.Fatal("expected error")
	}
}

func TestValidateEventEnvelopeUsagePresence_AbsentNonZeroCounterRejected(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		ev        aipapi.Event
		wantField string
	}{
		{
			name: "anthropic partial frame carries total without total presence",
			ev: aipapi.Event{
				Kind:          aipapi.EventUsageDelta,
				InputTokens:   11,
				TotalTokens:   11,
				UsagePresence: aipapi.UsagePresence{InputTokens: true},
			},
			wantField: "TotalTokens",
		},
		{
			name: "absent input counter is non-zero",
			ev: aipapi.Event{
				Kind:          aipapi.EventUsageDelta,
				InputTokens:   3,
				OutputTokens:  5,
				UsagePresence: aipapi.UsagePresence{OutputTokens: true},
			},
			wantField: "InputTokens",
		},
		{
			name: "absent output counter is non-zero",
			ev: aipapi.Event{
				Kind:          aipapi.EventUsageDelta,
				InputTokens:   5,
				OutputTokens:  2,
				UsagePresence: aipapi.UsagePresence{InputTokens: true},
			},
			wantField: "OutputTokens",
		},
		{
			name: "absent cache read counter is non-zero",
			ev: aipapi.Event{
				Kind:            aipapi.EventUsageDelta,
				InputTokens:     5,
				CacheReadTokens: 2,
				UsagePresence:   aipapi.UsagePresence{InputTokens: true},
			},
			wantField: "CacheReadTokens",
		},
		{
			name: "absent cache write counter is non-zero",
			ev: aipapi.Event{
				Kind:             aipapi.EventUsageDelta,
				InputTokens:      5,
				CacheWriteTokens: 2,
				UsagePresence:    aipapi.UsagePresence{InputTokens: true},
			},
			wantField: "CacheWriteTokens",
		},
		{
			name: "absent reasoning counter is non-zero",
			ev: aipapi.Event{
				Kind:            aipapi.EventUsageDelta,
				OutputTokens:    5,
				ReasoningTokens: 2,
				UsagePresence:   aipapi.UsagePresence{OutputTokens: true},
			},
			wantField: "ReasoningTokens",
		},
		{
			name: "negative counter with presence",
			ev: aipapi.Event{
				Kind:          aipapi.EventUsageDelta,
				InputTokens:   -1,
				UsagePresence: aipapi.UsagePresence{InputTokens: true},
			},
			wantField: "InputTokens",
		},
		{
			name: "negative total counter without presence",
			ev: aipapi.Event{
				Kind:          aipapi.EventUsageDelta,
				InputTokens:   5,
				TotalTokens:   -1,
				UsagePresence: aipapi.UsagePresence{InputTokens: true},
			},
			wantField: "TotalTokens",
		},
		{
			name: "negative counter with legacy all-absent presence",
			ev: aipapi.Event{
				Kind:        aipapi.EventUsageDelta,
				InputTokens: -3,
			},
			wantField: "InputTokens",
		},
		{
			name: "scoped absent total counter is non-zero",
			ev: aipapi.Event{
				Kind: aipapi.EventUsageDelta,
				UsageScopes: []aipapi.ScopedUsageDelta{{
					InputTokens:   8,
					TotalTokens:   8,
					UsagePresence: aipapi.UsagePresence{InputTokens: true},
				}},
			},
			wantField: "UsageScopes[0].TotalTokens",
		},
		{
			name: "scoped negative counter",
			ev: aipapi.Event{
				Kind: aipapi.EventUsageDelta,
				UsageScopes: []aipapi.ScopedUsageDelta{{
					InputTokens:   -1,
					UsagePresence: aipapi.UsagePresence{InputTokens: true},
				}},
			},
			wantField: "UsageScopes[0].InputTokens",
		},
		{
			name: "second scoped absent output counter is non-zero",
			ev: aipapi.Event{
				Kind: aipapi.EventUsageDelta,
				UsageScopes: []aipapi.ScopedUsageDelta{
					{InputTokens: 8, UsagePresence: aipapi.UsagePresence{InputTokens: true}},
					{InputTokens: 8, OutputTokens: 4, UsagePresence: aipapi.UsagePresence{InputTokens: true}},
				},
			},
			wantField: "UsageScopes[1].OutputTokens",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := aipapi.ValidateEventEnvelope(&tc.ev)
			if err == nil {
				t.Fatalf("expected ValidationError for field %q", tc.wantField)
			}
			var v *aipapi.ValidationError
			if !errors.As(err, &v) {
				t.Fatalf("error type = %T, want *aipapi.ValidationError", err)
			}
			if v.Field != tc.wantField {
				t.Fatalf("Field = %q, want %q (message %q)", v.Field, tc.wantField, v.Message)
			}
		})
	}
}

func TestValidateEventEnvelopeUsagePresence_ConsistentCountersAccepted(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		ev   aipapi.Event
	}{
		{
			name: "split frame with absent zero total",
			ev: aipapi.Event{
				Kind:          aipapi.EventUsageDelta,
				InputTokens:   11,
				OutputTokens:  7,
				UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true},
			},
		},
		{
			name: "explicit zero counters with presence",
			ev: aipapi.Event{
				Kind:            aipapi.EventUsageDelta,
				InputTokens:     11,
				CacheReadTokens: 0,
				TotalTokens:     0,
				UsagePresence:   aipapi.UsagePresence{InputTokens: true, OutputTokens: true, CacheReadTokens: true, TotalTokens: true},
			},
		},
		{
			name: "legacy all-absent presence with non-zero counters",
			ev: aipapi.Event{
				Kind:             aipapi.EventUsageDelta,
				InputTokens:      7,
				OutputTokens:     3,
				CacheReadTokens:  1,
				CacheWriteTokens: 2,
				ReasoningTokens:  4,
				TotalTokens:      10,
			},
		},
		{
			name: "bare usage delta without counters",
			ev:   aipapi.Event{Kind: aipapi.EventUsageDelta},
		},
		{
			name: "scoped split frame with absent zero total",
			ev: aipapi.Event{
				Kind: aipapi.EventUsageDelta,
				UsageScopes: []aipapi.ScopedUsageDelta{{
					InputTokens:   8,
					OutputTokens:  4,
					UsagePresence: aipapi.UsagePresence{InputTokens: true, OutputTokens: true},
				}},
			},
		},
		{
			name: "scoped legacy all-absent presence with non-zero counters",
			ev: aipapi.Event{
				Kind: aipapi.EventUsageDelta,
				UsageScopes: []aipapi.ScopedUsageDelta{{
					InputTokens:  8,
					OutputTokens: 4,
					TotalTokens:  12,
				}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if err := aipapi.ValidateEventEnvelope(&tc.ev); err != nil {
				t.Fatalf("consistent usage rejected: %v", err)
			}
		})
	}
}

func TestValidateEventEnvelope_nilEventIsValidationError(t *testing.T) {
	t.Parallel()
	err := aipapi.ValidateEventEnvelope(nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if _, ok := errors.AsType[*aipapi.ValidationError](err); !ok {
		t.Fatalf("expected ValidationError, got %T", err)
	}
	if !errors.Is(err, aipapi.ErrInvalidCall) {
		t.Fatal("expected error to unwrap to ErrInvalidCall")
	}
}
