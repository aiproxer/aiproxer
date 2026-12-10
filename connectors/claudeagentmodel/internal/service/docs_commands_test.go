package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var shellFence = regexp.MustCompile("(?s)```(?:sh|bash)\\r?\\n(.*?)```")

// shellBlocks extracts published shell blocks. A Windows checkout may store
// the Markdown with CRLF line endings; normalizing them keeps the fence
// recognition and the shell syntax check about the authored commands, not
// the checkout's line-ending conversion.
func shellBlocks(body string) []string {
	matches := shellFence.FindAllStringSubmatch(body, -1)
	blocks := make([]string, 0, len(matches))
	for _, match := range matches {
		blocks = append(blocks, strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(match[1]))
	}
	return blocks
}

func TestCertificationDocs_ShellBlocksTolerateCRLF(t *testing.T) {
	t.Parallel()
	body := "```sh\r\necho one \\\r\n  two\r\n```\r\n\r\n```bash\r\necho ok\r\n```\r\n"
	blocks := shellBlocks(body)
	if len(blocks) != 2 {
		t.Fatalf("shellBlocks(CRLF) found %d blocks, want 2: %q", len(blocks), blocks)
	}
	if want := "echo one \\\n  two\n"; blocks[0] != want {
		t.Fatalf("first CRLF block = %q, want %q", blocks[0], want)
	}
	if want := "echo ok\n"; blocks[1] != want {
		t.Fatalf("second CRLF block = %q, want %q", blocks[1], want)
	}
}

// TestCertificationDocs_CertificationCommandsForceFreshRun rejects a published
// certification, record or smoke command that omits -count=1. Installed bytes and
// child processes are external cache inputs, so a cached PASS is not evidence.
func TestCertificationDocs_CertificationCommandsForceFreshRun(t *testing.T) {
	t.Parallel()
	root := moduleRoot(t)
	files := []string{
		filepath.Join(root, "..", "..", "docs", "claude-agent-model.md"),
		filepath.Join(root, "certification", "README.md"),
	}
	found := 0
	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for i, block := range shellBlocks(string(body)) {
			joined := strings.ReplaceAll(block, "\\\n", " ")
			for line := range strings.SplitSeq(joined, "\n") {
				line = strings.TrimSpace(line)
				if !certificationGoTestLine(line) {
					continue
				}
				found++
				if !strings.Contains(line, "-count=1") {
					t.Errorf("%s shell block %d certification command lacks -count=1: %s", filepath.Base(file), i+1, line)
				}
			}
		}
	}
	if found == 0 {
		t.Fatal("no published certification/smoke go test commands were found")
	}
}

func certificationGoTestLine(line string) bool {
	if !strings.Contains(line, "go ") || !strings.Contains(line, " test") || !strings.Contains(line, "-run") {
		return false
	}
	for _, marker := range []string{"TestCertification_", "TestPrivateSmoke_", "TestPackage_ClaudeAgentModel"} {
		if strings.Contains(line, marker) {
			return true
		}
	}
	return false
}

// TestCertificationDocs_ShellBlocksParse runs bash -n on every published shell
// example. A prose census cannot catch a syntactically invalid operator command;
// this check exercises the documented command text itself.
func TestCertificationDocs_ShellBlocksParse(t *testing.T) {
	t.Parallel()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is unavailable")
	}
	root := moduleRoot(t)
	files := []string{
		filepath.Join(root, "..", "..", "docs", "claude-agent-model.md"),
		filepath.Join(root, "certification", "README.md"),
	}
	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		blocks := shellBlocks(string(body))
		if len(blocks) == 0 {
			t.Fatalf("%s has no shell blocks", file)
		}
		for i, block := range blocks {
			cmd := exec.Command(bash, "-n")
			cmd.Stdin = strings.NewReader(block)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s shell block %d is invalid: %v\n%s", filepath.Base(file), i+1, err, out)
			}
		}
	}
}
