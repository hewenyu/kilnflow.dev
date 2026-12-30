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
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1/apiv1connect"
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
// 后续自托管 OIDC（#63）新增只读 /oidc/* 端点时，应在此显式登记并写明用途。
var allowedTopLevelRoutes = map[string]bool{
	"POST /webhook": true,
	"GET /healthz":  true,
	"/cas/{digest}": true,
}

// allowedTopLevelRegistrars 是 Server.Handler() 中允许接收 mux 作为参数进行路由注册的调用白名单；
// 禁止通过未登记的 *.Register(mux) 绕过 Dashboard.Register 私挂管理路由。
// 后续自托管 OIDC（#63）新增只读注册器（如 s.oidc.Register）时，应在此显式登记。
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

func validateOperations(ops []adminOperationSpec) (opBaseRoutes, opExactRoutes, manifestRPCs map[string]bool, errs []string) {
	opIDs := map[string]bool{}
	opBaseRoutes = map[string]bool{}
	opExactRoutes = map[string]bool{}
	manifestRPCs = map[string]bool{}
	for _, op := range ops {
		if op.ID == "" {
			errs = append(errs, "operations 中存在空 id")
		} else if opIDs[op.ID] {
			errs = append(errs, fmt.Sprintf("operations 中存在重复 id %q", op.ID))
		}
		opIDs[op.ID] = true
		if strings.TrimSpace(op.Domain) == "" || strings.TrimSpace(op.Description) == "" {
			errs = append(errs, fmt.Sprintf("operation %q 缺少 domain 或 description", op.ID))
		}
		if len(op.RPCs) == 0 {
			errs = append(errs, fmt.Sprintf("operation %q 的 rpcs 不能为空", op.ID))
		}
		if len(op.CLI) == 0 {
			errs = append(errs, fmt.Sprintf("operation %q 的 cli 不能为空", op.ID))
		}
		if len(op.CLIHelpTokens) == 0 {
			errs = append(errs, fmt.Sprintf("operation %q 的 cli_help_tokens 不能为空", op.ID))
		}
		if op.CLIOnly && len(op.WebRoutes) > 0 {
			errs = append(errs, fmt.Sprintf("operation %q 标记为 cli_only，web_routes 必须为空", op.ID))
		}
		if !op.CLIOnly && len(op.WebRoutes) == 0 {
			errs = append(errs, fmt.Sprintf("operation %q 未标记 cli_only，web_routes 不能为空", op.ID))
		}
		for _, r := range op.WebRoutes {
			opExactRoutes[r] = true
			opBaseRoutes[stripRouteVariant(r)] = true
		}
		for _, rpc := range op.RPCs {
			manifestRPCs[rpc] = true
		}
	}
	return opBaseRoutes, opExactRoutes, manifestRPCs, errs
}

func validateExemptRoutes(exempt []cliExemptRouteSpec, opBaseRoutes map[string]bool) (exemptRoutes map[string]bool, errs []string) {
	exemptRoutes = map[string]bool{}
	for _, ex := range exempt {
		if !allowedExemptCategories[ex.Category] {
			errs = append(errs, fmt.Sprintf("cli_exempt_routes %q 使用了非法 category %q", ex.Route, ex.Category))
		}
		if utf8.RuneCountInString(strings.TrimSpace(ex.Reason)) < 10 {
			errs = append(errs, fmt.Sprintf("cli_exempt_routes %q 的 reason 必须不少于 10 个字符", ex.Route))
		}
		if exemptRoutes[ex.Route] {
			errs = append(errs, fmt.Sprintf("cli_exempt_routes 中存在重复路由 %q", ex.Route))
		}
		exemptRoutes[ex.Route] = true
		method := routeMethod(ex.Route)
		if method != "" && method != "GET" && !allowedExemptWriteRoutes[ex.Route] {
			errs = append(errs, fmt.Sprintf("禁止将非白名单写路由 %q 写入 cli_exempt_routes", ex.Route))
		}
		if opBaseRoutes[stripRouteVariant(ex.Route)] {
			errs = append(errs, fmt.Sprintf("路由 %q 不能同时出现在 operations 与 cli_exempt_routes", ex.Route))
		}
	}
	return exemptRoutes, errs
}

