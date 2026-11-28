package runtime

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiproxer/aiproxer/internal/workspacecontext"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
)

func applyContextWorkspace(attempt, ingress *aipapi.Call) bool {
	for _, key := range []string{"acp.cwd", "acp.workspace", "project_dir", "workspace_path", "cwd", "project"} {
		var value string
		if json.Unmarshal(attempt.Extensions[key], &value) == nil && strings.TrimSpace(value) != "" {
			return false
		}
	}
	path, ok := workspacecontext.Infer(ingress)
	if !ok || !filepath.IsAbs(path) {
		return false
	}
	path = filepath.Clean(path)
	if filepath.Dir(path) == path {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	raw, err := json.Marshal(path)
	if err != nil {
		return false
	}
	attempt.Extensions = maps.Clone(attempt.Extensions)
	if attempt.Extensions == nil {
		attempt.Extensions = make(map[string]json.RawMessage, 1)
	}
	attempt.Extensions["workspace_path"] = raw
	return true
}
