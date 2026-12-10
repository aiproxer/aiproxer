package archtest

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
)

const (
	panicSafetyPackage         = "github.com/aiproxer/aiproxer/internal/core/safety"
	connectorEntrypointPackage = "github.com/aiproxer/aiproxer/pkg/aipsdk/backendplugin"
	processExitRule            = "process exit"
)

type crashSafetySite struct {
	file, function, rule string
	statement, anchor    string
	line                 int
}

func (s crashSafetySite) key() string {
	return fmt.Sprintf("%s\t%s\t%s\t%x", s.file, s.function, s.rule, sha256.Sum256([]byte(s.anchor)))
}

func scanCrashSafetyRoots(tree fs.FS, roots []string) ([]crashSafetySite, error) {
	var sites []crashSafetySite
	for _, root := range roots {
		packages := make(map[string][]string)
		err := fs.WalkDir(tree, root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				switch entry.Name() {
				case "vendor", "testdata", "node_modules":
					return fs.SkipDir
				}
				switch name {
				case "internal/archtest", "internal/testkit", "enterprise/internal/archtest", "enterprise/internal/testkit":
					return fs.SkipDir
				}
				return nil
			}
			if entry.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("cannot scan symlink %s", name)
			}
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			dir := path.Dir(name)
			packages[dir] = append(packages[dir], name)
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(packages) == 0 {
			return nil, fmt.Errorf("no production Go files scanned under %s", root)
		}
		for _, dir := range slices.Sorted(maps.Keys(packages)) {
			hits, err := scanCrashSafetyPackage(tree, packages[dir])
			if err != nil {
				return nil, err
			}
			sites = append(sites, hits...)
		}
	}
	return sites, nil
}

func scanCrashSafetyPackage(tree fs.FS, names []string) ([]crashSafetySite, error) {
	files := make([]crashSafetyFile, 0, len(names))
	owners := make(map[callbackOwner][]ast.Node)
	for _, name := range names {
		src, err := fs.ReadFile(tree, name)
		if err != nil {
			return nil, err
		}
		scan, err := parseCrashSafetyFile(name, src)
		if err != nil {
			return nil, err
		}
		scan.addCallbackOwners(owners)
		files = append(files, scan)
	}
	var sites []crashSafetySite
	for _, scan := range files {
		scan.owners = owners
		hits, err := scan.sites()
		if err != nil {
			return nil, err
		}
		sites = append(sites, hits...)
	}
	return sites, nil
}

type crashSafetyFile struct {
	fset    *token.FileSet
	file    *ast.File
	name    string
	imports map[string]string
	owners  map[callbackOwner][]ast.Node
}

func scanCrashSafetyFile(name string, src []byte) ([]crashSafetySite, error) {
	scan, err := parseCrashSafetyFile(name, src)
	if err != nil {
		return nil, err
	}
	scan.owners = make(map[callbackOwner][]ast.Node)
	scan.addCallbackOwners(scan.owners)
	return scan.sites()
}

func parseCrashSafetyFile(name string, src []byte) (crashSafetyFile, error) {
	fset := token.NewFileSet()
	// Keep the parser's lexical bindings so a local that shadows an import is
	// never mistaken for an approved guard. No platform's build graph is needed.
	file, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		return crashSafetyFile{}, err
	}
	return crashSafetyFile{fset: fset, file: file, name: name, imports: make(map[string]string)}, nil
}

func (scan crashSafetyFile) sites() ([]crashSafetySite, error) {
	file := scan.file
	var sites []crashSafetySite
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", scan.name, err)
		}
		alias := path.Base(importPath)
		if spec.Name != nil {
			alias = spec.Name.Name
		}
		scan.imports[alias] = importPath
		if alias == "." && crashSafetyDotImport(importPath) {
			sites = append(sites, scan.site("dot import of boundary API", spec, nil))
		}
	}
	ast.PreorderStack(file, nil, func(node ast.Node, scope []ast.Node) bool {
		rule, syntax := scan.check(node, scope)
		if rule != "" {
			sites = append(sites, scan.site(rule, syntax, scope))
		}
		return true
	})
	return sites, nil
}