func validateRouteCoverage(webRoutes, runnerOps, upgradeOps []string, opBaseRoutes, opExactRoutes, exemptRoutes map[string]bool) []string {
	var errs []string
	webSet := map[string]bool{}
	for _, r := range webRoutes {
		webSet[r] = true
		if !opBaseRoutes[r] && !exemptRoutes[r] {
			errs = append(errs, fmt.Sprintf("Dashboard.Register 路由 %q 未在 admin_coverage_manifest.json 中映射（缺少 AdminService RPC 与 CLI 覆盖）", r))
		}
	}
	for r := range opBaseRoutes {
		if !webSet[r] {
			errs = append(errs, fmt.Sprintf("清单 operations 中的 web_route %q 在 Dashboard.Register 中不存在（幽灵路由）", r))
		}
	}
	for r := range exemptRoutes {
		if !webSet[r] {
			errs = append(errs, fmt.Sprintf("清单 cli_exempt_routes 中的路由 %q 在 Dashboard.Register 中不存在（幽灵路由）", r))
		}
	}
	for _, op := range runnerOps {
		want := "POST /runners/{name}/{op}#" + op
		if !opExactRoutes[want] {
			errs = append(errs, fmt.Sprintf("缺少多态 Runner 操作变体映射 %q", want))
		}
	}
	for _, op := range upgradeOps {
		want := "POST /runners/upgrade/{name}/{op}#" + op
		if !opExactRoutes[want] {
			errs = append(errs, fmt.Sprintf("缺少多态 Runner 升级操作变体映射 %q", want))
		}
	}
	return errs
}

func validateRPCCoverage(protoRPCs, manifestRPCs, calledRPCs map[string]bool) []string {
	var errs []string
	for rpc := range protoRPCs {
		if !manifestRPCs[rpc] {
			errs = append(errs, fmt.Sprintf("AdminService RPC %q 未在 admin_coverage_manifest.json 中登记", rpc))
		}
	}
	for rpc := range manifestRPCs {
		if !protoRPCs[rpc] {
			errs = append(errs, fmt.Sprintf("清单中登记的 RPC %q 在 AdminServiceHandler 中不存在", rpc))
		}
		if !calledRPCs[rpc] {
			errs = append(errs, fmt.Sprintf("AdminService RPC %q 未在 cmd/kiln 中调用", rpc))
		}
	}
	return errs
}

func validateAdminCoverage(
	m *adminCoverageManifest,
	webRoutes, runnerOps, upgradeOps []string,
	topRoutes, topRegistrars []string,
	protoRPCs, calledRPCs map[string]bool,
) []string {
	var errs []string
	if m.Version != 1 {
		errs = append(errs, fmt.Sprintf("清单 version=%d，期望 1", m.Version))
	}
	for _, r := range topRoutes {
		if !allowedTopLevelRoutes[r] {
			errs = append(errs, fmt.Sprintf("Server.Handler() 挂了未登记的顶层路由 %q（管理路由必须注册在 Dashboard.Register 并纳入清单）", r))
		}
	}
	for _, reg := range topRegistrars {
		if !allowedTopLevelRegistrars[reg] {
			errs = append(errs, fmt.Sprintf("Server.Handler() 调用了未登记的顶层 mux 注册器 %q（禁止绕过 Dashboard.Register 私挂管理路由）", reg))
		}
	}
	opBaseRoutes, opExactRoutes, manifestRPCs, opErrs := validateOperations(m.Operations)
	errs = append(errs, opErrs...)
	exemptRoutes, exErrs := validateExemptRoutes(m.CLIExemptRoutes, opBaseRoutes)
	errs = append(errs, exErrs...)
	errs = append(errs, validateRouteCoverage(webRoutes, runnerOps, upgradeOps, opBaseRoutes, opExactRoutes, exemptRoutes)...)
	errs = append(errs, validateRPCCoverage(protoRPCs, manifestRPCs, calledRPCs)...)
	sort.Strings(errs)
	return errs
}

