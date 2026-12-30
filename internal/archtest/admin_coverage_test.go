package archtest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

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