func crashSafetyDotImport(importPath string) bool {
	switch importPath {
	case "context", "time", "runtime", "os", "log", "syscall", "net/http",
		"golang.org/x/sys/unix", "golang.org/x/sys/windows",
		"golang.org/x/sync/errgroup", "golang.org/x/sync/singleflight", "sync",
		panicSafetyPackage, connectorEntrypointPackage:
		return true
	}
	return false
}

func (s crashSafetyFile) importedSymbol(sel *ast.SelectorExpr) string {
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || pkg.Obj != nil || s.imports[pkg.Name] == "" {
		return ""
	}
	return s.imports[pkg.Name] + "." + sel.Sel.Name
}

func (s crashSafetyFile) check(node ast.Node, scope []ast.Node) (string, ast.Node) {
	switch n := node.(type) {
	case *ast.GoStmt:
		return "go", n
	case *ast.SelectorExpr:
		call := directCrashSafetyCall(n, scope)
		switch symbol := s.importedSymbol(n); symbol {
		case "time.AfterFunc", "context.AfterFunc", "runtime.SetFinalizer", "runtime.AddCleanup":
			return "async callback", crashSafetySyntax(n, call)
		case "os.Exit", "log.Fatal", "log.Fatalf", "log.Fatalln", "syscall.Exit",
			"golang.org/x/sys/unix.Exit", connectorEntrypointPackage + ".Main":
			if s.isEntrypointCall(call, scope) && (symbol != connectorEntrypointPackage+".Main" || strings.HasPrefix(s.name, "connectors/")) {
				return "", nil
			}
			return processExitRule, crashSafetySyntax(n, call)
		case "runtime.Goexit", "syscall.Kill", "golang.org/x/sys/unix.Kill",
			"golang.org/x/sys/unix.PidfdSendSignal",
			"golang.org/x/sys/windows.ExitProcess", "golang.org/x/sys/windows.TerminateProcess",
			"golang.org/x/sys/windows.TerminateJobObject":
			return processExitRule, crashSafetySyntax(n, call)
		case "os.Kill", "os.Signal":
			return "", nil
		}
		return s.checkMethod(n, call, scope)
	}
	return "", nil
}

// Reserve these method names on unresolved receivers. Inspecting the value
// where it is taken also covers aliases, embeddings and wrapper methods.
func (s crashSafetyFile) checkMethod(sel *ast.SelectorExpr, call *ast.CallExpr, scope []ast.Node) (string, ast.Node) {
	switch sel.Sel.Name {
	case "RegisterOnShutdown":
		return "async callback", crashSafetySyntax(sel, call)
	case "Go", "TryGo", "DoChan":
		if call != nil && len(call.Args) != 0 &&
			s.receiverType(sel.X, make(map[token.Pos]bool)) == "golang.org/x/sync/errgroup.Group" &&
			s.guardedCallback(call.Args[len(call.Args)-1]) {
			return "", nil
		}
		return sel.Sel.Name, crashSafetySyntax(sel, call)
	case "Fatal", "Fatalf", "Fatalln":
		switch s.receiverType(sel.X, make(map[token.Pos]bool)) {
		case "testing.T", "testing.B", "testing.F", "testing.TB":
			return "", nil
		case "log.Logger":
			if s.isEntrypointCall(call, scope) {
				return "", nil
			}
		default:
			// The standard logger exits without returning a result. An accessor
			// whose result is used is another method, even across files or tags.
			if usesCallResult(call, scope) {
				return "", nil
			}
		}
		return processExitRule, crashSafetySyntax(sel, call)
	case "Kill":
		return processExitRule, crashSafetySyntax(sel, call)
	case "Signal":
		if (call != nil && len(call.Args) != 0) ||
			s.receiverType(sel.X, make(map[token.Pos]bool)) == "os.Process" {
			return processExitRule, crashSafetySyntax(sel, call)
		}
	}
	return "", nil
}

