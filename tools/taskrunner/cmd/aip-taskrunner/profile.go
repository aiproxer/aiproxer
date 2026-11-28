package main

import (
	"context"

	"github.com/aiproxer/aiproxer/tools/taskrunner"
)

var windowsFullReleasePhases = []string{
	"quality-checks",
	"test-unit",
	"parity-checks",
	"test-fuzz",
	"qa-tests",
	"lint",
	"vuln",
	"backend-plugin-module-checks",
	"backend-plugin-security-checks",
	"backend-plugin-cross-platform-qa",
	"backend-plugin-release-gates",
}

type profilePhaseRunner func(ctx context.Context, phase string) taskrunner.Result

func runProfilePhases(ctx context.Context, phases []string, run profilePhaseRunner, report func(taskrunner.Result)) int {
	for _, phase := range phases {
		result := run(ctx, phase)
		if report != nil {
			report(result)
		}
		if result.Kind != taskrunner.Success {
			return resultExitCode(result)
		}
	}
	return 0
}
