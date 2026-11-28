package archtest

import (
	"go/ast"
	"go/token"
	"strings"
)

type callbackOwner struct {
	pkg, receiver, name string
}

func (s crashSafetyFile) addCallbackOwners(owners map[callbackOwner][]ast.Node) {
	for _, decl := range s.file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		key := callbackOwner{pkg: s.file.Name.Name, name: fn.Name.Name}
		if fn.Recv != nil {
			key.receiver = strings.TrimPrefix(s.declaredReceiverType(fn.Recv.List[0].Type, make(map[token.Pos]bool)), "local:")
		}
		owners[key] = append(owners[key], fn)
	}
}

func (s crashSafetyFile) callbackDeclarations(rule string, node ast.Node) []ast.Node {
	var callback ast.Expr
	switch n := node.(type) {
	case *ast.GoStmt:
		callback = n.Call.Fun
	case *ast.CallExpr:
		switch rule {
		case "async callback":
			selector, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr)
			if !ok || len(n.Args) == 0 {
				return nil
			}
			if selector.Sel.Name == "AddCleanup" && len(n.Args) == 3 {
				callback = n.Args[1]
			} else {
				callback = n.Args[len(n.Args)-1]
			}
		case "Go", "TryGo", "DoChan":
			if len(n.Args) != 0 {
				callback = n.Args[len(n.Args)-1]
			}
		}
	}
	if callback == nil {
		return nil
	}
	return s.resolveCallback(callback, make(map[token.Pos]bool), false)
}

func (s crashSafetyFile) resolveCallback(callback ast.Expr, seen map[token.Pos]bool, bound bool) []ast.Node {
	switch e := ast.Unparen(callback).(type) {
	case *ast.FuncLit:
		if bound {
			return []ast.Node{e}
		}
	case *ast.IndexExpr:
		return s.resolveCallback(e.X, seen, bound)
	case *ast.IndexListExpr:
		return s.resolveCallback(e.X, seen, bound)
	case *ast.Ident:
		if e.Obj == nil || e.Obj.Kind == ast.Fun {
			return s.owners[callbackOwner{pkg: s.file.Name.Name, name: e.Name}]
		}
		position := e.Obj.Pos()
		if !position.IsValid() || seen[position] {
			return nil
		}
		seen[position] = true
		switch decl := e.Obj.Decl.(type) {
		case *ast.ValueSpec:
			if len(decl.Names) == len(decl.Values) {
				for i, id := range decl.Names {
					if id.Obj == e.Obj {
						return s.resolveCallback(decl.Values[i], seen, true)
					}
				}
			}
		case *ast.AssignStmt:
			if len(decl.Lhs) == len(decl.Rhs) {
				for i, lhs := range decl.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Obj == e.Obj {
						return s.resolveCallback(decl.Rhs[i], seen, true)
					}
				}
			}
		}
	case *ast.SelectorExpr:
		receiver, local := strings.CutPrefix(s.receiverType(e.X, make(map[token.Pos]bool)), "local:")
		if local {
			key := callbackOwner{pkg: s.file.Name.Name, receiver: receiver, name: e.Sel.Name}
			return s.owners[key]
		}
	}
	return nil
}