func (s crashSafetyFile) receiverType(expr ast.Expr, seen map[token.Pos]bool) string {
	switch e := ast.Unparen(expr).(type) {
	case *ast.StarExpr:
		return s.declaredReceiverType(e.X, seen)
	case *ast.SelectorExpr:
		return s.importedSymbol(e)
	case *ast.CompositeLit:
		if e.Type != nil {
			return s.declaredReceiverType(e.Type, seen)
		}
	case *ast.CallExpr:
		if selector, ok := ast.Unparen(e.Fun).(*ast.SelectorExpr); ok {
			switch s.importedSymbol(selector) {
			case "log.Default", "log.New":
				return "log.Logger"
			case "os.FindProcess", "os.StartProcess":
				return "os.Process"
			case "golang.org/x/sync/errgroup.WithContext":
				return "golang.org/x/sync/errgroup.Group"
			}
		}
	case *ast.Ident:
		if e.Obj == nil {
			return ""
		}
		position := e.Obj.Pos()
		if !position.IsValid() || seen[position] {
			return ""
		}
		seen[position] = true
		switch declaration := e.Obj.Decl.(type) {
		case *ast.Field:
			return s.declaredReceiverType(declaration.Type, seen)
		case *ast.TypeSpec:
			if declaration.Assign.IsValid() {
				return s.receiverType(declaration.Type, seen)
			}
			return "local:" + declaration.Name.Name
		case *ast.ValueSpec:
			if declaration.Type != nil {
				return s.declaredReceiverType(declaration.Type, seen)
			}
			for i, name := range declaration.Names {
				if name.Obj == e.Obj && len(declaration.Names) == len(declaration.Values) {
					return s.receiverType(declaration.Values[i], seen)
				}
			}
		case *ast.AssignStmt:
			for i, lhs := range declaration.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok || id.Obj != e.Obj {
					continue
				}
				if len(declaration.Lhs) == len(declaration.Rhs) {
					return s.receiverType(declaration.Rhs[i], seen)
				}
				if i == 0 && len(declaration.Lhs) == 2 && len(declaration.Rhs) == 1 {
					return s.receiverType(declaration.Rhs[0], seen)
				}
			}
		}
	}
	return ""
}

func (s crashSafetyFile) declaredReceiverType(expr ast.Expr, seen map[token.Pos]bool) string {
	switch t := ast.Unparen(expr).(type) {
	case *ast.Ident:
		if t.Obj == nil {
			return "local:" + t.Name
		}
	case *ast.IndexExpr:
		return s.declaredReceiverType(t.X, seen)
	case *ast.IndexListExpr:
		return s.declaredReceiverType(t.X, seen)
	}
	return s.receiverType(expr, seen)
}

func usesCallResult(call *ast.CallExpr, scope []ast.Node) bool {
	if call == nil {
		return false
	}
	for _, parent := range slices.Backward(scope[:slices.Index(scope, ast.Node(call))]) {
		switch parent.(type) {
		case *ast.ParenExpr:
			continue
		case *ast.ExprStmt, *ast.GoStmt, *ast.DeferStmt:
			return false
		default:
			return true
		}
	}
	return false
}

func (s crashSafetyFile) isEntrypointCall(call *ast.CallExpr, scope []ast.Node) bool {
	if call == nil || s.file.Name.Name != "main" {
		return false
	}
	for _, n := range slices.Backward(scope) {
		switch fn := n.(type) {
		case *ast.FuncLit, *ast.GoStmt, *ast.DeferStmt:
			return false
		case *ast.FuncDecl:
			return fn.Name.Name == "main" && fn.Recv == nil
		}
	}
	return false
}

func directCrashSafetyCall(sel *ast.SelectorExpr, scope []ast.Node) *ast.CallExpr {
	for _, n := range slices.Backward(scope) {
		switch parent := n.(type) {
		case *ast.ParenExpr:
			continue
		case *ast.CallExpr:
			if ast.Unparen(parent.Fun) == sel {
				return parent
			}
		}
		break
	}
	return nil
}

