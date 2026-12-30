package archtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type adminCoverageManifest struct {
	Version         int                  `json:"version"`
	Operations      []adminOperationSpec `json:"operations"`
	CLIExemptRoutes []cliExemptRouteSpec `json:"cli_exempt_routes"`
}

type adminOperationSpec struct {
	ID            string   `json:"id"`
	Domain        string   `json:"domain"`
	Description   string   `json:"description"`
	CLIOnly       bool     `json:"cli_only,omitempty"`
	WebRoutes     []string `json:"web_routes"`
	RPCs          []string `json:"rpcs"`
	CLI           []string `json:"cli"`
	CLIHelpTokens []string `json:"cli_help_tokens"`
}

type cliExemptRouteSpec struct {
	Route    string `json:"route"`
	Category string `json:"category"`
	Reason   string `json:"reason"`
}

var allowedExemptCategories = map[string]bool{
	"static_asset":        true,
	"auth_browser":        true,
	"form_shell":          true,
	"browser_once_reveal": true,
}

// allowedExemptWriteRoutes 是唯一允许出现在 cli_exempt_routes 中的非 GET 路由白名单（纯浏览器认证流）。
var allowedExemptWriteRoutes = map[string]bool{
	"POST /login":                 true,
	"POST /logout":                true,
	"POST /settings/account/bind": true,
}

// allowedTopLevelRoutes 是 Server.Handler() 允许直接挂在顶层 mux 上的非 Dashboard 路由；
// 禁止绕过 Dashboard.Register 私自新增管理路由。
var allowedTopLevelRoutes = map[string]bool{
	"POST /webhook": true,
	"GET /healthz":  true,
	"/cas/{digest}": true,
}

// allowedTopLevelRegistrars 是 Server.Handler() 中允许接收 mux 作为参数进行路由注册的调用白名单；
// 禁止通过未登记的 *.Register(mux) 绕过 Dashboard.Register 私挂管理路由。
var allowedTopLevelRegistrars = map[string]bool{
	"s.dashboard.Register": true,
	"s.oidc.Register":      true,
}

var allowedRouteConstructors = map[string]bool{
	"runnerv1connect.NewRunnerServiceHandler": true,
	"admin.NewHandler":                        true,
}

func loadAdminCoverageManifest(path string) (*adminCoverageManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m adminCoverageManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("解析清单 %s：%w", path, err)
	}
	return &m, nil
}

func stripRouteVariant(route string) string {
	base, _, _ := strings.Cut(route, "#")
	return base
}

func routeMethod(route string) string {
	first, _, ok := strings.Cut(route, " ")
	if !ok {
		return ""
	}
	return first
}

func parseDirNonTest(fset *token.FileSet, dir string) ([]*ast.File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

func collectPackageStringConsts(files []*ast.File) map[string]string {
	raw := map[string]ast.Expr{}
	for _, f := range files {
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if i < len(vs.Values) {
						raw[name.Name] = vs.Values[i]
					}
				}
			}
		}
	}
	resolved := map[string]string{}
	for progress := true; progress; {
		progress = false
		for k, expr := range raw {
			if _, ok := resolved[k]; ok {
				continue
			}
			if val, ok := evalStringExpr(expr, resolved); ok {
				resolved[k] = val
				progress = true
			}
		}
	}
	return resolved
}

func evalStringExpr(expr ast.Expr, consts map[string]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		if err != nil {
			return "", false
		}
		return s, true
	case *ast.Ident:
		v, ok := consts[e.Name]
		return v, ok
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		l, ok := evalStringExpr(e.X, consts)
		if !ok {
			return "", false
		}
		r, ok := evalStringExpr(e.Y, consts)
		if !ok {
			return "", false
		}
		return l + r, true
	case *ast.ParenExpr:
		return evalStringExpr(e.X, consts)
	}
	return "", false
}

