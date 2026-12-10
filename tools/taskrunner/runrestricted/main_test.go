package main

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/tools/taskrunner"
)

func TestSnapshotRequest_FixedMakeTestInvocation(t *testing.T) {
	t.Parallel()

	for _, restrict := range []bool{true, false} {
		t.Run(fmt.Sprint(restrict), func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			request := snapshotRequest(`C:\work`, restrict, &stdout, &stderr)

			wantArgv := []string{"make", "-k", "test", `TEST_FLAGS=-count=1 -mod=readonly`}
			if fmt.Sprint(request.Argv) != fmt.Sprint(wantArgv) {
				t.Fatalf("argv = %q, want %q", request.Argv, wantArgv)
			}
			if request.Dir != `C:\work` || request.Timeout != 40*time.Minute || request.Label != "windows-snapshot-make-test" {
				t.Fatalf("request = %#v", request)
			}
			if request.Output != taskrunner.Stream || request.StreamOut != &stdout || request.StreamErr != &stderr {
				t.Fatal("request does not stream child output to the caller's writers")
			}
			if request.RestrictAdmin != restrict {
				t.Fatalf("RestrictAdmin = %v, want %v", request.RestrictAdmin, restrict)
			}
			if request.ClearEnv || len(request.Env) != 0 {
				t.Fatal("request does not inherit the caller's environment unchanged")
			}
			if !request.KillGroupOnExit {
				t.Fatal("request does not kill surviving descendants when the leader exits")
			}
		})
	}
}

func TestResultExitCode_Mapping(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		kind taskrunner.Kind
		want int
	}{
		{"success", taskrunner.Success, 0},
		{"child failure", taskrunner.ChildFailure, 1},
		{"deadline exceeded", taskrunner.DeadlineExceeded, 2},
		{"start failure", taskrunner.StartFailure, 3},
		{"cleanup failure", taskrunner.CleanupFailure, 3},
		{"invalid request", taskrunner.InvalidRequest, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := resultExitCode(taskrunner.Result{Kind: tc.kind}); got != tc.want {
				t.Fatalf("resultExitCode(%s) = %d, want %d", tc.kind, got, tc.want)
			}
		})
	}
}
