// Command fakecodex is a test fixture binary standing in for the Codex CLI
// catalog discovery probe. It is built with "go build" by the catalog and
// parity tests (producing a native .exe on Windows) and executed directly by
// production code as "fakecodex debug models"; no shell ever interprets it,
// and the served-catalog path arrives through the sidecar file named by
// Args[0] + ".served-path" rather than through any interpolated script.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	if len(os.Args) != 3 || os.Args[1] != "debug" || os.Args[2] != "models" {
		fmt.Fprintf(os.Stderr, "fakecodex: unexpected arguments %q\n", os.Args[1:])
		os.Exit(2)
	}
	raw, err := os.ReadFile(filepath.Clean(os.Args[0]) + ".served-path")
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakecodex: read served-path sidecar: %v\n", err)
		os.Exit(1)
	}
	served := strings.TrimSpace(string(raw))
	data, err := os.ReadFile(served)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakecodex: read served catalog: %v\n", err)
		os.Exit(1)
	}
	if _, err := os.Stdout.Write(data); err != nil {
		fmt.Fprintf(os.Stderr, "fakecodex: write catalog: %v\n", err)
		os.Exit(1)
	}
}
