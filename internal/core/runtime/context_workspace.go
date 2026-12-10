package runtime

import (
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiproxer/aiproxer/internal/workspacecontext"
	"github.com/aiproxer/aiproxer/pkg/aipapi"
	"github.com/aiproxer/aiproxer/pkg/jsoncodec"
)

func applyContextWorkspace(attempt, ingress *aipapi.Call) (bool, error) {
	for _, key := range []string{"acp.cwd", "acp.workspace", "project_dir", "workspace_path", "cwd", "project"} {
		var value string
		if jsoncodec.Unmarshal(attempt.Extensions[key], &value) == nil && strings.TrimSpace(value) != "" {
			return false, nil
		}
	}
	path, ok, err := workspacecontext.Infer(ingress)
	if err != nil {
		return false, err
	}
	if !ok || !filepath.IsAbs(path) {
		return false, nil
	}
	path = filepath.Clean(path)
	if filepath.Dir(path) == path {
		return false, nil
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false, nil
	}
	raw, err := jsoncodec.Marshal(path)
	if err != nil {
		return false, nil
	}
	attempt.Extensions = maps.Clone(attempt.Extensions)
	if attempt.Extensions == nil {
		attempt.Extensions = make(map[string]jsoncodec.RawMessage, 1)
	}
	attempt.Extensions["workspace_path"] = raw
	return true, nil
}