// extractDashboardRoutes 从 web 包 AST 中静态提取 Dashboard.Register 的全部路由及多态 {op} 常量。
func extractDashboardRoutes(files []*ast.File) (routes []string, runnerOps, upgradeOps []string, err error) {
	consts := collectPackageStringConsts(files)
	for k, v := range consts {
		switch {
		case strings.HasPrefix(k, "runnerOp"):
			runnerOps = append(runnerOps, v)
		case strings.HasPrefix(k, "upgradeOp"):
			upgradeOps = append(upgradeOps, v)
		}
	}
	sort.Strings(runnerOps)
	sort.Strings(upgradeOps)

	var foundRegister bool
	var dynamicErrs []string
	seen := map[string]bool{}
	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "Register" || fn.Recv == nil || fn.Body == nil {
				continue
			}
			if !recvTypeIs(fn.Recv, "Dashboard") {
				continue
			}
			foundRegister = true
			inspectDashboardRegisterFn(fn, consts, seen, &routes, &dynamicErrs)
		}
	}
	if !foundRegister {
		return nil, nil, nil, errors.New("未找到 func (d *Dashboard) Register")
	}
	if len(dynamicErrs) > 0 {
		return nil, nil, nil, errors.New(strings.Join(dynamicErrs, "; "))
	}
	sort.Strings(routes)
	return routes, runnerOps, upgradeOps, nil
}

func inspectDashboardRegisterFn(fn *ast.FuncDecl, consts map[string]string, seen map[string]bool, routes, dynamicErrs *[]string) {
	muxName := firstParamName(fn.Type.Params)
	if muxName == "" {
		*dynamicErrs = append(*dynamicErrs, "Dashboard.Register 缺少命名的 ServeMux 参数")
		return
	}
	allowedMuxIdents := map[*ast.Ident]bool{}
	inspectUnshadowed(fn.Body, muxName, func(n ast.Node) {
		inspectDashboardMuxCall(n, muxName, consts, seen, allowedMuxIdents, routes, dynamicErrs)
	})
	inspectUnshadowed(fn.Body, muxName, func(n ast.Node) {
		inspectDashboardMuxAbuse(n, muxName, dynamicErrs)
	})
	if hasUnauthorizedIdentRef(fn.Body, muxName, allowedMuxIdents) && len(*dynamicErrs) == 0 {
		*dynamicErrs = append(*dynamicErrs, fmt.Sprintf("Dashboard.Register 中存在未授权的 %s 引用", muxName))
	}
}

func inspectDashboardMuxCall(
	n ast.Node,
	muxName string,
	consts map[string]string,
	seen map[string]bool,
	allowedMuxIdents map[*ast.Ident]bool,
	routes, dynamicErrs *[]string,
) {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	recv, ok := sel.X.(*ast.Ident)
	if !ok || recv.Name != muxName {
		return
	}
	if sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle" {
		*dynamicErrs = append(*dynamicErrs, fmt.Sprintf("Dashboard.Register 对 %s 调用了未授权方法 %s", muxName, sel.Sel.Name))
		return
	}
	allowedMuxIdents[recv] = true
	if len(call.Args) == 0 {
		*dynamicErrs = append(*dynamicErrs, muxName+"."+sel.Sel.Name+" 缺少路由参数")
		return
	}
	pat, ok := evalStringExpr(call.Args[0], consts)
	if !ok {
		*dynamicErrs = append(*dynamicErrs, fmt.Sprintf("Dashboard.Register 中存在无法静态求值的动态路由表达式（%s）", sel.Sel.Name))
		return
	}
	if !seen[pat] {
		seen[pat] = true
		*routes = append(*routes, pat)
	}
}

