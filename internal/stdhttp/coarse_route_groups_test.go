package stdhttp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/core/config"
	corehttp "github.com/aiproxer/aiproxer/internal/core/http"
	"github.com/aiproxer/aiproxer/internal/standardplugins"
	httpcontract "github.com/aiproxer/aiproxer/internal/stdhttp/contract"
)

// TestCoarsePathGroup_MountedRoutePrefixesStayDistinct guards the static
// route-family allowlist in corehttp.CoarsePathGroup against mount drift:
// every top-level prefix this stack mounts (operator-configured data-plane
// paths from the shipped config, bundled frontend route claims, native stub
// routes, and hardcoded stdhttp mounts discovered from production source) must
// keep its own metrics / tracing / access-log bucket instead of collapsing into
// "/other". A new mount whose first segment is missing from the allowlist fails
// here until CoarsePathGroup learns it. Operator-chosen custom prefixes outside
// the shipped config bucket to "/other" by design, which is the hard
// cardinality bound.
func TestCoarsePathGroup_MountedRoutePrefixesStayDistinct(t *testing.T) {
	t.Parallel()

	candidates := make(map[string]struct{})
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" || path == "/" {
			return
		}
		candidates[path] = struct{}{}
	}

	cfg, err := config.LoadFile("../../config/config.yaml")
	if err != nil {
		t.Fatalf("load shipped config: %v", err)
	}
	for _, path := range config.ConfiguredDataPlanePaths(cfg) {
		add(path)
	}

	providers := standardplugins.StandardFrontendRouteClaims()
	for _, p := range cfg.Plugins.Frontends {
		if !p.Enabled {
			continue
		}
		provider := providers[p.FactoryID()]
		if provider == nil {
			continue
		}
		claims, err := provider(p.InstanceID(), p.Config)
		if err != nil {
			t.Fatalf("route claims for %q: %v", p.FactoryID(), err)
		}
		for _, claim := range claims {
			normalized, err := claim.NormalizedClaim()
			if err != nil {
				t.Fatalf("normalize claim for %q: %v", p.FactoryID(), err)
			}
			add(normalized.Path)
		}
	}

	for _, route := range httpcontract.NativeStubRoutes(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})) {
		add(route.Pattern)
	}

	for _, path := range hardcodedStdHTTPMountPaths(t) {
		add(path)
	}

	for path := range candidates {
		seg, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		if seg == "" || strings.Contains(seg, "{") {
			continue
		}
		if got, want := corehttp.CoarsePathGroup(path), "/"+seg; got != want {
			t.Errorf("CoarsePathGroup(%q) = %q, want %q: mounted prefix missing from the route-family allowlist", path, got, want)
		}
	}
}

// hardcodedStdHTTPMountPaths reads route-path literals from package stdhttp
// production source so a new hardcoded top-level mount cannot silently bypass
// the parity check by being absent from a hand-maintained test list.
func hardcodedStdHTTPMountPaths(t *testing.T) []string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("working directory: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read stdhttp package: %v", err)
	}
	fset := token.NewFileSet()
	paths := make(map[string]struct{})
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		file, err := parser.ParseFile(fset, entry.Name(), src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", entry.Name(), err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			lit, ok := node.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			value, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if path := stdHTTPRoutePatternLiteral(value); path != "" {
				paths[path] = struct{}{}
			}
			return true
		})
	}
	out := make([]string, 0, len(paths))
	for path := range paths {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

func stdHTTPRoutePatternLiteral(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "/") {
		return value
	}
	method, rest, ok := strings.Cut(value, " ")
	if !ok || !strings.HasPrefix(rest, "/") || method == "other" || corehttp.CoarseMethod(method) != method {
		return ""
	}
	return rest
}
