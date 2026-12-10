package proxymemory

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/aiproxer/aiproxer/internal/workspacecontext"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

// Project is one derived project identity: an opaque key and the normalized label.
type Project struct {
	Key   string
	Label string
}

const projectKeyNamespace = "proxy-memory/v1\x00"

// DeriveProject derives an opaque identity without accessing the filesystem.
func DeriveProject(call *aipapi.Call) (Project, bool, error) {
	raw, ok, err := workspacecontext.Derive(call)
	if !ok || err != nil {
		return Project{}, false, err
	}
	label := NormalizePath(raw)
	return Project{Key: ProjectKey(label), Label: label}, true, nil
}

// NormalizePath applies the design §3 normalization: trim, backslashes to
// slashes, collapse slash runs, and drop a trailing slash unless the whole
// value is "/".
func NormalizePath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.ReplaceAll(p, `\`, `/`)
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	if len(p) > 1 && strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}

// ProjectKey returns hex(sha256("proxy-memory/v1\x00" + label)), the opaque
// scope id for one normalized project label (design §3).
func ProjectKey(normalized string) string {
	sum := sha256.Sum256([]byte(projectKeyNamespace + normalized))
	return hex.EncodeToString(sum[:])
}
