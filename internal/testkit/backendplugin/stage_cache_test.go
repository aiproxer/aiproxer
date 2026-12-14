package backendplugin

import (
	"os"
	"path/filepath"
	"testing"
)

// TestStageConnectorBinary_PlainBuildCachedLdflagsVariantNotRetained guards
// the split between plain and ldflags-variant staging: the plain build is
// kept in the process-wide cache for reuse, while a variant build (which
// may bake a per-test value such as an ephemeral endpoint into the binary)
// is built directly for its staging call and not retained. The cache map is
// inspected directly because the retained bytes themselves are the leak
// being prevented; no external behaviour distinguishes a variant cache hit
// from a rebuild. Not parallel: it snapshots and restores the process-global
// plain entry it exercises.
func TestStageConnectorBinary_PlainBuildCachedLdflagsVariantNotRetained(t *testing.T) {
	const (
		connectorDir = "."
		cmdPkg       = "./internal/testkit/backendplugin/cmd/aip-backendplugin-fake"
		binName      = "aip-backendplugin-stage-cache-test"
	)
	variantLdflags := "-w -s"

	buildDir := filepath.Join(findRepoRoot(t), connectorDir)
	plainKey := filepath.Join(buildDir, cmdPkg)

	// Snapshot and clear any plain entry left by earlier tests in this binary
	// so the assertions below observe only this test's staging calls.
	connectorCacheMu.Lock()
	priorEntry, priorOK := connectorCache[plainKey]
	delete(connectorCache, plainKey)
	connectorCacheMu.Unlock()
	t.Cleanup(func() {
		connectorCacheMu.Lock()
		defer connectorCacheMu.Unlock()
		if priorOK {
			connectorCache[plainKey] = priorEntry
		} else {
			delete(connectorCache, plainKey)
		}
	})

	plainRoot := t.TempDir()
	rel, digest := StageConnectorBinary(t, plainRoot, connectorDir, cmdPkg, binName)
	if digest == "" {
		t.Fatal("plain staging returned an empty digest")
	}
	if _, err := os.Stat(filepath.Join(plainRoot, filepath.FromSlash(rel))); err != nil {
		t.Fatalf("plain staged binary missing: %v", err)
	}
	connectorCacheMu.Lock()
	plainEntry, plainCached := connectorCache[plainKey]
	cacheSizeAfterPlain := len(connectorCache)
	connectorCacheMu.Unlock()
	if !plainCached {
		t.Fatal("plain build was not retained in the process-wide connector cache")
	}
	plainDigest := plainEntry.digest

	variantRoot := t.TempDir()
	rel, digest = stageConnectorBinaryWithLdflags(t, variantRoot, connectorDir, cmdPkg, binName, variantLdflags)
	if digest == "" {
		t.Fatal("ldflags-variant staging returned an empty digest")
	}
	if _, err := os.Stat(filepath.Join(variantRoot, filepath.FromSlash(rel))); err != nil {
		t.Fatalf("ldflags-variant staged binary missing: %v", err)
	}
	connectorCacheMu.Lock()
	variantPlainEntry, variantPlainCached := connectorCache[plainKey]
	cacheSizeAfterVariant := len(connectorCache)
	connectorCacheMu.Unlock()
	if cacheSizeAfterVariant != cacheSizeAfterPlain {
		t.Fatal("ldflags-variant build was retained in the process-wide connector cache")
	}
	if !variantPlainCached || variantPlainEntry.digest != plainDigest {
		t.Fatal("ldflags-variant staging overwrote the retained plain cache entry")
	}
}