func inspectDashboardMuxAbuse(n ast.Node, muxName string, dynamicErrs *[]string) {
	switch node := n.(type) {
	case *ast.AssignStmt:
		for _, rhs := range node.Rhs {
			if exprRefsIdent(rhs, muxName) {
				*dynamicErrs = append(*dynamicErrs, fmt.Sprintf("Dashboard.Register 禁止将 %s 赋给局部别名", muxName))
				return
			}
		}
	case *ast.ValueSpec:
		for _, val := range node.Values {
			if exprRefsIdent(val, muxName) {
				*dynamicErrs = append(*dynamicErrs, fmt.Sprintf("Dashboard.Register 禁止将 %s 赋给局部别名", muxName))
				return
			}
		}
	case *ast.CallExpr:
		if callUsesIdentArg(node.Args, muxName) {
			*dynamicErrs = append(*dynamicErrs, fmt.Sprintf("Dashboard.Register 禁止将 %s 传给未白名单 helper（%s）", muxName, exprDotPath(node.Fun)))
		}
	}
}

func firstParamName(params *ast.FieldList) string {
	if params == nil {
		return ""
	}
	for _, field := range params.List {
		if len(field.Names) > 0 && field.Names[0].Name != "_" {
			return field.Names[0].Name
		}
	}
	return ""
}

func fieldListDeclares(fl *ast.FieldList, name string) bool {
	if fl == nil {
		return false
	}
	for _, field := range fl.List {
		for _, id := range field.Names {
			if id.Name == name {
				return true
			}
		}
	}
	return false
}

func inspectUnshadowed(root ast.Node, name string, visit func(ast.Node)) {
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if fl, ok := n.(*ast.FuncLit); ok && fieldListDeclares(fl.Type.Params, name) {
			return false
		}
		visit(n)
		return true
	})
}

func exprRefsIdent(expr ast.Expr, name string) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.FuncLit:
			return !fieldListDeclares(node.Type.Params, name)
		case *ast.SelectorExpr:
			found = exprRefsIdent(node.X, name)
			return false
		case *ast.KeyValueExpr:
			found = exprRefsIdent(node.Value, name)
			return false
		case *ast.Ident:
			if node.Name == name {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func hasUnauthorizedIdentRef(body *ast.BlockStmt, name string, allowed map[*ast.Ident]bool) bool {
	found := false
	var walk func(ast.Node)
	walk = func(root ast.Node) {
		if found || root == nil {
			return
		}
		ast.Inspect(root, func(n ast.Node) bool {
			if found || n == nil {
				return false
			}
			switch node := n.(type) {
			case *ast.FuncLit:
				return !fieldListDeclares(node.Type.Params, name)
			case *ast.SelectorExpr:
				walk(node.X)
				return false
			case *ast.KeyValueExpr:
				walk(node.Value)
				return false
			case *ast.Ident:
				if node.Name == name && !allowed[node] {
					found = true
					return false
				}
			}
			return true
		})
	}
	walk(body)
	return found
}

func recvTypeIs(recv *ast.FieldList, want string) bool {
	if recv == nil || len(recv.List) == 0 {
		return false
	}
	t := recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	id, ok := t.(*ast.Ident)
	return ok && id.Name == want
}

func exprDotPath(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		left := exprDotPath(e.X)
		if left == "" {
			return ""
		}
		return left + "." + e.Sel.Name
	}
	return ""
}

func callUsesIdentArg(args []ast.Expr, name string) bool {
	for _, a := range args {
		if exprRefsIdent(a, name) {
			return true
		}
	}
	return false
}

// extractServerTopLevelRoutes 提取 Server.Handler() 直接注册在顶层 mux 上的静态路径以及接收 mux 的子注册器调用。
func extractServerTopLevelRoutes(files []*ast.File) (routes, registrars []string, err error) {
	consts := collectPackageStringConsts(files)
	var foundHandler bool
	var errs []string
	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name.Name != "Handler" || !recvTypeIs(fn.Recv, "Server") || fn.Body == nil {
				continue
			}
			foundHandler = true
			muxName := findServeMuxVar(fn.Body)
			allowedRouteVars := map[string]bool{}
			walkServerStmts(fn.Body.List, muxName, consts, allowedRouteVars, &routes, &registrars, &errs)
		}
	}
	if !foundHandler {
		return nil, nil, errors.New("未找到 func (s *Server) Handler()")
	}
	if len(errs) > 0 {
		return nil, nil, errors.New(strings.Join(errs, "; "))
	}
	sort.Strings(routes)
	sort.Strings(registrars)
	return routes, registrars, nil
}

