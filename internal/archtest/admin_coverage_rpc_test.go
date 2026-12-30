package archtest

import (
	"go/ast"
	"go/token"
	"maps"
	"reflect"
	"strconv"

	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1/apiv1connect"
)

func adminServiceRPCs() map[string]bool {
	t := reflect.TypeFor[apiv1connect.AdminServiceHandler]()
	out := make(map[string]bool, t.NumMethod())
	for m := range t.Methods() {
		out[m.Name] = true
	}
	return out
}

const adminConnectImportPath = "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1/apiv1connect"

func adminConnectAliases(f *ast.File) map[string]bool {
	aliases := map[string]bool{"apiv1connect": true}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != adminConnectImportPath {
			continue
		}
		if imp.Name != nil && imp.Name.Name != "_" && imp.Name.Name != "." {
			aliases[imp.Name.Name] = true
		}
	}
	return aliases
}

func isAdminClientType(expr ast.Expr, aliases map[string]bool) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "AdminServiceClient" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && aliases[pkg.Name]
}

func isAdminClientExpr(expr ast.Expr, clients, aliases map[string]bool) bool {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return isAdminClientExpr(e.X, clients, aliases)
	case *ast.Ident:
		return clients[e.Name]
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "newClient" {
			return true
		}
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok {
			if sel.Sel.Name == "client" {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && aliases[pkg.Name] && sel.Sel.Name == "NewAdminServiceClient" {
				return true
			}
		}
	}
	return false
}

// extractCalledAdminRPCs 解析 cmd/kiln 非测试源码，按函数作用域追踪 AdminServiceClient 接收者并提取实际调用的 RPC 方法名。
func extractCalledAdminRPCs(files []*ast.File, knownRPCs map[string]bool) map[string]bool {
	called := map[string]bool{}
	for _, f := range files {
		aliases := adminConnectAliases(f)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			clients := map[string]bool{}
			bindParamClients(fn.Type.Params, clients, aliases)
			collectAdminRPCsInStmts(fn.Body.List, clients, aliases, knownRPCs, called)
		}
	}
	return called
}

func bindParamClients(params *ast.FieldList, clients, aliases map[string]bool) {
	if params == nil {
		return
	}
	for _, field := range params.List {
		isClient := isAdminClientType(field.Type, aliases)
		for _, name := range field.Names {
			if name.Name == "_" {
				continue
			}
			if isClient {
				clients[name.Name] = true
			} else {
				delete(clients, name.Name)
			}
		}
	}
}

func collectAdminRPCsInExpr(expr ast.Expr, clients, aliases, knownRPCs, called map[string]bool) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncLit:
			inner := maps.Clone(clients)
			bindParamClients(node.Type.Params, inner, aliases)
			if node.Body != nil {
				collectAdminRPCsInStmts(node.Body.List, inner, aliases, knownRPCs, called)
			}
			return false
		case *ast.CallExpr:
			if len(node.Args) == 2 {
				if sel, ok := node.Fun.(*ast.SelectorExpr); ok && knownRPCs[sel.Sel.Name] {
					if isAdminClientExpr(sel.X, clients, aliases) {
						called[sel.Sel.Name] = true
					}
				}
			}
		}
		return true
	})
}

