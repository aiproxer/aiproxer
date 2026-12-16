//go:build race

package prefixreuse

import "testing"

// skipIfRace skips synctest-based tests that fail deterministically under
// race instrumentation on runners (see testkit.SkipIfRace rationale).
func skipIfRace(t *testing.T) {
	t.Helper()
	t.Skip("skipped under -race: synctest incompatible (see test)")
}
