package archtest

import (
	"go/ast"
	"go/constant"
	"go/types"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aiproxer/aiproxer/internal/testkit/knownfields"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

func TestProtocolKnownRequestFieldCatalog(t *testing.T) {
	t.Parallel()

	const frontends = "github.com/aiproxer/aiproxer/internal/plugins/frontends/"
	inventories := map[string]struct {
		symbol  string
		catalog knownfields.Catalog
	}{
		frontends + "openailegacy":    {"legacyKnownBodyKeys", knownfields.Chat()},
		frontends + "openairesponses": {"responsesKnownBodyKeys", knownfields.Responses()},
		frontends + "anthropic":       {"wireCreate", knownfields.Anthropic()},
	}
	pkgs := loadProtocolFieldPackages(t, repoRoot(t), slices.Sorted(maps.Keys(inventories))...)
	require.Len(t, pkgs, len(inventories))
	for _, pkg := range pkgs {
		t.Run(pkg.Name, func(t *testing.T) {
			inventory, ok := inventories[pkg.PkgPath]
			require.True(t, ok, "unexpected package %s", pkg.PkgPath)
			keys := requestInventoryKeys(t, pkg, inventory.symbol)
			knownfields.CheckInventory(t, keys, inventory.catalog)
		})
	}
}

func requestInventoryKeys(t *testing.T, pkg *packages.Package, name string) []string {
	t.Helper()
	switch obj := pkg.Types.Scope().Lookup(name).(type) {
	case *types.Var:
		for _, init := range pkg.TypesInfo.InitOrder {
			if len(init.Lhs) != 1 || init.Lhs[0] != obj {
				continue
			}
			literal, ok := ast.Unparen(init.Rhs).(*ast.CompositeLit)
			require.True(t, ok, "%s must be a known-key map literal", name)
			var keys []string
			for _, elt := range literal.Elts {
				entry, ok := elt.(*ast.KeyValueExpr)
				require.True(t, ok, "%s must explicitly name each key", name)
				key, value := pkg.TypesInfo.Types[entry.Key].Value, pkg.TypesInfo.Types[entry.Value].Value
				require.NotNil(t, key, "%s must use constant keys", name)
				require.NotNil(t, value, "%s must use constant values", name)
				require.Equal(t, constant.String, key.Kind(), "%s keys must be strings", name)
				require.Equal(t, constant.Bool, value.Kind(), "%s values must be booleans", name)
				if constant.BoolVal(value) {
					keys = append(keys, constant.StringVal(key))
				}
			}
			return keys
		}
		t.Fatalf("%s has no production initializer", name)
	case *types.TypeName:
		record, ok := obj.Type().Underlying().(*types.Struct)
		require.True(t, ok, "%s must be a wire struct", name)
		var keys []string
		for i := range record.NumFields() {
			field := record.Field(i)
			if !field.Exported() {
				continue
			}
			key, _, _ := strings.Cut(reflect.StructTag(record.Tag(i)).Get("json"), ",")
			switch key {
			case "-":
				continue
			case "":
				key = field.Name()
			}
			keys = append(keys, key)
		}
		return keys
	default:
		t.Fatalf("%s has no named production map or wire struct", name)
	}
	return nil
}