func findServeMuxVar(body *ast.BlockStmt) string {
	muxName := "mux"
	ast.Inspect(body, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			if len(stmt.Lhs) == 1 && len(stmt.Rhs) == 1 {
				if call, ok := stmt.Rhs[0].(*ast.CallExpr); ok && exprDotPath(call.Fun) == "http.NewServeMux" {
					if id, ok := stmt.Lhs[0].(*ast.Ident); ok && id.Name != "_" {
						muxName = id.Name
					}
				}
			}
		case *ast.ValueSpec:
			if len(stmt.Names) == 1 && len(stmt.Values) == 1 {
				if call, ok := stmt.Values[0].(*ast.CallExpr); ok && exprDotPath(call.Fun) == "http.NewServeMux" {
					if stmt.Names[0].Name != "_" {
						muxName = stmt.Names[0].Name
					}
				}
			}
		}
		return true
	})
	return muxName
}

func inspectServerExprs(node ast.Node, muxName string, consts map[string]string, allowedRouteVars map[string]bool, routes, registrars, errs *[]string) {
	inspectUnshadowed(node, muxName, func(n ast.Node) {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			if recv, ok := sel.X.(*ast.Ident); ok && recv.Name == muxName {
				pat, handled, cerr := extractMuxCallRoute(sel.Sel.Name, call.Args, consts, allowedRouteVars)
				if cerr != "" {
					*errs = append(*errs, cerr)
				} else if handled && pat != "" {
					*routes = append(*routes, pat)
				}
				return
			}
		}
		if callUsesIdentArg(call.Args, muxName) {
			name := exprDotPath(call.Fun)
			if name == "" {
				*errs = append(*errs, "Server.Handler() 中存在未授权的动态 mux 注册调用")
				return
			}
			*registrars = append(*registrars, name)
		}
	})
}

func walkServerAssign(stmt *ast.AssignStmt, muxName string, consts map[string]string, allowedRouteVars map[string]bool, routes, registrars, errs *[]string) {
	for _, rhs := range stmt.Rhs {
		if exprRefsIdent(rhs, muxName) {
			*errs = append(*errs, fmt.Sprintf("Server.Handler() 禁止将 %s 赋给局部别名", muxName))
		}
		inspectServerExprs(rhs, muxName, consts, allowedRouteVars, routes, registrars, errs)
	}
	matchedCtor := false
	if len(stmt.Rhs) == 1 {
		if call, ok := stmt.Rhs[0].(*ast.CallExpr); ok && allowedRouteConstructors[exprDotPath(call.Fun)] {
			matchedCtor = true
		}
	}
	for i, lhs := range stmt.Lhs {
		id, ok := lhs.(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		if matchedCtor && i == 0 {
			allowedRouteVars[id.Name] = true
		} else {
			delete(allowedRouteVars, id.Name)
		}
	}
}

func walkServerDecl(stmt *ast.DeclStmt, muxName string, consts map[string]string, allowedRouteVars map[string]bool, routes, registrars, errs *[]string) {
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
			if exprRefsIdent(val, muxName) {
				*errs = append(*errs, fmt.Sprintf("Server.Handler() 禁止将 %s 赋给局部别名", muxName))
			}
			inspectServerExprs(val, muxName, consts, allowedRouteVars, routes, registrars, errs)
		}
		for _, name := range vs.Names {
			delete(allowedRouteVars, name.Name)
		}
	}
}

