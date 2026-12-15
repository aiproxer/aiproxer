package configreload_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	"github.com/aiproxer/aiproxer/internal/core/configreload"
)

func ptrIntForPolicyTest(v int) *int { return &v }

// The decode queue lives in the process-owned limiter (built once at
// startup, borrowed by every generation), so queue-bound changes are
// restart-required exactly like server.max_concurrent_decodes (#3126).
func TestClassify_DecodeQueueLimitsAreRestartRequired(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		mutate func(active, candidate *config.Config)
		want   string
	}{
		{
			name: "waiters unset to explicit",
			mutate: func(_, candidate *config.Config) {
				candidate.Server.MaxDecodeWaiters = ptrIntForPolicyTest(500)
			},
			want: "server.max_decode_waiters",
		},
		{
			name: "waiters explicit zero (strict) differs from unset",
			mutate: func(active, candidate *config.Config) {
				active.Server.MaxDecodeWaiters = ptrIntForPolicyTest(10000)
				candidate.Server.MaxDecodeWaiters = ptrIntForPolicyTest(0)
			},
			want: "server.max_decode_waiters",
		},
		{
			name: "wait deadline",
			mutate: func(_, candidate *config.Config) {
				candidate.Server.MaxDecodeWait = "5s"
			},
			want: "server.max_decode_wait",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			active := baseConfig()
			candidate := baseConfig()
			tc.mutate(active, candidate)
			_, err := configreload.Classify(active, candidate)
			var restart *configreload.RestartRequiredError
			if !errors.As(err, &restart) {
				t.Fatalf("decode queue change must be restart_required, got %v", err)
			}
			if !slices.Contains(restart.RestartRequiredFields, tc.want) {
				t.Fatalf("restart fields = %v, want %s", restart.RestartRequiredFields, tc.want)
			}
		})
	}
}

func TestClassify_DecodeQueueLimitsUnchangedIsNoOp(t *testing.T) {
	t.Parallel()

	active := baseConfig()
	candidate := baseConfig()
	active.Server.MaxDecodeWaiters = ptrIntForPolicyTest(0)
	candidate.Server.MaxDecodeWaiters = ptrIntForPolicyTest(0)
	active.Server.MaxDecodeWait = "3s"
	candidate.Server.MaxDecodeWait = "3s"
	changes, err := configreload.Classify(active, candidate)
	if err != nil {
		t.Fatalf("unchanged decode queue rejected: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("unchanged decode queue classified as changes: %+v", changes)
	}
}
