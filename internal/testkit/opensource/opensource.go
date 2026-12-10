// Package opensource identifies the public export without relying on Git history.
package opensource

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// IsOpenSourceTree reports whether root lacks the Enterprise tree. Other stat
// errors retain the private repository's fail-closed checks.
func IsOpenSourceTree(root string) bool {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return false
	}
	_, err = os.Stat(filepath.Join(root, "enterprise"))
	return errors.Is(err, fs.ErrNotExist)
}

// IsDevelopmentTree keeps private checks enabled unless the Enterprise tree
// and both development-memory directories are absent. An unreadable path is
// not evidence that the checkout is a public distribution.
func IsDevelopmentTree(root string) bool {
	if !IsOpenSourceTree(root) {
		return true
	}
	for _, name := range []string{".kiro", ".agents"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			return true
		}
	}
	return false
}
