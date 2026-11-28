//go:build integration

package conformance

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aiproxer/aiproxer/internal/refclient/refclienttest"
)

// ExpectedMigrationGoldenJSON lists the published migration wire fixtures.
var ExpectedMigrationGoldenJSON = []string{
	"anthropic_messages_nonstream.json",
	"openai_responses_http_nonstream.json",
	"openai_responses_http_streaming.json",
}

func TestMigrationGoldenFixtureInventory(t *testing.T) {
	t.Parallel()
	root := refclienttest.ModuleRoot(t)
	dir := filepath.Join(root, "testdata", "migration")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var jsonFiles []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if filepath.Ext(e.Name()) == ".json" {
			jsonFiles = append(jsonFiles, e.Name())
		}
	}
	if len(jsonFiles) != len(ExpectedMigrationGoldenJSON) {
		t.Fatalf("migration JSON count: got %d want %d; files=%v", len(jsonFiles), len(ExpectedMigrationGoldenJSON), jsonFiles)
	}
	for _, want := range ExpectedMigrationGoldenJSON {
		if !slices.Contains(jsonFiles, want) {
			t.Fatalf("missing expected migration golden %q (have %v)", want, jsonFiles)
		}
	}
}
