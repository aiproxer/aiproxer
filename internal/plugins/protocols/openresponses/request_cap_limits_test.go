package openresponses

import "testing"

func TestLimitsForRequestCap(t *testing.T) {
	t.Parallel()

	defaults := DefaultLimits()

	tests := []struct {
		name        string
		capBytes    int64
		wantRequest int
	}{
		{"unset keeps the documented default", 0, defaults.MaxRequestSizeBytes},
		{"negative keeps the documented default", -1, defaults.MaxRequestSizeBytes},
		{"configured cap becomes the protocol request limit", 16 << 20, 16 << 20},
		{"larger configured cap is preserved", 128 << 20, 128 << 20},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := LimitsForRequestCap(tc.capBytes)
			if got.MaxRequestSizeBytes != tc.wantRequest {
				t.Fatalf("MaxRequestSizeBytes = %d, want %d", got.MaxRequestSizeBytes, tc.wantRequest)
			}
			// Limits that are not the inbound request cap keep their defaults so a
			// body cap never widens resource, schema, or depth bounds by accident.
			if got.MaxResourceSizeBytes != defaults.MaxResourceSizeBytes ||
				got.MaxSchemaSizeBytes != defaults.MaxSchemaSizeBytes ||
				got.MaxItemDepth != defaults.MaxItemDepth {
				t.Fatalf("non-request limits changed: %+v", got)
			}
		})
	}
}

func TestLimitsForRequestCap_clampsToIntRange(t *testing.T) {
	t.Parallel()

	maxInt := int64(^uint(0) >> 1)
	got := LimitsForRequestCap(maxInt)
	if got.MaxRequestSizeBytes != int(maxInt) {
		t.Fatalf("MaxRequestSizeBytes = %d, want %d", got.MaxRequestSizeBytes, maxInt)
	}
}