func walkServerStmts(
	stmts []ast.Stmt,
	muxName string,
	consts map[string]string,
	allowedRouteVars map[string]bool,
	routes, registrars, errs *[]string,
) {
	inspectExprs := func(node ast.Node) {
		inspectServerExprs(node, muxName, consts, allowedRouteVars, routes, registrars, errs)
	}
	for _, s := range stmts {
		switch stmt := s.(type) {
		case *ast.AssignStmt:
			walkServerAssign(stmt, muxName, consts, allowedRouteVars, routes, registrars, errs)
		case *ast.DeclStmt:
			walkServerDecl(stmt, muxName, consts, allowedRouteVars, routes, registrars, errs)
		case *ast.BlockStmt:
			walkServerStmts(stmt.List, muxName, consts, maps.Clone(allowedRouteVars), routes, registrars, errs)
		case *ast.IfStmt:
			inner := maps.Clone(allowedRouteVars)
			if stmt.Init != nil {
				walkServerStmts([]ast.Stmt{stmt.Init}, muxName, consts, inner, routes, registrars, errs)
			}
			inspectExprs(stmt.Cond)
			walkServerStmts(stmt.Body.List, muxName, consts, maps.Clone(inner), routes, registrars, errs)
			if stmt.Else != nil {
				walkServerStmts([]ast.Stmt{stmt.Else}, muxName, consts, maps.Clone(inner), routes, registrars, errs)
			}
		case *ast.ForStmt:
			inner := maps.Clone(allowedRouteVars)
			if stmt.Init != nil {
				walkServerStmts([]ast.Stmt{stmt.Init}, muxName, consts, inner, routes, registrars, errs)
			}
			if stmt.Cond != nil {
				inspectExprs(stmt.Cond)
			}
			if stmt.Post != nil {
				walkServerStmts([]ast.Stmt{stmt.Post}, muxName, consts, inner, routes, registrars, errs)
			}
			walkServerStmts(stmt.Body.List, muxName, consts, maps.Clone(inner), routes, registrars, errs)
		case *ast.RangeStmt:
			inspectExprs(stmt.X)
			walkServerStmts(stmt.Body.List, muxName, consts, maps.Clone(allowedRouteVars), routes, registrars, errs)
		case *ast.SwitchStmt:
			inner := maps.Clone(allowedRouteVars)
			if stmt.Init != nil {
				walkServerStmts([]ast.Stmt{stmt.Init}, muxName, consts, inner, routes, registrars, errs)
			}
			if stmt.Tag != nil {
				inspectExprs(stmt.Tag)
			}
			walkServerStmts(stmt.Body.List, muxName, consts, inner, routes, registrars, errs)
		case *ast.CaseClause:
			for _, e := range stmt.List {
				inspectExprs(e)
			}
			walkServerStmts(stmt.Body, muxName, consts, maps.Clone(allowedRouteVars), routes, registrars, errs)
		default:
			inspectExprs(stmt)
		}
	}
}

func extractMuxCallRoute(method string, args []ast.Expr, consts map[string]string, allowedRouteVars map[string]bool) (pat string, handled bool, errMsg string) {
	switch method {
	case "HandleFunc":
		if len(args) == 0 {
			return "", true, "Server.Handler() 中 HandleFunc 缺少路由参数"
		}
		p, ok := evalStringExpr(args[0], consts)
		if !ok {
			return "", true, "Server.Handler() 中 HandleFunc 使用了无法静态求值的动态路由表达式"
		}
		return p, true, ""
	case "Handle":
		if len(args) == 0 {
			return "", true, "Server.Handler() 中 Handle 缺少路由参数"
		}
		if id, ok := args[0].(*ast.Ident); ok && allowedRouteVars[id.Name] {
			return "", true, ""
		}
		p, ok := evalStringExpr(args[0], consts)
		if !ok {
			return "", true, "Server.Handler() 中 Handle 使用了未授权的动态路由表达式"
		}
		return p, true, ""
	}
	return "", false, ""
}