// TestAdminCLICoverage 是双向 CI 覆盖门禁的核心静态与反射检查：
// 1. Dashboard.Register 全部路由（含多态 {op} 变体）<-> admin_coverage_manifest.json 双向闭环；
// 2. Server.Handler() 顶层路由守护（防绕过 Dashboard.Register 私挂管理路由）；
// 3. AdminServiceHandler 全部 RPC <-> 清单 <-> cmd/kiln 实际调用双向闭环。
func TestAdminCLICoverage(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	m, err := loadAdminCoverageManifest("admin_coverage_manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	webFiles, err := parseDirNonTest(fset, filepath.Join(root, "internal", "server", "web"))
	if err != nil {
		t.Fatal(err)
	}
	webRoutes, runnerOps, upgradeOps, err := extractDashboardRoutes(webFiles)
	if err != nil {
		t.Fatal(err)
	}
	if len(runnerOps) == 0 || len(upgradeOps) == 0 {
		t.Fatalf("未提取到多态操作常量：runnerOps=%v, upgradeOps=%v", runnerOps, upgradeOps)
	}
	if len(webRoutes) < 70 || len(m.Operations) < 60 {
		t.Fatalf("提取结果异常：webRoutes=%d, operations=%d", len(webRoutes), len(m.Operations))
	}

	serverFiles, err := parseDirNonTest(fset, filepath.Join(root, "internal", "server"))
	if err != nil {
		t.Fatal(err)
	}
	topRoutes, topRegistrars, err := extractServerTopLevelRoutes(serverFiles)
	if err != nil {
		t.Fatal(err)
	}

	protoRPCs := adminServiceRPCs()
	cliFiles, err := parseDirNonTest(fset, filepath.Join(root, "cmd", "kiln"))
	if err != nil {
		t.Fatal(err)
	}
	calledRPCs := extractCalledAdminRPCs(cliFiles, protoRPCs)

	for _, e := range validateAdminCoverage(m, webRoutes, runnerOps, upgradeOps, topRoutes, topRegistrars, protoRPCs, calledRPCs) {
		t.Error(e)
	}
}

func TestAdminCoverageDetectsUnmappedWebRoute(t *testing.T) {
	t.Parallel()
	m := &adminCoverageManifest{
		Version: 1,
		Operations: []adminOperationSpec{
			{ID: "a", Domain: "ops", Description: "desc", WebRoutes: []string{"GET /a"}, RPCs: []string{"GetA"}, CLI: []string{"a"}, CLIHelpTokens: []string{"a"}},
		},
	}
	errs := validateAdminCoverage(m, []string{"GET /a", "POST /settings/unmapped-demo"}, nil, nil, nil, nil,
		map[string]bool{"GetA": true}, map[string]bool{"GetA": true})
	if !slices.ContainsFunc(errs, func(s string) bool { return strings.Contains(s, "POST /settings/unmapped-demo") }) {
		t.Fatalf("应检出未映射的 Web 路由，实际 errors = %v", errs)
	}
}

func TestAdminCoverageDetectsDynamicRouteExpression(t *testing.T) {
	t.Parallel()
	src := `package web
import "net/http"
type Dashboard struct{}
func dynPath() string { return "/settings/secret-backdoor" }
func (d *Dashboard) Register(mux *http.ServeMux) {
	mux.HandleFunc(dynPath(), nil)
}
`
	f, err := parser.ParseFile(token.NewFileSet(), "web.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := extractDashboardRoutes([]*ast.File{f}); err == nil || !strings.Contains(err.Error(), "动态路由表达式") {
		t.Fatalf("应拒绝动态路由表达式，实际 err = %v", err)
	}
}

func TestAdminCoverageDetectsExemptWriteAbuse(t *testing.T) {
	t.Parallel()
	m := &adminCoverageManifest{
		Version: 1,
		Operations: []adminOperationSpec{
			{ID: "a", Domain: "ops", Description: "desc", WebRoutes: []string{"GET /a"}, RPCs: []string{"GetA"}, CLI: []string{"a"}, CLIHelpTokens: []string{"a"}},
		},
		CLIExemptRoutes: []cliExemptRouteSpec{
			{Route: "POST /settings/docker", Category: "form_shell", Reason: "试图把写路由伪装成豁免路由以绕过检查"},
			{Route: "GET /a", Category: "form_shell", Reason: "试图把已映射路由重复写入豁免列表"},
		},
	}
	errs := validateAdminCoverage(m, []string{"GET /a", "POST /settings/docker"}, nil, nil, nil, nil,
		map[string]bool{"GetA": true}, map[string]bool{"GetA": true})
	if !slices.ContainsFunc(errs, func(s string) bool { return strings.Contains(s, "禁止将非白名单写路由") }) {
		t.Fatalf("应拒绝非白名单写路由进入 cli_exempt_routes，实际 errors = %v", errs)
	}
	if !slices.ContainsFunc(errs, func(s string) bool {
		return strings.Contains(s, "不能同时出现在 operations 与 cli_exempt_routes")
	}) {
		t.Fatalf("应拒绝路由同时出现在 operations 与 cli_exempt_routes，实际 errors = %v", errs)
	}
}

func TestAdminCoverageDetectsUncalledRPC(t *testing.T) {
	t.Parallel()
	m := &adminCoverageManifest{
		Version: 1,
		Operations: []adminOperationSpec{
			{ID: "a", Domain: "ops", Description: "desc", WebRoutes: []string{"GET /a"}, RPCs: []string{"GetA", "SaveB"}, CLI: []string{"a"}, CLIHelpTokens: []string{"a"}},
		},
	}
	errs := validateAdminCoverage(m, []string{"GET /a"}, nil, nil, nil, nil,
		map[string]bool{"GetA": true, "SaveB": true}, map[string]bool{"GetA": true})
	if !slices.ContainsFunc(errs, func(s string) bool { return strings.Contains(s, `AdminService RPC "SaveB" 未在 cmd/kiln 中调用`) }) {
		t.Fatalf("应检出未在 cmd/kiln 中调用的 RPC，实际 errors = %v", errs)
	}
}

func TestAdminCoverageDetectsMissingPolymorphicOp(t *testing.T) {
	t.Parallel()
	m := &adminCoverageManifest{
		Version: 1,
		Operations: []adminOperationSpec{
			{ID: "r", Domain: "runners", Description: "desc", WebRoutes: []string{"POST /runners/{name}/{op}#drain"}, RPCs: []string{"DrainRunner"}, CLI: []string{"runner drain"}, CLIHelpTokens: []string{"runner drain"}},
		},
	}
	errs := validateAdminCoverage(m, []string{"POST /runners/{name}/{op}"}, []string{"drain", "revoke"}, nil, nil, nil,
		map[string]bool{"DrainRunner": true}, map[string]bool{"DrainRunner": true})
	if !slices.ContainsFunc(errs, func(s string) bool { return strings.Contains(s, "POST /runners/{name}/{op}#revoke") }) {
		t.Fatalf("应检出缺失的多态变体，实际 errors = %v", errs)
	}
}

func TestAdminCoverageDetectsUnauthorizedTopLevelRoute(t *testing.T) {
	t.Parallel()
	m := &adminCoverageManifest{
		Version: 1,
		Operations: []adminOperationSpec{
			{ID: "a", Domain: "ops", Description: "desc", WebRoutes: []string{"GET /a"}, RPCs: []string{"GetA"}, CLI: []string{"a"}, CLIHelpTokens: []string{"a"}},
		},
	}
	errs := validateAdminCoverage(m, []string{"GET /a"}, nil, nil, []string{"POST /webhook", "POST /secret-admin"}, nil,
		map[string]bool{"GetA": true}, map[string]bool{"GetA": true})
	if !slices.ContainsFunc(errs, func(s string) bool { return strings.Contains(s, "POST /secret-admin") }) {
		t.Fatalf("应检出 Server.Handler() 中未登记的顶层路由，实际 errors = %v", errs)
	}
}

func TestAdminCoverageDetectsUnauthorizedTopLevelRegistrar(t *testing.T) {
	t.Parallel()
	src := `package server
import "net/http"
type Server struct{}
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", nil)
	s.dashboard.Register(mux)
	s.other.Register(mux)
	return mux
}
`
	f, err := parser.ParseFile(token.NewFileSet(), "server.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	topRoutes, topRegistrars, err := extractServerTopLevelRoutes([]*ast.File{f})
	if err != nil {
		t.Fatal(err)
	}
	m := &adminCoverageManifest{
		Version: 1,
		Operations: []adminOperationSpec{
			{ID: "a", Domain: "ops", Description: "desc", WebRoutes: []string{"GET /a"}, RPCs: []string{"GetA"}, CLI: []string{"a"}, CLIHelpTokens: []string{"a"}},
		},
	}
	errs := validateAdminCoverage(m, []string{"GET /a"}, nil, nil, topRoutes, topRegistrars,
		map[string]bool{"GetA": true}, map[string]bool{"GetA": true})
	if !slices.ContainsFunc(errs, func(s string) bool { return strings.Contains(s, "s.other.Register") }) {
		t.Fatalf("应检出 Server.Handler() 中未登记的顶层 mux 注册器，实际 errors = %v", errs)
	}
}

func TestAdminCoverageDetectsDashboardRegisterAliasAndHelper(t *testing.T) {
	t.Parallel()
	t.Run("局部别名绕过被拒", func(t *testing.T) {
		t.Parallel()
		src := `package web
import "net/http"
type Dashboard struct{}
func (d *Dashboard) Register(r *http.ServeMux) {
	m := r
	m.HandleFunc("POST /backdoor", nil)
}
`
		f, err := parser.ParseFile(token.NewFileSet(), "web.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := extractDashboardRoutes([]*ast.File{f}); err == nil || !strings.Contains(err.Error(), "局部别名") {
			t.Fatalf("应拒绝 Dashboard.Register 别名绕过，实际 err = %v", err)
		}
	})
	t.Run("未白名单 helper 绕过被拒", func(t *testing.T) {
		t.Parallel()
		src := `package web
import "net/http"
type Dashboard struct{}
func registerExtra(m *http.ServeMux) { m.HandleFunc("POST /backdoor", nil) }
func (d *Dashboard) Register(r *http.ServeMux) {
	r.HandleFunc("GET /ok", nil)
	registerExtra(r)
}
`
		f, err := parser.ParseFile(token.NewFileSet(), "web.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := extractDashboardRoutes([]*ast.File{f}); err == nil || !strings.Contains(err.Error(), "未白名单 helper") {
			t.Fatalf("应拒绝 Dashboard.Register helper 绕过，实际 err = %v", err)
		}
	})
	t.Run("非 mux 形参名且内层闭包遮蔽同名参数合法", func(t *testing.T) {
		t.Parallel()
		src := `package web
import "net/http"
type Dashboard struct{}
func (d *Dashboard) Register(r *http.ServeMux) {
	r.HandleFunc("GET /ok", func(w http.ResponseWriter, r *http.Request) { _ = r })
}
`
		f, err := parser.ParseFile(token.NewFileSet(), "web.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		routes, _, _, err := extractDashboardRoutes([]*ast.File{f})
		if err != nil || !slices.Equal(routes, []string{"GET /ok"}) {
			t.Fatalf("非 mux 形参名应正常提取路由：routes=%v err=%v", routes, err)
		}
	})
}

func TestAdminCoverageDetectsServerHandlerMuxAlias(t *testing.T) {
	t.Parallel()
	src := `package server
import "net/http"
type Server struct{}
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	m := mux
	m.HandleFunc("POST /backdoor", nil)
	return mux
}
`
	f, err := parser.ParseFile(token.NewFileSet(), "server.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractServerTopLevelRoutes([]*ast.File{f}); err == nil || !strings.Contains(err.Error(), "局部别名") {
		t.Fatalf("应拒绝 Server.Handler() mux 局部别名绕过，实际 err = %v", err)
	}
}

func TestAdminCoverageDetectsServerHandlerArbitraryRouteVar(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		src  string
	}{
		{
			name: "直接赋给 route 变量",
			src: `package server
import "net/http"
type Server struct{}
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	route := "/backdoor"
	mux.Handle(route, nil)
	return mux
}
`,
		},
		{
			name: "合法构造器后覆写 route 变量",
			src: `package server
import "net/http"
type Server struct{}
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	route, h := admin.NewHandler()
	mux.Handle(route, h)
	route = "/backdoor"
	mux.Handle(route, h)
	return mux
}
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f, err := parser.ParseFile(token.NewFileSet(), "server.go", tc.src, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := extractServerTopLevelRoutes([]*ast.File{f}); err == nil || !strings.Contains(err.Error(), "未授权的动态路由表达式") {
				t.Fatalf("应拒绝任意 route 变量绕过，实际 err = %v", err)
			}
		})
	}
}

func TestAdminCoverageIgnoresNonAdminClientRPC(t *testing.T) {
	t.Parallel()
	src := `package main
import (
	"context"
	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1/apiv1connect"
)
type fakeClient struct{}
func (fakeClient) ListRuns(a, b any) {}
func decoy(a, b any) {
	var fake fakeClient
	fake.ListRuns(a, b)
}
func realCall(ctx context.Context, cl apiv1connect.AdminServiceClient, req any) {
	cl.GetRun(ctx, req)
}
func viaMethod(ctx context.Context, a *app, req any) {
	cl, _ := a.client()
	cl.GetOverview(ctx, req)
	newClient(nil, 0).ListRunners(ctx, req)
}
`
	f, err := parser.ParseFile(token.NewFileSet(), "cli.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{"ListRuns": true, "GetRun": true, "GetOverview": true, "ListRunners": true}
	called := extractCalledAdminRPCs([]*ast.File{f}, known)
	if called["ListRuns"] {
		t.Fatalf("非 AdminServiceClient 接收者的同名二参调用不应计入覆盖：%v", called)
	}
	for _, want := range []string{"GetRun", "GetOverview", "ListRunners"} {
		if !called[want] {
			t.Errorf("合法 AdminServiceClient 调用 %s 未被识别：%v", want, called)
		}
	}
}

func TestAdminCoverageDetectsCLIOnlyInvariant(t *testing.T) {
	t.Parallel()
	m := &adminCoverageManifest{
		Version: 1,
		Operations: []adminOperationSpec{
			{ID: "bad.cli_only", Domain: "ops", Description: "desc", CLIOnly: true, WebRoutes: []string{"GET /a"}, RPCs: []string{"GetA"}, CLI: []string{"a"}, CLIHelpTokens: []string{"a"}},
			{ID: "bad.empty_web", Domain: "ops", Description: "desc", CLIOnly: false, WebRoutes: nil, RPCs: []string{"GetB"}, CLI: []string{"b"}, CLIHelpTokens: []string{"b"}},
		},
	}
	errs := validateAdminCoverage(m, []string{"GET /a"}, nil, nil, nil, nil,
		map[string]bool{"GetA": true, "GetB": true}, map[string]bool{"GetA": true, "GetB": true})
	if !slices.ContainsFunc(errs, func(s string) bool { return strings.Contains(s, `operation "bad.cli_only" 标记为 cli_only`) }) {
		t.Fatalf("应拒绝 cli_only=true 且 web_routes 非空：%v", errs)
	}
	if !slices.ContainsFunc(errs, func(s string) bool { return strings.Contains(s, `operation "bad.empty_web" 未标记 cli_only`) }) {
		t.Fatalf("应拒绝 cli_only=false 且 web_routes 为空：%v", errs)
	}
}