func collectAdminRPCsInAssign(stmt *ast.AssignStmt, clients, aliases, knownRPCs, called map[string]bool) {
	for _, rhs := range stmt.Rhs {
		collectAdminRPCsInExpr(rhs, clients, aliases, knownRPCs, called)
	}
	singleClient := len(stmt.Rhs) == 1 && len(stmt.Lhs) >= 1 && isAdminClientExpr(stmt.Rhs[0], clients, aliases)
	for i, lhs := range stmt.Lhs {
		id, ok := lhs.(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		if (singleClient && i == 0) || (!singleClient && i < len(stmt.Rhs) && isAdminClientExpr(stmt.Rhs[i], clients, aliases)) {
			clients[id.Name] = true
		} else {
			delete(clients, id.Name)
		}
	}
}

func collectAdminRPCsInDecl(stmt *ast.DeclStmt, clients, aliases, knownRPCs, called map[string]bool) {
	gd, ok := stmt.Decl.(*ast.GenDecl)
	if !ok || gd.Tok != token.VAR {
		return
	}
	for _, sp := range gd.Specs {
		vs, ok := sp.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, val := range vs.Values {
			collectAdminRPCsInExpr(val, clients, aliases, knownRPCs, called)
		}
		isType := isAdminClientType(vs.Type, aliases)
		for i, name := range vs.Names {
			if name.Name == "_" {
				continue
			}
			if isType || (i < len(vs.Values) && isAdminClientExpr(vs.Values[i], clients, aliases)) {
				clients[name.Name] = true
			} else {
				delete(clients, name.Name)
			}
		}
	}
}

func collectAdminRPCsInControl(s ast.Stmt, clients, aliases, knownRPCs, called map[string]bool) bool {
	switch stmt := s.(type) {
	case *ast.BlockStmt:
		collectAdminRPCsInStmts(stmt.List, maps.Clone(clients), aliases, knownRPCs, called)
	case *ast.IfStmt:
		inner := maps.Clone(clients)
		if stmt.Init != nil {
			collectAdminRPCsInStmts([]ast.Stmt{stmt.Init}, inner, aliases, knownRPCs, called)
		}
		collectAdminRPCsInExpr(stmt.Cond, inner, aliases, knownRPCs, called)
		collectAdminRPCsInStmts(stmt.Body.List, maps.Clone(inner), aliases, knownRPCs, called)
		if stmt.Else != nil {
			collectAdminRPCsInStmts([]ast.Stmt{stmt.Else}, maps.Clone(inner), aliases, knownRPCs, called)
		}
	case *ast.ForStmt:
		inner := maps.Clone(clients)
		if stmt.Init != nil {
			collectAdminRPCsInStmts([]ast.Stmt{stmt.Init}, inner, aliases, knownRPCs, called)
		}
		collectAdminRPCsInExpr(stmt.Cond, inner, aliases, knownRPCs, called)
		if stmt.Post != nil {
			collectAdminRPCsInStmts([]ast.Stmt{stmt.Post}, inner, aliases, knownRPCs, called)
		}
		collectAdminRPCsInStmts(stmt.Body.List, maps.Clone(inner), aliases, knownRPCs, called)
	case *ast.RangeStmt:
		inner := maps.Clone(clients)
		collectAdminRPCsInExpr(stmt.X, inner, aliases, knownRPCs, called)
		collectAdminRPCsInStmts(stmt.Body.List, inner, aliases, knownRPCs, called)
	case *ast.SwitchStmt:
		inner := maps.Clone(clients)
		if stmt.Init != nil {
			collectAdminRPCsInStmts([]ast.Stmt{stmt.Init}, inner, aliases, knownRPCs, called)
		}
		collectAdminRPCsInExpr(stmt.Tag, inner, aliases, knownRPCs, called)
		collectAdminRPCsInStmts(stmt.Body.List, inner, aliases, knownRPCs, called)
	case *ast.TypeSwitchStmt:
		inner := maps.Clone(clients)
		if stmt.Init != nil {
			collectAdminRPCsInStmts([]ast.Stmt{stmt.Init}, inner, aliases, knownRPCs, called)
		}
		collectAdminRPCsInStmts([]ast.Stmt{stmt.Assign}, inner, aliases, knownRPCs, called)
		collectAdminRPCsInStmts(stmt.Body.List, inner, aliases, knownRPCs, called)
	case *ast.SelectStmt:
		collectAdminRPCsInStmts(stmt.Body.List, maps.Clone(clients), aliases, knownRPCs, called)
	default:
		return false
	}
	return true
}

func collectAdminRPCsInStmts(stmts []ast.Stmt, clients, aliases, knownRPCs, called map[string]bool) {
	for _, s := range stmts {
		if collectAdminRPCsInControl(s, clients, aliases, knownRPCs, called) {
			continue
		}
		switch stmt := s.(type) {
		case *ast.AssignStmt:
			collectAdminRPCsInAssign(stmt, clients, aliases, knownRPCs, called)
		case *ast.DeclStmt:
			collectAdminRPCsInDecl(stmt, clients, aliases, knownRPCs, called)
		case *ast.CaseClause:
			for _, e := range stmt.List {
				collectAdminRPCsInExpr(e, clients, aliases, knownRPCs, called)
			}
			collectAdminRPCsInStmts(stmt.Body, maps.Clone(clients), aliases, knownRPCs, called)
		case *ast.CommClause:
			inner := maps.Clone(clients)
			if stmt.Comm != nil {
				collectAdminRPCsInStmts([]ast.Stmt{stmt.Comm}, inner, aliases, knownRPCs, called)
			}
			collectAdminRPCsInStmts(stmt.Body, inner, aliases, knownRPCs, called)
		case *ast.ExprStmt:
			collectAdminRPCsInExpr(stmt.X, clients, aliases, knownRPCs, called)
		case *ast.ReturnStmt:
			for _, r := range stmt.Results {
				collectAdminRPCsInExpr(r, clients, aliases, knownRPCs, called)
			}
		case *ast.DeferStmt:
			collectAdminRPCsInExpr(stmt.Call, clients, aliases, knownRPCs, called)
		case *ast.GoStmt:
			collectAdminRPCsInExpr(stmt.Call, clients, aliases, knownRPCs, called)
		case *ast.SendStmt:
			collectAdminRPCsInExpr(stmt.Chan, clients, aliases, knownRPCs, called)
			collectAdminRPCsInExpr(stmt.Value, clients, aliases, knownRPCs, called)
		case *ast.LabeledStmt:
			collectAdminRPCsInStmts([]ast.Stmt{stmt.Stmt}, clients, aliases, knownRPCs, called)
		}
	}
}
