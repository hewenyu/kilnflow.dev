package archtest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// 领域（PLAN #30.3）。
type domain string

const (
	// shared 是共用的机制（Runner 身份、outbox 投递、日志、通知、仓库等共用表），不依赖任何领域。
	shared domain = "共用"
	ci     domain = "CI"
	merge  domain = "合并"
	// assembly 是组装层与展示层（server、ingest、web、admin、CLI），可以依赖全部领域。
	assembly domain = "组装"
	// lib 是不含领域判断的库（GitHub 客户端、CAS、发布协议等），不依赖任何领域。
	lib domain = "库"
)

// modulePrefix 是本模块的导入路径前缀。
const modulePrefix = "github.com/hewenyu/kilnflow.dev/"

// serverRoot 是组装层的包；它的子包各有归类，所以只按完整路径匹配。
const serverRoot = "internal/server"

// domains 按包路径前缀（相对模块根）归类，最长的前缀优先。没有归类的包让 TestDependencies 失败（新包要先归类）。
var domains = map[string]domain{
	// 共用
	"internal/server/auth":       shared,
	"internal/server/oidc":       shared,
	"internal/server/upgradectl": shared,
	"internal/server/logstore":   shared,
	"internal/server/notify":     shared,
	"internal/server/outbox":     shared,
	"internal/server/store":      shared,
	"internal/server/repodir":    shared,
	"internal/server/checkrun":   shared,
	"internal/server/gitread":    shared,
	"internal/server/gitcred":    shared,
	"internal/upgrade":           shared,
	// CI
	"internal/server/ci": ci,
	"internal/runnerkit": ci,
	"internal/workflow":  ci,
	"internal/expr":      ci,
	"internal/actionkey": ci,
	"internal/runner":    ci,
	"cmd/kiln-runner":    ci,
	// 合并
	"internal/server/mergequeue": merge,
	"internal/server/autotag":    merge,
	"internal/server/mqevents":   merge,
	"internal/mergecfg":          merge,
	// 组装与展示
	serverRoot:               assembly,
	"internal/server/ingest": assembly,
	"internal/server/web":    assembly,
	"internal/server/admin":  assembly,
	"internal/archtest":      assembly,
	"cmd/kiln":               assembly,
	"cmd/kiln-server":        assembly,
	// 库
	"gen":                 lib,
	"migrations":          lib,
	"internal/buildinfo":  lib,
	"internal/bytesize":   lib,
	"internal/cas":        lib,
	"internal/cloud":      lib,
	"internal/db":         lib,
	"internal/endpoint":   lib,
	"internal/fakegithub": lib,
	"internal/fakenpm":    lib,
	"internal/fakeupload": lib,
	"internal/forge":      lib,
	"internal/github":     lib,
	"internal/gitref":     lib,
	"internal/gittest":    lib,
	"internal/httpretry":  lib,
	"internal/logging":    lib,
	"internal/npm":        lib,
	"internal/oci":        lib,
	"internal/pgtest":     lib,
	"internal/randtoken":  lib,
	"internal/redact":     lib,
	"internal/release":    lib,
	"internal/rpcerr":     lib,
	"internal/secretbox":  lib,
	"internal/semver":     lib,
	"internal/shorten":    lib,
	"internal/toolchain":  lib,
	"internal/upload":     lib,
}

// allowed 是每个领域可以依赖的领域（PLAN #30.3：CI 与合并互不依赖，共用不依赖任何领域，合并只依赖接口）。
var allowed = map[domain][]domain{
	shared:   {shared, lib},
	lib:      {lib},
	ci:       {ci, shared, lib},
	merge:    {merge, shared, lib},
	assembly: {assembly, ci, merge, shared, lib},
}

// classify 返回包 path（相对模块根）的领域；没有归类时 ok 为 false。
func classify(path string) (domain, bool) {
	best := ""
	for prefix := range domains {
		match := path == prefix || (prefix != serverRoot && strings.HasPrefix(path, prefix+"/"))
		if match && len(prefix) > len(best) {
			best = prefix
		}
	}
	if best == "" {
		return "", false
	}
	return domains[best], true
}

// pkg 是 go list 输出的一个包。
type pkg struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	Deps       []string
}

