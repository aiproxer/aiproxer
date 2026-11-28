package archtest

import (
	"go/ast"
	"go/types"
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

func TestProtocolAdaptersDoNotDiscardWireFields(t *testing.T) {
	t.Parallel()

	root := repoRoot(t)
	candidates := make(map[string]bool)
	require.NoError(t, WalkProductionGoFiles(root, func(rel, abs string, src []byte) error {
		if !MatchPathPrefix(rel, "internal/plugins/frontends") &&
			!MatchPathPrefix(rel, "internal/plugins/backends") &&
			!MatchPathPrefix(rel, "internal/plugins/protocols") {
			return nil
		}
		_, file, err := ParseGoSource(abs, src)
		if err != nil {
			return err
		}
		if len(discardedSelectors(file)) != 0 {
			candidates["./"+PackageDirFromRel(rel)] = true
		}
		return nil
	}))
	if len(candidates) == 0 {
		return
	}

	for _, pkg := range loadProtocolFieldPackages(t, root, slices.Sorted(maps.Keys(candidates))...) {
		for _, file := range pkg.Syntax {
			for _, expr := range discardedSelectors(file) {
				if wireTaggedField(pkg.TypesInfo.Selections[expr]) {
					t.Errorf("%s: silently discards wire field %s", pkg.Fset.Position(expr.Pos()), expr.Sel.Name)
				}
			}
		}
	}
}

func loadProtocolFieldPackages(t *testing.T, root string, patterns ...string) []*packages.Package {
	t.Helper()
	pkgs, err := packages.Load(&packages.Config{
		Context: t.Context(), Dir: root,
		Mode: packages.NeedName | packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo,
	}, patterns...)
	require.NoError(t, err)
	for _, pkg := range pkgs {
		require.Empty(t, pkg.Errors, "%s", pkg.PkgPath)
	}
	return pkgs
}

func discardedSelectors(file *ast.File) []*ast.SelectorExpr {
	var selectors []*ast.SelectorExpr
	ast.Inspect(file, func(node ast.Node) bool {
		assignment, ok := node.(*ast.AssignStmt)
		if !ok || len(assignment.Lhs) != len(assignment.Rhs) {
			return true
		}
		for i, lhs := range assignment.Lhs {
			name, ok := ast.Unparen(lhs).(*ast.Ident)
			if !ok || name.Name != "_" {
				continue
			}
			if selector, ok := ast.Unparen(assignment.Rhs[i]).(*ast.SelectorExpr); ok {
				selectors = append(selectors, selector)
			}
		}
		return true
	})
	return selectors
}

func wireTaggedField(sel *types.Selection) bool {
	if sel == nil || sel.Kind() != types.FieldVal {
		return false
	}
	typ := sel.Recv()
	var tag reflect.StructTag
	for _, index := range sel.Index() {
		if pointer, ok := typ.Underlying().(*types.Pointer); ok {
			typ = pointer.Elem()
		}
		record, ok := typ.Underlying().(*types.Struct)
		if !ok {
			return false
		}
		tag = reflect.StructTag(record.Tag(index))
		typ = record.Field(index).Type()
	}
	for _, wire := range []string{"json", "xml", "protobuf"} {
		if name, ok := tag.Lookup(wire); ok && name != "-" {
			return true
		}
	}
	return false
}