func crashSafetySyntax(sel *ast.SelectorExpr, call *ast.CallExpr) ast.Node {
	if call != nil {
		return call
	}
	return sel
}

func (s crashSafetyFile) guardedCallback(callback ast.Expr) bool {
	literal, ok := ast.Unparen(callback).(*ast.FuncLit)
	if !ok || len(literal.Body.List) != 1 {
		return false
	}
	body, ok := literal.Body.List[0].(*ast.ReturnStmt)
	return ok && len(body.Results) == 1 && s.callsSafetyGuard(body.Results[0])
}

func (s crashSafetyFile) callsSafetyGuard(expr ast.Expr) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || len(call.Args) != 3 {
		return false
	}
	target, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || s.importedSymbol(target) != panicSafetyPackage+".Call" {
		return false
	}
	boundary, qualified := ast.Unparen(call.Args[0]).(*ast.SelectorExpr)
	operation, isLiteral := ast.Unparen(call.Args[1]).(*ast.BasicLit)
	_, inline := ast.Unparen(call.Args[2]).(*ast.FuncLit)
	return qualified && strings.HasPrefix(s.importedSymbol(boundary), panicSafetyPackage+".Boundary") &&
		isLiteral && operation.Kind == token.STRING && inline
}

func (s crashSafetyFile) site(rule string, node ast.Node, scope []ast.Node) crashSafetySite {
	function := "<package>"
	for _, n := range scope {
		if fn, ok := n.(*ast.FuncDecl); ok {
			function = fn.Name.Name
			if fn.Recv != nil {
				function = crashSafetyPrint(fn.Recv.List[0].Type) + "." + function
			}
			break
		}
	}
	statement := crashSafetyPrint(node)
	var anchor strings.Builder
	anchor.WriteString(statement)
	for _, owner := range s.callbackDeclarations(rule, node) {
		anchor.WriteString("\n" + crashSafetyPrint(owner))
	}
	for _, outer := range slices.Backward(scope) {
		switch n := outer.(type) {
		case *ast.ReturnStmt:
			anchor.WriteString("\n" + crashSafetyPrint(n))
		case *ast.IfStmt:
			anchor.WriteString("\n" + crashSafetyPrint(n.Cond))
			if n.Init != nil {
				anchor.WriteString("\n" + crashSafetyPrint(n.Init))
			}
			if n.Else != nil && n.Else.Pos() <= node.Pos() {
				anchor.WriteString("\nelse")
			}
		case *ast.CaseClause:
			anchor.WriteString("\ncase")
			for _, expr := range n.List {
				anchor.WriteString("\n" + crashSafetyPrint(expr))
			}
		case *ast.SwitchStmt:
			anchor.WriteString(branchAnchor("switch", n.Init, n.Tag))
		case *ast.TypeSwitchStmt:
			anchor.WriteString(branchAnchor("type switch", n.Init, n.Assign))
		case *ast.CommClause:
			anchor.WriteString(branchAnchor("select case", n.Comm))
		}
		if _, ok := outer.(*ast.FuncDecl); ok {
			break
		}
	}
	return crashSafetySite{
		file: s.name, function: function, rule: rule, statement: statement, anchor: anchor.String(),
		line: s.fset.PositionFor(node.Pos(), false).Line,
	}
}

func branchAnchor(kind string, nodes ...ast.Node) string {
	var anchor strings.Builder
	anchor.WriteString("\n" + kind)
	for _, node := range nodes {
		if node != nil {
			anchor.WriteString("\n" + crashSafetyPrint(node))
		}
	}
	return anchor.String()
}

func crashSafetyPrint(node ast.Node) string {
	var buf bytes.Buffer
	// A fresh file set makes the anchor independent of source line numbers.
	if err := format.Node(&buf, token.NewFileSet(), node); err != nil {
		panic(err)
	}
	return buf.String()
}