var archTargets = []struct{ os, arch string }{
	{"darwin", "arm64"},
	{"darwin", "amd64"},
	{"linux", "arm64"},
	{"linux", "amd64"},
	{"windows", "amd64"},
	{"windows", "arm64"},
}

func listPackages(t *testing.T) []pkg {
	t.Helper()
	merged := map[string]*pkg{}
	for _, tgt := range archTargets {
		cmd := exec.CommandContext(t.Context(), "go", "list", "-json=ImportPath,Dir,GoFiles,Deps", modulePrefix+"...")
		cmd.Env = append(os.Environ(), "GOOS="+tgt.os, "GOARCH="+tgt.arch)
		out, err := cmd.Output()
		if err != nil {
			if ee, ok := errors.AsType[*exec.ExitError](err); ok {
				t.Fatalf("go list（%s/%s）：%v\n%s", tgt.os, tgt.arch, err, ee.Stderr)
			}
			t.Fatalf("go list（%s/%s）：%v", tgt.os, tgt.arch, err)
		}
		dec := json.NewDecoder(bytes.NewReader(out))
		for {
			var p pkg
			if err := dec.Decode(&p); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			cur, ok := merged[p.ImportPath]
			if !ok {
				cp := p
				cp.GoFiles = slices.Clone(p.GoFiles)
				cp.Deps = slices.Clone(p.Deps)
				merged[p.ImportPath] = &cp
				continue
			}
			cur.GoFiles = mergeSortedUnique(cur.GoFiles, p.GoFiles)
			cur.Deps = mergeSortedUnique(cur.Deps, p.Deps)
		}
	}
	if len(merged) == 0 {
		t.Fatal("go list 没有列出任何包")
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pkgs := make([]pkg, 0, len(keys))
	for _, k := range keys {
		pkgs = append(pkgs, *merged[k])
	}
	return pkgs
}

func mergeSortedUnique(base, extra []string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	for _, s := range base {
		seen[s] = struct{}{}
	}
	for _, s := range extra {
		seen[s] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// depViolations 返回违反依赖规则的依赖（"包 → 依赖（领域）"），以及没有归类的包。graph 的键和值都是相对模块根的路径。
func depViolations(graph map[string][]string) (violations, unclassified []string) {
	seen := map[string]bool{}
	for p, deps := range graph {
		from, ok := classify(p)
		if !ok {
			if !seen[p] {
				seen[p] = true
				unclassified = append(unclassified, p)
			}
			continue
		}
		for _, d := range deps {
			to, ok := classify(d)
			if !ok {
				if !seen[d] {
					seen[d] = true
					unclassified = append(unclassified, d)
				}
				continue
			}
			if !slices.Contains(allowed[from], to) {
				violations = append(violations, fmt.Sprintf("%s（%s）→ %s（%s）", p, from, d, to))
			}
		}
	}
	sort.Strings(violations)
	sort.Strings(unclassified)
	return violations, unclassified
}

// TestDependencies：领域之间没有直接或传递依赖（go list 的 Deps 是传递依赖）。
func TestDependencies(t *testing.T) {
	t.Parallel()
	graph := map[string][]string{}
	for _, p := range listPackages(t) {
		var deps []string
		for _, d := range p.Deps {
			if rel, ok := strings.CutPrefix(d, modulePrefix); ok {
				deps = append(deps, rel)
			}
		}
		graph[strings.TrimPrefix(p.ImportPath, modulePrefix)] = deps
	}
	violations, unclassified := depViolations(graph)
	for _, u := range unclassified {
		t.Errorf("包 %s 没有归类：在 archtest_test.go 的 domains 中加上它的领域", u)
	}
	for _, v := range violations {
		t.Errorf("越界的依赖：%s", v)
	}
}

// TestDepViolationsDetects：检查本身能发现越界（直接和传递依赖都在 Deps 中）、能发现没有归类的包。
func TestDepViolationsDetects(t *testing.T) {
	t.Parallel()
	graph := map[string][]string{
		"internal/server/ci/engine":  {"internal/server/store", "internal/server/mergequeue"},
		"internal/server/mergequeue": {"internal/server/ci/cistore", "internal/workflow"},
		"internal/server/outbox":     {"internal/server/mqevents"},
		"internal/server/ingest":     {"internal/server/ci/planner", "internal/server/mergequeue"},
		"internal/server/newpkg":     {},
		"internal/server/ci/cistore": {"internal/server/store"},
		"internal/server/store":      {"internal/shorten"},
		"internal/shorten":           {},
		"internal/workflow":          {"internal/expr"},
		"internal/expr":              {"internal/shorten"},
		"internal/server/mqevents":   {"internal/server/outbox"},
		"internal/server/ci/planner": {"internal/workflow"},
	}
	violations, unclassified := depViolations(graph)
	want := []string{
		"internal/server/ci/engine（CI）→ internal/server/mergequeue（合并）",
		"internal/server/mergequeue（合并）→ internal/server/ci/cistore（CI）",
		"internal/server/mergequeue（合并）→ internal/workflow（CI）",
		"internal/server/outbox（共用）→ internal/server/mqevents（合并）",
	}
	if !slices.Equal(violations, want) {
		t.Errorf("越界 = %q\n期望 %q", violations, want)
	}
	if !slices.Equal(unclassified, []string{"internal/server/newpkg"}) {
		t.Errorf("没有归类 = %q", unclassified)
	}
}

// protocolFree 是不能依赖任何 Runner 协议、生成代码、自研云驱动和云 SDK 的包前缀（含子包与传递依赖，PLAN #32.4、I8）：
// CI 调度核心与触发方无关，Native 的 runner.v1、自研 internal/cloud 及第三方云 SDK 都只出现在触发方。
var protocolFree = map[string][]string{
	"internal/server/ci/scheduler": {
		modulePrefix + "gen/",
		modulePrefix + "internal/cloud",
		"connectrpc.com/",
		"cloud.google.com/",
		"google.golang.org/api/",
		"google.golang.org/protobuf/",
	},
}

func matchesPkgPrefix(path, prefix string) bool {
	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(path, prefix)
	}
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// protocolViolations 返回 protocolFree 中的包（含子包）违反规则的依赖（"包 → 依赖"）。deps 的键是相对模块根的包路径，值是完整的导入路径。
func protocolViolations(deps map[string][]string) []string {
	var out []string
	for pkgPath, pkgDeps := range deps {
		for prefix, banned := range protocolFree {
			if !matchesPkgPrefix(pkgPath, prefix) {
				continue
			}
			for _, d := range pkgDeps {
				for _, b := range banned {
					if matchesPkgPrefix(d, b) {
						out = append(out, fmt.Sprintf("%s → %s", pkgPath, d))
						break
					}
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// TestProtocolFree：CI 调度核心（含子包）不依赖任何 Runner 协议或云驱动（直接或传递）。
func TestProtocolFree(t *testing.T) {
	t.Parallel()
	deps := map[string][]string{}
	for _, p := range listPackages(t) {
		deps[strings.TrimPrefix(p.ImportPath, modulePrefix)] = p.Deps
	}
	for prefix := range protocolFree {
		found := false
		for pkgPath := range deps {
			if matchesPkgPrefix(pkgPath, prefix) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("protocolFree 中的包前缀 %s 未匹配任何包", prefix)
		}
	}
	for _, v := range protocolViolations(deps) {
		t.Errorf("调度核心依赖了协议或云驱动：%s", v)
	}
}

// TestProtocolViolationsDetects：检查本身能发现调度核心及其子包 import 协议包或云驱动（直接或传递），不误报同前缀其他包。
func TestProtocolViolationsDetects(t *testing.T) {
	t.Parallel()
	deps := map[string][]string{
		"internal/server/ci/scheduler": {
			modulePrefix + "internal/server/store",
			modulePrefix + "gen/go/kiln/runner/v1",
			modulePrefix + "gen/go/kiln/api/v1",
			modulePrefix + "internal/cloud/gcp",
			"context",
		},
		"internal/server/ci/scheduler/sub": {
			"connectrpc.com/connect",
			modulePrefix + "internal/cloud",
		},
		"internal/server/ci/schedulerx": {
			modulePrefix + "internal/cloud/gcp",
		},
		"internal/server/ci/runnerapi": {modulePrefix + "gen/go/kiln/runner/v1"},
	}
	got := protocolViolations(deps)
	want := []string{
		"internal/server/ci/scheduler → " + modulePrefix + "gen/go/kiln/api/v1",
		"internal/server/ci/scheduler → " + modulePrefix + "gen/go/kiln/runner/v1",
		"internal/server/ci/scheduler → " + modulePrefix + "internal/cloud/gcp",
		"internal/server/ci/scheduler/sub → connectrpc.com/connect",
		"internal/server/ci/scheduler/sub → " + modulePrefix + "internal/cloud",
	}
	if !slices.Equal(got, want) {
		t.Errorf("违规 = %q\n期望 %q", got, want)
	}
}

// tables 是每张表所属的领域。迁移中新建的表要先在这里归类（TestTablesClassified）。
var tables = map[string]domain{
	// 共用
	"admin_binding": shared, "audit_log": shared, "auth_nonces": shared, "blobs": shared,
	"enrollment_tokens": shared, "environments": shared, "events": shared, "installations": shared, "kv": shared,
	"npm_accounts": shared, "oidc_signing_keys": shared, "outbox": shared, "ref_heads": shared, "repos": shared, "runner_upgrade_requests": shared,
	"runners": shared, "secrets": shared, "variables": shared,
	// CI
	"action_cache": ci, "attempts": ci, "ci_runners": ci, "cloud_cache_disks": ci, "cloud_instances": ci, "cloud_providers": ci,
	"cloud_templates": ci, "cloud_usage_monthly": ci, "cloud_zone_health": ci, "image_publishes": ci, "jobs": ci, "release_targets": ci,
	"releases": ci, "run_reruns": ci, "runner_cache_purges": ci, "runs": ci,
	// 合并
	"auto_tag_candidates": merge, "auto_tags": merge, "merge_auto_candidates": merge, "merge_queue": merge, "pr_plans": merge,
}

var (
	sqlBlockComment = regexp.MustCompile(`/\*[\s\S]*?\*/`)
	sqlLineComment  = regexp.MustCompile(`--[^\n]*`)
	// tableRef 匹配 SQL 中引用表的位置（FROM、JOIN、INTO、UPDATE、DELETE FROM、TABLE 之后，支持可选 ONLY、schema 前缀与双引号表名）。
	tableRef          = regexp.MustCompile(`(?i)\b(?:from|join|into|update|table)\s+(?:only\s+)?(?:(?:"[a-z_][a-z0-9_]*"|[a-z_][a-z0-9_]*)\s*\.\s*)?"?([a-z_][a-z0-9_]*)"?`)
	fromKeyword       = regexp.MustCompile(`(?i)\bfrom\s+`)
	sqlClauseStop     = regexp.MustCompile(`(?i)\b(?:where|join|left|right|inner|outer|full|cross|natural|on|using|group|order|having|limit|offset|union|intersect|except|for|returning|set|values|window)\b`)
	leadingTableIdent = regexp.MustCompile(`(?i)^\s*(?:only\s+)?(?:(?:"[a-z_][a-z0-9_]*"|[a-z_][a-z0-9_]*)\s*\.\s*)?"?([a-z_][a-z0-9_]*)"?`)
)

func isSQLIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func scanFromCommaTables(s string, add func(string)) {
	for _, loc := range fromKeyword.FindAllStringIndex(s, -1) {
		depth := 0
		for i := loc[1]; i < len(s); i++ {
			switch s[i] {
			case '(':
				depth++
				continue
			case ')':
				if depth == 0 {
					i = len(s)
					continue
				}
				depth--
				continue
			}
			if depth > 0 {
				continue
			}
			if s[i] == ';' {
				break
			}
			if s[i] == ',' {
				if m := leadingTableIdent.FindStringSubmatch(s[i+1:]); m != nil {
					add(m[1])
				}
				continue
			}
			if (i == loc[1] || !isSQLIdentChar(s[i-1])) && isSQLIdentChar(s[i]) {
				if stop := sqlClauseStop.FindStringIndex(s[i:]); stop != nil && stop[0] == 0 {
					break
				}
			}
		}
	}
}

// sqlTables 返回 Go 源文件 src 的字符串常量中引用的已知表。
func sqlTables(fset *token.FileSet, name string, src any) (map[string]bool, error) {
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	add := func(raw string) {
		tbl := strings.ToLower(raw)
		if _, known := tables[tbl]; known {
			out[tbl] = true
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		s, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		cleaned := sqlLineComment.ReplaceAllString(sqlBlockComment.ReplaceAllString(s, " "), "\n")
		for _, m := range tableRef.FindAllStringSubmatch(cleaned, -1) {
			add(m[1])
		}
		scanFromCommaTables(cleaned, add)
		return true
	})
	return out, nil
}

// TestTableOwnership：CI 和合并互不访问对方的表，合并的包只出现合并和共用的表，共用的包只出现共用的表
// （PLAN #30.3）。组装层不限。只扫描非测试文件。
func TestTableOwnership(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	for _, p := range listPackages(t) {
		rel := strings.TrimPrefix(p.ImportPath, modulePrefix)
		from, ok := classify(rel)
		if !ok || from == assembly {
			continue // 没有归类的包由 TestDependencies 报告
		}
		for _, f := range p.GoFiles {
			refs, err := sqlTables(fset, filepath.Join(p.Dir, f), nil)
			if err != nil {
				t.Fatal(err)
			}
			for tbl := range refs {
				if to := tables[tbl]; !slices.Contains(allowed[from], to) {
					t.Errorf("%s/%s（%s）访问了 %s 的表 %s", rel, f, from, to, tbl)
				}
			}
		}
	}
}

// TestSQLTablesDetects：表的识别覆盖常见及绕过写法（schema 前缀、双引号、ONLY、逗号多表、注释与 CTE），忽略非表词。
func TestSQLTablesDetects(t *testing.T) {
	t.Parallel()
	src := "package x\n" +
		"const a = `SELECT r.id FROM runs r JOIN jobs j ON j.run_id=r.id LEFT JOIN pr_plans t ON true`\n" +
		"const b = \"INSERT INTO outbox (k) VALUES (1)\"\n" +
		"const c = `update merge_queue set x=1; DELETE FROM auto_tags; ALTER TABLE ci_runners ADD x int`\n" +
		"const d = \"来自 from main 的说明，from unknown_table\"\n" +
		"const e = `WITH q AS (SELECT * FROM ONLY \"public\".\"auto_tag_candidates\") SELECT * FROM (SELECT id FROM public.releases) s, \"cloud_instances\" ci, /* note */ public.cloud_providers cp WHERE s.id = ci.id`\n" +
		"const f = `UPDATE ONLY \"merge_auto_candidates\" SET pr_number=1`\n"
	got, err := sqlTables(token.NewFileSet(), "x.go", src)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range got {
		names = append(names, n)
	}
	sort.Strings(names)
	want := []string{
		"auto_tag_candidates", "auto_tags", "ci_runners", "cloud_instances", "cloud_providers",
		"jobs", "merge_auto_candidates", "merge_queue", "outbox", "pr_plans", "releases", "runs",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("识别的表 = %v，期望 %v", names, want)
	}
}

// tableDDL 匹配迁移中按顺序执行的建表和删表语句。
var tableDDL = regexp.MustCompile(`(?i)\b(CREATE|DROP)\s+TABLE\s+(?:IF\s+(?:NOT\s+)?EXISTS\s+)?([a-z_][a-z0-9_]*)`)

func applyTableDDL(live map[string]bool, sql string) {
	for _, m := range tableDDL.FindAllStringSubmatch(sql, -1) {
		name := strings.ToLower(m[2])
		if strings.EqualFold(m[1], "CREATE") {
			live[name] = true
		} else {
			delete(live, name)
		}
	}
}

func TestApplyTableDDL(t *testing.T) {
	t.Parallel()
	live := map[string]bool{}
	applyTableDDL(live, "CREATE TABLE alpha (id int); CREATE TABLE IF NOT EXISTS beta (id int); DROP TABLE alpha; CREATE TABLE alpha (id int); DROP TABLE IF EXISTS beta;")
	if !live["alpha"] || live["beta"] {
		t.Fatalf("重放结果 = %v，期望仅保留 alpha", live)
	}
}

// TestTablesClassified：按迁移顺序重放 CREATE/DROP TABLE 后，存活的每张表都已归类，归类的表都存在。
func TestTablesClassified(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob(filepath.Join("..", "..", "migrations", "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("没有找到迁移：%v", err)
	}
	slices.Sort(files)
	live := map[string]bool{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		applyTableDDL(live, string(data))
	}
	for tbl := range live {
		if _, ok := tables[tbl]; !ok {
			t.Errorf("表 %s 没有归类：在 archtest_test.go 的 tables 中加上它的领域", tbl)
		}
	}
	for tbl := range tables {
		if !live[tbl] {
			t.Errorf("归类的表 %s 在迁移中不存在或已被删除", tbl)
		}
	}
}

func collectBusinessGoFiles(root string) ([]string, error) {
	var files []string
	for _, top := range []string{"cmd", "internal"} {
		base := filepath.Join(root, top)
		err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := d.Name()
			if d.IsDir() {
				if p != base && (name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
			return nil
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	sort.Strings(files)
	return files, nil
}

func initAndUnsafeViolations(fset *token.FileSet, filename string, src any) ([]string, error) {
	f, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	if ast.IsGenerated(f) {
		return nil, nil
	}
	var out []string
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err == nil && p == "unsafe" {
			out = append(out, "导入了 unsafe")
		}
	}
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "init" {
			out = append(out, "定义了包级 init()")
		}
	}
	return out, nil
}

// TestNoGoInitOrUnsafe：业务 Go 源码（含跨平台独立包与 cgo 文件）不定义包级 init()（AGENTS.md §6），不导入 unsafe。
func TestNoGoInitOrUnsafe(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	files, err := collectBusinessGoFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("没有扫描到任何业务 Go 源码文件")
	}
	fset := token.NewFileSet()
	for _, rel := range files {
		vs, err := initAndUnsafeViolations(fset, filepath.Join(root, filepath.FromSlash(rel)), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range vs {
			t.Errorf("%s：%s", rel, v)
		}
	}
}

func TestNoGoInitOrUnsafeDetects(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "包级 init()",
			src:  "package x\nfunc init() {}\n",
			want: []string{"定义了包级 init()"},
		},
		{
			name: "直接导入 unsafe",
			src:  "package x\nimport \"unsafe\"\nvar _ = unsafe.Sizeof(0)\n",
			want: []string{"导入了 unsafe"},
		},
		{
			name: "别名导入 unsafe",
			src:  "package x\nimport u \"unsafe\"\nvar _ = u.Sizeof(0)\n",
			want: []string{"导入了 unsafe"},
		},
		{
			name: "点导入与行尾注释 unsafe",
			src:  "package x\nimport (\n\t. \"unsafe\" // 注释\n)\nvar _ = Sizeof(0)\n",
			want: []string{"导入了 unsafe"},
		},
		{
			name: "普通字符串与方法名不误报",
			src:  "package x\ntype T struct{}\nfunc (T) init() {}\nfunc review32() string {\n\treturn \"unsafe\"\n}\nconst s = `func init() {}`\n",
			want: nil,
		},
		{
			name: "生成代码跳过",
			src:  "// Code generated by protoc. DO NOT EDIT.\n\npackage x\nimport \"unsafe\"\nfunc init() {}\n",
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := initAndUnsafeViolations(token.NewFileSet(), "x.go", tc.src)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCollectBusinessGoFilesDetects(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("cmd/app/main.go", "package main\nfunc main() {}\n")
	write("internal/review32/only_darwin.go", "//go:build darwin\n\npackage review32\n\nfunc init() {}\n")
	write("internal/runner/review32.go", "package runner\n\nimport \"C\"\n\nfunc init() {}\n")
	write("internal/runner/review32_test.go", "package runner\nfunc init() {}\n")
	write("internal/runner/testdata/fixture.go", "package testdata\nfunc init() {}\n")
	write("internal/runner/gen.go", "// Code generated by mock. DO NOT EDIT.\n\npackage runner\nfunc init() {}\n")

	files, err := collectBusinessGoFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	wantFiles := []string{
		"cmd/app/main.go",
		"internal/review32/only_darwin.go",
		"internal/runner/gen.go",
		"internal/runner/review32.go",
	}
	if !slices.Equal(files, wantFiles) {
		t.Fatalf("files = %v, want %v", files, wantFiles)
	}
	fset := token.NewFileSet()
	var found []string
	for _, rel := range files {
		vs, err := initAndUnsafeViolations(fset, filepath.Join(root, filepath.FromSlash(rel)), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range vs {
			found = append(found, rel+":"+v)
		}
	}
	wantFound := []string{
		"internal/review32/only_darwin.go:定义了包级 init()",
		"internal/runner/review32.go:定义了包级 init()",
	}
	if !slices.Equal(found, wantFound) {
		t.Fatalf("violations = %v, want %v", found, wantFound)
	}
}
