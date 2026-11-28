package acp

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

// LocalWorkspace supplies a private fallback when a request supplies no workspace.
func LocalWorkspace(configured, factory, instance string) (string, error) {
	if path := strings.TrimSpace(configured); path != "" {
		return path, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		account, lookupErr := user.Current()
		if lookupErr != nil || !filepath.IsAbs(account.HomeDir) {
			return "", fmt.Errorf("acp: locate user workspace state: %w", err)
		}
		base = filepath.Join(account.HomeDir, ".aiproxer")
	}
	key := sha256.Sum256([]byte(factory + "\x00" + instance))
	dir := filepath.Join(base, "aiproxer", "agent-workspaces", fmt.Sprintf("%x", key[:16]))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("acp: create default workspace: %w", err)
	}
	return dir, nil
}
