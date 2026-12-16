//go:build race

package testkit

import "testing"

// SkipIfRace skips tests whose assertions are meaningless or incompatible
// under race instrumentation (exact allocation budgets, synctest clock
// steps). Those tests still run in non-race lanes.
func SkipIfRace(t *testing.T) {
	t.Helper()
	t.Skip("skipped under -race: assertion is race-incompatible (see test)")
}
