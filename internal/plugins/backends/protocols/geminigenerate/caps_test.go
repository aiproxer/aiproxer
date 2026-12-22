package geminigenerate

import (
	"reflect"
	"testing"

	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func TestModelCapabilities(t *testing.T) {
	t.Parallel()
	without := func(drop ...aipapi.Capability) aipapi.BackendCaps {
		out := aipapi.NewBackendCaps()
	outer:
		for c := range defaultBackendCaps() {
			for _, d := range drop {
				if c == d {
					continue outer
				}
			}
			out[c] = struct{}{}
		}
		return out
	}
	// Pre-thinking model families do not claim reasoning replay (thought
	// signatures are a Gemini 2.5+ / flash-thinking surface); 1.0-pro text
	// models additionally lack vision/documents.
	expected10ProCaps := without(aipapi.CapabilityVision, aipapi.CapabilityDocuments, aipapi.CapabilityReasoningReplay)
	expectedNoReplayCaps := without(aipapi.CapabilityReasoningReplay)

	tests := []struct {
		name     string
		model    string
		expected aipapi.BackendCaps
	}{
		{
			name:     "empty string",
			model:    "",
			expected: defaultBackendCaps(),
		},
		{
			name:     "whitespace only",
			model:    "   ",
			expected: defaultBackendCaps(),
		},
		{
			name:     "gemini-2.5-flash",
			model:    "gemini-2.5-flash",
			expected: defaultBackendCaps(),
		},
		{
			name:     "gemini-2.0-flash-thinking-exp",
			model:    "gemini-2.0-flash-thinking-exp-01",
			expected: defaultBackendCaps(),
		},
		{
			name:     "gemini-1.5-pro (no replay)",
			model:    "gemini-1.5-pro",
			expected: expectedNoReplayCaps,
		},
		{
			name:     "gemini-1.5-flash (no replay)",
			model:    "gemini-1.5-flash",
			expected: expectedNoReplayCaps,
		},
		{
			name:     "gemini-2.0-flash (no replay)",
			model:    "gemini-2.0-flash",
			expected: expectedNoReplayCaps,
		},
		{
			name:     "gemini-2.0-flash-lite (no replay)",
			model:    "gemini-2.0-flash-lite",
			expected: expectedNoReplayCaps,
		},
		{
			name:     "gemini-1.0-pro (no vision/documents)",
			model:    "gemini-1.0-pro",
			expected: expected10ProCaps,
		},
		{
			name:     "gemini-1.0-pro-vision (no replay)",
			model:    "gemini-1.0-pro-vision",
			expected: expectedNoReplayCaps,
		},
		{
			name:     "uppercase gemini-1.0-pro",
			model:    "GEMINI-1.0-PRO",
			expected: expected10ProCaps,
		},
		{
			name:     "prefixed gemini-2.0-flash (no replay)",
			model:    "publishers/google/models/gemini-2.0-flash",
			expected: expectedNoReplayCaps,
		},
		{
			name:     "prefixed gemini-2.5-flash",
			model:    "publishers/google/models/gemini-2.5-flash",
			expected: defaultBackendCaps(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := ModelCapabilities(tt.model)
			if !reflect.DeepEqual(got, tt.expected) {
				t.Errorf("ModelCapabilities() = %v, want %v", got, tt.expected)
			}
		})
	}
}
