package runner

import (
	"context"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestParseGitmodulesAndResolveURL(t *testing.T) {
	t.Parallel()
	data := []byte(`
# comment
[submodule "fmt"]
	path = third_party/fmt
	url = ../fmt.git
[submodule "quoted"]
	path = "extern/my lib"
	url = "git@github.com:acme/private-lib.git"
`)
	got, err := parseGitmodules(data)
	if err != nil {
		t.Fatalf("parseGitmodules = %v", err)
	}
	if got["third_party/fmt"] != "../fmt.git" || got["extern/my lib"] != "git@github.com:acme/private-lib.git" {
		t.Fatalf("parseGitmodules = %+v", got)
	}

	badModules := []string{
		"[submodule \"-evil\"]\n\tpath = a\n\turl = https://github.com/o/r.git\n",
		"[submodule \"a\"]\n\tpath = -evil\n\turl = https://github.com/o/r.git\n",
		"[submodule \"a\"]\n\tpath = a\n\turl = --upload-pack=sh\n",
		"[submodule \"a\"]\n\tpath = ../escape\n\turl = https://github.com/o/r.git\n",
		"[submodule \"a\"]\n\tpath = a\\b\n\turl = https://github.com/o/r.git\n",
	}
	for _, raw := range badModules {
		if _, err := parseGitmodules([]byte(raw)); err == nil {
			t.Errorf("恶意 .gitmodules 应拒绝：%q", raw)
		}
	}

	scope := gitScope{scheme: "https", host: "github.com", task: "acme/app", repos: map[string]string{"acme/app": "acme/app"}}
	parent := "https://github.com/acme/app.git"
	urlCases := []struct {
		raw, want string
		wantErr   bool
	}{
		{raw: "../fmt.git", want: "https://github.com/acme/fmt.git"},
		{raw: "git@github.com:acme/dep.git", want: "https://github.com/acme/dep.git"},
		{raw: "ssh://git@github.com/acme/dep.git", want: "https://github.com/acme/dep.git"},
		{raw: "https://github.com/fmtlib/fmt.git", want: "https://github.com/fmtlib/fmt.git"},
		{raw: "file:///etc/passwd", wantErr: true},
		{raw: "ext::sh -c id", wantErr: true},
		{raw: "git://github.com/fmtlib/fmt.git", wantErr: true},
		{raw: "git@evil.example.com:acme/dep.git", wantErr: true},
		{raw: "https://user:pass@github.com/acme/dep.git", wantErr: true},
		{raw: "../../escape", wantErr: true},
	}
	for _, tc := range urlCases {
		res, err := resolveSubmoduleURL(parent, tc.raw, scope)
		if (err != nil) != tc.wantErr {
			t.Errorf("resolveSubmoduleURL(%q) = (%q, %v)，wantErr=%v", tc.raw, res, err, tc.wantErr)
		}
		if !tc.wantErr && res != tc.want {
			t.Errorf("resolveSubmoduleURL(%q) = %q，期望 %q", tc.raw, res, tc.want)
		}
	}
}

func addCommitWithSubmodule(t *testing.T, bare string, files map[string]string, subPath, subSHA string) string {
	t.Helper()
	wt := t.TempDir()
	runGit(t, wt, "", "init", "-q")
	runGit(t, wt, "", "config", "user.name", "t")
	runGit(t, wt, "", "config", "user.email", "t@t")
	for name, body := range files {
		p := filepath.Join(wt, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, wt, "", "add", ".")
	if subPath != "" {
		runGit(t, wt, "", "update-index", "--add", "--cacheinfo", "160000,"+subSHA+","+subPath)
	}
	runGit(t, wt, "", "commit", "-q", "-m", "init")
	sha := runGit(t, wt, "", "rev-parse", "HEAD")
	runGit(t, wt, "", "push", "-q", bare, "HEAD:refs/heads/main")
	return sha
}

func TestWindowsAndUnixSubmodulesRecursiveAndAuthIsolation(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	g := newGitHTTP(t, fs, "")

	// 构建三层仓库：acme/app -> acme/dep（私有，需 repositories） -> acme/leaf（嵌套子模块）
	leafSHA := g.addRepo(t, "acme/leaf", map[string]string{"leaf.hpp": "#define LEAF 1\n"})
	depBare := filepath.Join(g.root, "acme", "dep.git")
	if err := os.MkdirAll(depBare, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, depBare, "", "init", "--bare", "-q")
	depSHA := addCommitWithSubmodule(t, depBare, map[string]string{
		"dep.hpp":     "#include \"nested/leaf.hpp\"\n",
		".gitmodules": "[submodule \"leaf\"]\n\tpath = nested\n\turl = ../leaf.git\n",
	}, "nested", leafSHA)

	appBare := filepath.Join(g.root, "acme", "app.git")
	if err := os.MkdirAll(appBare, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, appBare, "", "init", "--bare", "-q")
	appSHA := addCommitWithSubmodule(t, appBare, map[string]string{
		"CMakeLists.txt": "cmake_minimum_required(VERSION 3.20)\n",
		"src/main.cc":    "int main() { return 0; }\n",
		".gitmodules":    "[submodule \"dep\"]\n\tpath = third_party/dep\n\turl = ../dep.git\n",
	}, "third_party/dep", depSHA)

	r := newTestRunner(t, fs)
	spec := hostJob(1)
	spec.Source = g.source(42, "acme/app", appSHA)
	spec.Repositories = []string{"acme/dep", "acme/leaf"}
	fs.register(spec)
	j := r.newJob(spec)
	j.log = runnerkit.NewLogShipper(j.appendLog)
	defer j.log.Close()

	// 1. submodules: true 且 inputs 不包含 .gitmodules：仍能读取 .gitmodules 检出直接子模块，不检出嵌套子模块
	spec.Source.Inputs = []string{"src/", "third_party/dep/"}
	spec.Source.Submodules = workflow.SubmodulesTrue
	wsTrue := t.TempDir()
	if err := r.fetchSourceWithRepos(context.Background(), spec.Source, spec.Repositories, j, wsTrue, j.log); err != nil {
		t.Fatalf("submodules=true 检出失败：%v", err)
	}
	if _, err := os.Stat(filepath.Join(wsTrue, "third_party", "dep", "dep.hpp")); err != nil {
		t.Errorf("直接子模块未检出：%v", err)
	}
	if _, err := os.Stat(filepath.Join(wsTrue, "third_party", "dep", "nested", "leaf.hpp")); err == nil {
		t.Error("submodules=true 不应检出嵌套子模块")
	}
	if _, err := os.Stat(filepath.Join(wsTrue, ".gitmodules")); err == nil {
		t.Error("inputs 未包含 .gitmodules 时工作区不应出现 .gitmodules")
	}
	// 确认按操作签发并吊销了 acme/dep 的 token
	depOps := opsFor(fs, "acme/dep")
	if len(depOps) != 1 || !depOps[0].revoked {
		t.Fatalf("acme/dep 应签发并吊销 1 次 token：%+v", depOps)
	}

	// 2. submodules: recursive：递归检出嵌套子模块 acme/leaf
	spec.Source.Submodules = workflow.SubmodulesRecursive
	wsRec := t.TempDir()
	if err := r.fetchSourceWithRepos(context.Background(), spec.Source, spec.Repositories, j, wsRec, j.log); err != nil {
		t.Fatalf("submodules=recursive 检出失败：%v", err)
	}
	if _, err := os.Stat(filepath.Join(wsRec, "third_party", "dep", "nested", "leaf.hpp")); err != nil {
		t.Errorf("嵌套子模块未检出：%v", err)
	}
	leafOps := opsFor(fs, "acme/leaf")
	if len(leafOps) != 1 || !leafOps[0].revoked {
		t.Fatalf("acme/leaf 应签发并吊销 1 次 token：%+v", leafOps)
	}

	// 3. 安全隔离：未声明 repositories: [acme/dep] 的 job 走 -pub- 桶，不能读取 -auth- 本地镜像缓存
	wsUnauth := t.TempDir()
	err := r.fetchSourceWithRepos(context.Background(), spec.Source, nil, j, wsUnauth, j.log)
	if err == nil || !strings.Contains(err.Error(), "repositories") {
		t.Fatalf("未授权 job 应因私有子模块无凭据而失败并提示 repositories，实际 %v", err)
	}

	// 4. cache 扫描应把子模块镜像正确归属到 repoID=42
	items, err := scanCache(context.Background(), r.cfg)
	if err != nil {
		t.Fatalf("scanCache = %v", err)
	}
	subMirrors := 0
	for _, it := range items {
		if it.kind == kindGit && strings.Contains(it.name, "-sub-") {
			subMirrors++
			if it.repoID != 42 {
				t.Errorf("子模块镜像 %s 的 repoID = %d，期望 42", it.name, it.repoID)
			}
		}
	}
	if subMirrors == 0 {
		t.Error("scanCache 未扫描到子模块 bare 镜像")
	}
}

func TestFetchSourcePublicSubmoduleWithoutToken(t *testing.T) {
	t.Parallel()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("需要 git")
	}
	fs := newFakeServer(t)
	g := newGitHTTP(t, fs, "")

	pubRoot := t.TempDir()
	pubBare := filepath.Join(pubRoot, "fmtlib", "fmt.git")
	if err := os.MkdirAll(pubBare, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, pubBare, "", "init", "--bare", "-q")
	pubSHA := addCommitWithSubmodule(t, pubBare, map[string]string{"include/fmt/core.h": "#pragma once\n"}, "", "")

	var authMu sync.Mutex
	var authHdrs []string
	backend := &cgi.Handler{Path: gitBin, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + pubRoot, "GIT_HTTP_EXPORT_ALL=1"}}
	pubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get("Authorization"); h != "" {
			authMu.Lock()
			authHdrs = append(authHdrs, h)
			authMu.Unlock()
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(pubSrv.Close)

	appBare := filepath.Join(g.root, "acme", "cppapp.git")
	if err := os.MkdirAll(appBare, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, appBare, "", "init", "--bare", "-q")
	appSHA := addCommitWithSubmodule(t, appBare, map[string]string{
		"CMakeLists.txt": "cmake_minimum_required(VERSION 3.20)\n",
		".gitmodules":    "[submodule \"fmt\"]\n\tpath = third_party/fmt\n\turl = " + pubSrv.URL + "/fmtlib/fmt.git\n",
	}, "third_party/fmt", pubSHA)

	r := newTestRunner(t, fs)
	spec := hostJob(2)
	spec.Source = g.source(43, "acme/cppapp", appSHA)
	spec.Source.Submodules = workflow.SubmodulesTrue
	fs.register(spec)
	j := r.newJob(spec)
	j.log = runnerkit.NewLogShipper(j.appendLog)
	defer j.log.Close()

	ws := t.TempDir()
	if err := r.fetchSourceWithRepos(context.Background(), spec.Source, nil, j, ws, j.log); err != nil {
		t.Fatalf("公开子模块检出失败：%v", err)
	}
	if _, err := os.Stat(filepath.Join(ws, "third_party", "fmt", "include", "fmt", "core.h")); err != nil {
		t.Fatalf("公开子模块文件未检出：%v", err)
	}
	if ops := opsFor(fs, "fmtlib/fmt"); len(ops) != 0 {
		t.Errorf("公开子模块不应签发 token：%+v", ops)
	}
	authMu.Lock()
	gotAuth := append([]string(nil), authHdrs...)
	authMu.Unlock()
	if len(gotAuth) != 0 {
		t.Errorf("公开子模块不应携带认证头：%v", gotAuth)
	}
}
