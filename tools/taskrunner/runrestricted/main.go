// Command runrestricted is the fixed-purpose launcher for the public
// snapshot's Windows unit-test step: it runs `make -k test` in its own working
// directory with a 40m bound, streaming output. The child token is
// restricted only when this process is elevated; a process that is already
// non-admin launches the child directly instead of nesting a restricted
// token inside a non-admin token.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/aiproxer/aiproxer/tools/taskrunner"
)

const (
	snapshotTimeout = 40 * time.Minute
	snapshotLabel   = "windows-snapshot-make-test"
)

func main() {
	os.Exit(run())
}

func run() int {
	restrict, err := restrictAdmin()
	if err != nil {
		fmt.Fprintf(os.Stderr, "runrestricted: detect elevation: %v (restricting anyway)\n", err)
		restrict = true
	}
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "runrestricted: working directory: %v\n", err)
		return 3
	}
	result := taskrunner.Run(context.Background(), snapshotRequest(dir, restrict, os.Stdout, os.Stderr))
	if result.Kind != taskrunner.Success {
		fmt.Fprintf(os.Stderr, "runrestricted label=%q outcome=%s exit=%d duration=%s", result.Label, result.Kind, result.ExitCode, result.DurationClass)
		if result.Err != nil {
			fmt.Fprintf(os.Stderr, " error=%v", result.Err)
		}
		if result.Cleanup.Err != nil {
			fmt.Fprintf(os.Stderr, " cleanup_error=%v", result.Cleanup.Err)
		}
		fmt.Fprintln(os.Stderr)
	}
	return resultExitCode(result)
}

func snapshotRequest(dir string, restrictAdmin bool, stdout, stderr io.Writer) taskrunner.Request {
	return taskrunner.Request{
		Argv:            []string{"make", "-k", "test", `TEST_FLAGS=-count=1 -mod=readonly`},
		Dir:             dir,
		Timeout:         snapshotTimeout,
		Output:          taskrunner.Stream,
		StreamOut:       stdout,
		StreamErr:       stderr,
		Label:           snapshotLabel,
		RestrictAdmin:   restrictAdmin,
		KillGroupOnExit: true,
	}
}

func resultExitCode(result taskrunner.Result) int {
	switch {
	case result.Kind == taskrunner.InvalidRequest:
		return 4
	case result.Kind == taskrunner.DeadlineExceeded:
		return 2
	case result.Kind == taskrunner.ChildFailure && result.Cleanup.Err == nil:
		return 1
	case result.Kind == taskrunner.Success:
		return 0
	default:
		return 3
	}
}
