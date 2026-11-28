//go:build integration

package runtime

// This file is the integration-only bridge between the runtime package's
// private pre-acceptance gate and composed tests that live in another package.
// The gate itself (parallel_preacceptance_gate.go) is production code with a
// no-op default; this file only exports the installer for integration builds.
//
// A production build (no `integration` tag) does not compile this file, so no
// exported installer symbol exists there. `TestBFPA1InstallerAbsentFromProductionBuild`
// in internal/qa asserts that against the compiled package archives (`go tool nm`
// on a production and an integration build), so the guarantee cannot regress
// silently.

import (
	"context"
	"sync"
)

// PreAcceptanceGateForIntegration is one installed pre-acceptance gate. Parked
// reports that a winning arm reached its offer to the coordinator; Release lets
// it continue. Both are owned by the test that installed the gate.
type PreAcceptanceGateForIntegration struct {
	// Parked receives once when the winning arm parks at its offer. It is
	// buffered so the arm never blocks on a test that has not started waiting.
	Parked <-chan struct{}
	// Release unblocks the parked offer. Call it exactly once per parked arm.
	Release func()
}

// InstallPreAcceptanceGateForIntegration installs the runtime's test-only
// pre-acceptance gate on ctx. A request driven with the returned context parks
// its locally winning parallel arm at the offer to the coordinator, which is
// the exact production step a caller cancellation must land on.
// If non-nil, onUsageStored runs on the arm after it records provider cost
// during its live read. The callback must not block.
//
// The installer is available only to integration builds. Production builds
// contain no such symbol.
func InstallPreAcceptanceGateForIntegration(ctx context.Context, onUsageStored func(candidate string)) (context.Context, *PreAcceptanceGateForIntegration) {
	parked := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	gate := &PreAcceptanceGateForIntegration{
		Parked:  parked,
		Release: func() { once.Do(func() { close(release) }) },
	}
	return context.WithValue(ctx, parallelPreAcceptanceGateKey{}, &parallelPreAcceptanceGate{
		ready: parked, release: release, onUsageStored: onUsageStored,
	}), gate
}
