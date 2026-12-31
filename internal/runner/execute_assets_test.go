package runner

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/actionkey"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
	"github.com/hewenyu/kilnflow.dev/internal/toolchain"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// installRuntime 在 Runner 的 runtime 目录中放一个"已安装"的 runtime（带元数据），不访问网络。
func installRuntime(t *testing.T, r *Runner, name, digest string, env map[string]toolchain.EnvSpec) string {
	t.Helper()
	dir := r.cfg.path(rtDirName, strings.TrimPrefix(digest, cas.DigestPrefix))
	m := toolchain.Meta{Name: name, Version: "1", Platform: runnerkit.NativePlatform(), Digest: digest, Env: env}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, ".kiln-runtime.json"), string(b))
	return dir
}

// runtime 的环境变量按挂载点展开：PATH 前置、path、value。
func TestExecuteRuntimes(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	d := cas.Digest([]byte("go-runtime"))
	dir := installRuntime(t, r, "go", d, map[string]toolchain.EnvSpec{
		"PATH":        {PrependPaths: []string{"bin"}},
		"GOROOT":      {Path: "."},
		"GOTOOLCHAIN": {Value: "local", IsValue: true},
	})
	mustWrite(t, filepath.Join(dir, "bin", "kiln-test-tool"), "#!/bin/sh\necho tool-ran\n")
	if err := os.Chmod(filepath.Join(dir, "bin", "kiln-test-tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	step := bash("env", printEnv+"\nkiln-test-tool")
	wantPath := dir + "/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	if runtime.GOOS == "windows" {
		mustWrite(t, filepath.Join(dir, "bin", "kiln-test-tool.cmd"), "@echo off\r\necho tool-ran\r\n")
		step = &runnerv1.Step{Name: "env", Run: printEnvPwsh + "\nkiln-test-tool"}
		wantPath = filepath.Join(dir, "bin") + ";" + (&hostExec{}).basePath()
	}
	spec := hostJob(1, step)
	spec.Runtimes = []*runnerv1.RuntimeRef{{Name: "go", Version: "1", Platform: runnerkit.NativePlatform(), Digest: d}}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	env := stepEnv(log)
	gotPath, _ := lookupStepEnv(env, "PATH")
	if runtime.GOOS == "windows" {
		if pwsh, err := exec.LookPath("pwsh"); err == nil {
			gotPath = strings.TrimPrefix(gotPath, filepath.Dir(pwsh)+";")
		}
	}
	if gotPath != wantPath {
		t.Errorf("PATH = %q，期望 %q", gotPath, wantPath)
	}
	if env["GOROOT"] != dir || env["GOTOOLCHAIN"] != "local" {
		t.Errorf("GOROOT = %q，GOTOOLCHAIN = %q", env["GOROOT"], env["GOTOOLCHAIN"])
	}
	if !strings.Contains(log, "tool-ran") {
		t.Errorf("runtime 中的命令没有执行：\n%s", log)
	}
	// 已经装好的 runtime：日志写明直接使用
	if want := "runtime go 1（" + runnerkit.NativePlatform() + "）：已安装，直接使用"; !strings.Contains(log, want) {
		t.Errorf("日志中没有 %q：\n%s", want, log)
	}
}

// toolcache 目录按 执行身份/仓库/平台/名称 持久保存，不随工作区删除（PLAN #4.6）。
func TestExecuteToolcache(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("tc", `echo "TC=$GOMODCACHE"; echo cached > "$GOMODCACHE/marker"`))
	spec.Source = &runnerv1.Source{RepoId: 42}
	spec.Toolcache = []*runnerv1.ToolCache{{Name: "gomod", Env: "GOMODCACHE"}}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	dir := r.cfg.path(toolcacheDirName, "host", "42", strings.ReplaceAll(runnerkit.NativePlatform(), "/", "-"), "gomod")
	if !strings.Contains(log, "TC="+dir) {
		t.Errorf("GOMODCACHE 应为 %s：\n%s", dir, log)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "marker")); err != nil || string(b) != "cached\n" {
		t.Errorf("toolcache 中的文件：%q，%v", b, err)
	}
}

func TestExecuteToolcacheWarnsWhenEmpty(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)

	usedSpec := hostJob(1, bash("tc-used", `echo ok > "$USED_CACHE_DIR/item"`))
	usedSpec.Source = &runnerv1.Source{RepoId: 42}
	usedSpec.Toolcache = []*runnerv1.ToolCache{{Name: "used-cache", Env: "USED_CACHE_DIR"}}
	gotUsed, logUsed := runJob(t, r, fs, usedSpec)
	wantOutcome(t, gotUsed, logUsed, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if strings.Contains(logUsed, "警告：toolcache") {
		t.Errorf("非空 toolcache 不应输出空目录告警：\n%s", logUsed)
	}

	unusedSpec := hostJob(2, bash("tc-unused", `echo done`))
	unusedSpec.Source = &runnerv1.Source{RepoId: 42}
	unusedSpec.Toolcache = []*runnerv1.ToolCache{{Name: "unused-cache", Env: "UNUSED_CACHE_DIR"}}
	gotUnused, logUnused := runJob(t, r, fs, unusedSpec)
	wantOutcome(t, gotUnused, logUnused, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	wantWarn := "警告：toolcache unused-cache（UNUSED_CACHE_DIR）在任务结束后仍为空"
	if !strings.Contains(logUnused, wantWarn) {
		t.Errorf("空 toolcache 应输出告警 %q：\n%s", wantWarn, logUnused)
	}
}

// 输出收集：目录、glob、单个文件，上传到 Server 的 CAS；Server 已有的对象不重复上传。
func TestExecuteOutputs(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	fs.putBlob([]byte("a")) // Server 已有 a.txt 的内容
	buildStep := bash("build", `mkdir -p dist/sub
printf a > dist/a.txt
printf b > dist/sub/b.bin && chmod +x dist/sub/b.bin
ln -s a.txt dist/link
printf r > report.txt`)
	buildStep.Env = map[string]string{"MSYS": "winsymlinks:nativestrict"}
	spec := hostJob(1, buildStep)
	spec.Outputs = []*runnerv1.OutputSpec{
		{Name: "dist", Path: "dist/"},
		{Name: "bins", Path: "dist/**/*.bin"},
		{Name: "report", Path: "report.txt"},
	}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if !cas.ValidDigest(got.ResultManifestDigest) {
		t.Fatalf("result_manifest_digest = %q", got.ResultManifestDigest)
	}
	outs := readResult(t, fs, got.ResultManifestDigest)
	wantExec := runtime.GOOS != "windows"
	want := map[string][]cas.FileEntry{
		"dist": {
			{Path: "a.txt", Digest: cas.Digest([]byte("a")), Size: 1},
			{Path: "link", Symlink: "a.txt"},
			{Path: "sub/b.bin", Digest: cas.Digest([]byte("b")), Size: 1, Exec: wantExec},
		},
		"bins":   {{Path: "sub/b.bin", Digest: cas.Digest([]byte("b")), Size: 1, Exec: wantExec}},
		"report": {{Path: "report.txt", Digest: cas.Digest([]byte("r")), Size: 1}},
	}
	if len(outs) != len(want) {
		t.Fatalf("输出 = %v", outs)
	}
	for name, files := range want {
		om := outs[name]
		if om.Schema != cas.OutputSchema || !slices.Equal(om.Files, files) {
			t.Errorf("输出 %s = %+v，期望 %+v", name, om, files)
		}
	}
	for _, c := range []string{"b", "r"} {
		if b, ok := fs.blob(cas.Digest([]byte(c))); !ok || string(b) != c {
			t.Errorf("Server 的 CAS 中没有内容 %q", c)
		}
	}
	// b.bin 在两个输出中只上传一次，a.txt 不上传：b、r、3 个输出 manifest、1 个结果 manifest
	fs.mu.Lock()
	puts := fs.putCalls
	fs.mu.Unlock()
	if puts != 6 {
		t.Errorf("上传了 %d 个对象，期望 6 个", puts)
	}
	if !strings.Contains(log, "输出 dist：3 个文件") {
		t.Errorf("日志中没有输出的统计：\n%s", log)
	}
}

// 输出路径的错误是用户错误：不存在、没有匹配、符号链接指向工作区或输出目录之外。
func TestExecuteOutputErrors(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "secret"), "x")
	cases := []struct {
		name   string
		script string
		path   string
	}{
		{name: "不存在", script: "true", path: "dist/"},
		{name: "glob 没有匹配", script: "mkdir dist", path: "dist/*.zip"},
		{name: "符号链接指向输出目录之外", script: "mkdir dist && echo x > top && ln -s ../top dist/escape", path: "dist"},
		{name: "目录经由符号链接指向工作区之外", script: "ln -s '" + filepath.ToSlash(outside) + "' leak", path: "leak/secret"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs)
			buildStep := bash("build", c.script)
			buildStep.Env = map[string]string{"MSYS": "winsymlinks:nativestrict"}
			spec := hostJob(1, buildStep)
			spec.Outputs = []*runnerv1.OutputSpec{{Name: "out", Path: c.path}}
			got, log := runJob(t, r, fs, spec)
			wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_FAILED, classUser)
			if !strings.HasPrefix(got.Message, "输出 out：") {
				t.Errorf("message = %q", got.Message)
			}
		})
	}
}

// fetch：上游输出从 Server 的 CAS 下载到工作区，step 可以直接使用；本地缓存的对象不再下载。
func TestExecuteFetch(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	toolContent, readmeContent := "#!/bin/sh\necho tool-from-upstream\n", "upstream readme\n"
	tool := fs.putBlob([]byte(toolContent))
	readme := fs.putBlob([]byte(readmeContent))
	mb, err := actionkey.Canonical(cas.OutputManifest{Schema: cas.OutputSchema, Files: []cas.FileEntry{
		{Path: "README", Digest: readme, Size: int64(len(readmeContent))},
		{Path: "bin/tool", Digest: tool, Size: int64(len(toolContent)), Exec: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	m := fs.putBlob(mb)
	spec := hostJob(1, bash("use", "cat deps/README\n./deps/bin/tool"))
	spec.Fetch = []*runnerv1.FetchSpec{{From: "build.out", To: "deps", ManifestDigest: m}}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	for _, s := range []string{"fetch build.out → deps（2 个文件）", "upstream readme", "tool-from-upstream"} {
		if !strings.Contains(log, s) {
			t.Errorf("日志中没有 %q：\n%s", s, log)
		}
	}
	for _, d := range []string{m, tool, readme} {
		if has, err := r.casStore().Has(t.Context(), d); err != nil || !has {
			t.Errorf("本地 CAS 缓存中没有 %s：%v", d, err)
		}
	}
	// 第二个 job：对象都在本地缓存中，Server 上删掉也不影响
	fs.mu.Lock()
	clear(fs.blobs)
	fs.mu.Unlock()
	got, log = runJob(t, r, fs, func() *runnerv1.JobSpec {
		s := hostJob(2, bash("use", "./deps/bin/tool"))
		s.Fetch = spec.Fetch
		return s
	}())
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
}

// 源码检出：用本地 git 仓库作为 clone 地址，只检出 inputs 选中的文件，没有 .git；输入摘要必须一致。
func TestExecuteSource(t *testing.T) {
	t.Parallel()
	repo, _ := newTestRepo(t)
	sha := commitFiles(t, repo, map[string]string{
		"src/main.go":           "package main\n",
		"docs/guide.md":         "# guide\n",
		".kiln/workflows/c.yml": "on: push\n",
	})
	// 与 Planner 相同的算法计算期望的输入摘要
	digestOf := func(inputs []string) string {
		m := workflow.NewInputMatcher(inputs)
		var sel []actionkey.TreeEntry
		for _, e := range parseLsTree([]byte(runGit(t, repo, "", "ls-tree", "-r", "-z", "--full-tree", sha))) {
			if m.Match(e.Path) {
				sel = append(sel, e)
			}
		}
		return actionkey.InputDigest(sel)
	}
	cases := []struct {
		name        string
		inputs      []string
		digest      string
		check       string
		outcome     runnerv1.Outcome
		class       string
		logContains string
	}{
		{
			name:    "只检出 inputs 选中的文件",
			inputs:  []string{"src/**"},
			digest:  digestOf([]string{"src/**"}),
			check:   "test -f src/main.go && test ! -e docs && test ! -e a.txt && test ! -e .git",
			outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED,
		},
		{
			name:    "默认 inputs：整个仓库，不含 .kiln/workflows",
			digest:  digestOf(nil),
			check:   "test -f src/main.go && test -f docs/guide.md && test -x bin/run.sh && test -L link && test ! -e .kiln/workflows/c.yml",
			outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED,
		},
		{
			name:        "输入摘要不一致",
			inputs:      []string{"src/**"},
			digest:      digestOf(nil),
			check:       "true",
			outcome:     runnerv1.Outcome_OUTCOME_INFRA_ERROR,
			class:       classFetch,
			logContains: "输入摘要不一致",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs)
			spec := hostJob(1, bash("check", c.check))
			spec.Source = &runnerv1.Source{RepoId: 9, Repository: "o/r", CloneUrl: "file://" + repo, Sha: sha, Inputs: c.inputs, InputDigest: c.digest}
			got, log := runJob(t, r, fs, spec)
			wantOutcome(t, got, log, c.outcome, c.class)
			if c.logContains != "" && !strings.Contains(got.Message, c.logContains) {
				t.Errorf("message = %q，应包含 %q", got.Message, c.logContains)
			}
		})
	}
}

// 同一个仓库的 commit 已在 bare 镜像中时不再拉取。
func TestExecuteSourceReusesMirror(t *testing.T) {
	t.Parallel()
	repo, _ := newTestRepo(t)
	sha := runGit(t, repo, "", "rev-parse", "HEAD")
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	src := &runnerv1.Source{RepoId: 9, Repository: "o/r", CloneUrl: "file://" + repo, Sha: sha}
	for i, wantFetch := range []bool{true, false} {
		spec := hostJob(int64(i+1), bash("check", "test -f a.txt"))
		spec.Source = src
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
		if fetched := strings.Contains(log, "拉取 o/r@"); fetched != wantFetch {
			t.Errorf("第 %d 个 job：拉取 = %v，期望 %v", i+1, fetched, wantFetch)
		}
	}
	if _, err := os.Stat(r.cfg.path(gitDirName, "9.git", "HEAD")); err != nil {
		t.Errorf("没有 bare 镜像：%v", err)
	}
}

// 工作区清理：成功时删除；失败且 keep_on_failure 或配置了 keep_workspaces 时保留（PLAN #8.9）。
func TestExecuteWorkspaceCleanup(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		fail           bool
		keepOnFailure  bool
		keepWorkspaces bool
		kept           bool
	}{
		{name: "成功时删除"},
		{name: "失败时删除", fail: true},
		{name: "失败且 keep_on_failure 时保留", fail: true, keepOnFailure: true, kept: true},
		{name: "成功时 keep_on_failure 不生效", keepOnFailure: true},
		{name: "keep_workspaces 时保留", keepWorkspaces: true, kept: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs, func(cfg *Config) { cfg.KeepWorkspaces = c.keepWorkspaces })
			// 只读目录（例如 Go 模块缓存）也要能删除
			script := "mkdir -p ro/sub && touch ro/sub/f && chmod 555 ro/sub ro"
			if c.fail {
				script += "\nexit 1"
			}
			spec := hostJob(1, bash("work", script))
			spec.KeepOnFailure = c.keepOnFailure
			got, log := runJob(t, r, fs, spec)
			if got == nil {
				t.Fatalf("没有提交结果：\n%s", log)
			}
			_, err := os.Stat(filepath.Join(r.workDir(1), attemptWorkspaceDir, "ro", "sub", "f"))
			if kept := err == nil; kept != c.kept {
				t.Errorf("工作区保留 = %v，期望 %v", kept, c.kept)
			}
			if c.kept && !strings.Contains(log, "保留工作区："+r.workDir(1)) {
				t.Errorf("日志中没有保留工作区的说明：\n%s", log)
			}
			if c.kept {
				_ = runnerkit.RemoveTree(r.workDir(1)) // 让 t.TempDir 能清理
			}
		})
	}
}

func testNodeTarGz(t *testing.T, archiveDir, script string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name:     archiveDir + "/bin/node",
		Mode:     0o755,
		Size:     int64(len(script)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(script)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testNodeZip(t *testing.T, archiveDir string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := map[string]string{
		archiveDir + "/node.cmd": "@echo off\r\necho mirror-node-ok\r\n",
		archiveDir + "/node":     "#!/bin/sh\necho mirror-node-ok\n",
	}
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExecuteRuntimeSources(t *testing.T) {
	t.Parallel()
	plat := runnerkit.NativePlatform()
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	var fileName string
	var tarball []byte
	if runtime.GOOS == "windows" {
		np := "win-" + arch
		fileName = "node-v24.24.0-" + np + ".zip"
		tarball = testNodeZip(t, "node-v24.24.0-"+np)
	} else {
		np := runtime.GOOS + "-" + arch
		fileName = "node-v24.24.0-" + np + ".tar.gz"
		tarball = testNodeTarGz(t, "node-v24.24.0-"+np, "#!/bin/sh\necho mirror-node-ok\n")
	}
	sumBytes := sha256.Sum256(tarball)
	sumHex := hex.EncodeToString(sumBytes[:])
	digest := cas.Digest(tarball)

	var (
		mu       sync.Mutex
		requests int
		corrupt  bool
	)
	const secretPw = "mirror-s3cr3t-9876"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("kiln:"+secretPw))
	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		isCorrupt := corrupt
		mu.Unlock()
		if r.Header.Get("Authorization") != wantAuth {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/node/v24.24.0/SHASUMS256.txt":
			_, _ = w.Write([]byte(sumHex + "  " + fileName + "\n"))
		case "/node/v24.24.0/" + fileName:
			if isCorrupt {
				_, _ = w.Write([]byte("tampered-bytes"))
				return
			}
			_, _ = w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mirror.Close)

	mirrorWithCreds := strings.Replace(mirror.URL, "http://", "http://kiln:"+secretPw+"@", 1) + "/node"
	redactedMirror := strings.Replace(mirror.URL, "http://", "http://***@", 1) + "/node"

	fs := newFakeServer(t)
	r := newTestRunner(t, fs, func(c *Config) {
		c.RuntimeSources = toolchain.Sources{Node: mirrorWithCreds}
	})

	t.Run("摘要不匹配以infra.runtime失败并脱敏", func(t *testing.T) {
		mu.Lock()
		corrupt = true
		mu.Unlock()
		spec := hostJob(1, bash("check", "node"))
		spec.Network = false
		spec.Runtimes = []*runnerv1.RuntimeRef{{Name: "node", Version: "24.24.0", Platform: plat, Digest: digest}}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classRuntime)
		if strings.Contains(log, secretPw) || strings.Contains(got.Message, secretPw) {
			t.Fatalf("失败日志或上报消息泄露了密码：\nlog=%s\nmsg=%s", log, got.Message)
		}
		if !strings.Contains(got.Message, toolchain.StageVerify) {
			t.Errorf("上报消息未包含校验失败环节：%s", got.Message)
		}
	})

	t.Run("镜像恢复后冷安装并执行", func(t *testing.T) {
		mu.Lock()
		corrupt = false
		requests = 0
		mu.Unlock()
		spec := hostJob(2, bash("check", "node"))
		spec.Network = false
		spec.Runtimes = []*runnerv1.RuntimeRef{{Name: "node", Version: "24.24.0", Platform: plat, Digest: digest}}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
		if strings.Contains(log, secretPw) {
			t.Fatalf("成功日志泄露了密码：\n%s", log)
		}
		if !strings.Contains(log, "从 "+redactedMirror+" 下载并安装") || !strings.Contains(log, "mirror-node-ok") {
			t.Errorf("日志缺少脱敏下载源或运行输出：\n%s", log)
		}
	})

	t.Run("相同摘要本地复用不访问镜像", func(t *testing.T) {
		mu.Lock()
		beforeReuse := requests
		mu.Unlock()
		spec := hostJob(3, bash("check", "node"))
		spec.Runtimes = []*runnerv1.RuntimeRef{{Name: "node", Version: "24.24.0", Platform: plat, Digest: digest}}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
		mu.Lock()
		afterReuse := requests
		mu.Unlock()
		if afterReuse != beforeReuse {
			t.Errorf("本地复用时仍访问了镜像源（%d → %d）", beforeReuse, afterReuse)
		}
		if !strings.Contains(log, "已安装，直接使用") {
			t.Errorf("复用日志未标明直接使用：\n%s", log)
		}
	})
}

// 缓存目录独立时：installRuntimes 先查 cacheDir/rt，未命中再只读回查 Dir/rt（Golden Image 预装），
// 命中预装版本时不调用 Touch、不被缓存盘 GC 淘汰、日志明确标明只读复用。
func TestExecutePreinstalledRuntimeFallback(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	cacheDir := t.TempDir()
	r := newTestRunner(t, fs, func(c *Config) { c.CacheDir = cacheDir })
	plat := runnerkit.NativePlatform()
	digest := cas.Digest([]byte("golden-image-go"))
	hex := strings.TrimPrefix(digest, cas.DigestPrefix)

	preDir := r.cfg.path(rtDirName, hex)
	envSpec := map[string]toolchain.EnvSpec{
		"PATH":        {PrependPaths: []string{"bin"}},
		"GOROOT":      {Path: "."},
		"GOTOOLCHAIN": {Value: "local", IsValue: true},
	}
	metaBytes, err := json.Marshal(toolchain.Meta{Name: "go", Version: "1.24.0", Platform: plat, Digest: digest, Env: envSpec})
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(preDir, ".kiln-runtime.json"), string(metaBytes))
	if runtime.GOOS == "windows" {
		mustWrite(t, filepath.Join(preDir, "bin", "golden-tool.cmd"), "@echo off\r\necho from-golden\r\n")
	} else {
		mustWrite(t, filepath.Join(preDir, "bin", "golden-tool"), "#!/bin/sh\necho from-golden\n")
		if err := os.Chmod(filepath.Join(preDir, "bin", "golden-tool"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-40 * 24 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(preDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	step := bash("run", "golden-tool && echo GOROOT=$GOROOT")
	if runtime.GOOS == "windows" {
		step = &runnerv1.Step{Name: "run", Run: "golden-tool; Write-Output \"GOROOT=$env:GOROOT\""}
	}
	spec := hostJob(1, step)
	spec.Runtimes = []*runnerv1.RuntimeRef{{Name: "go", Version: "1.24.0", Platform: plat, Digest: digest}}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if !strings.Contains(log, "from-golden") || !strings.Contains(log, "复用镜像预装版本（只读）") {
		t.Fatalf("日志应包含预装执行输出与只读复用标记：\n%s", log)
	}
	st, err := os.Stat(preDir)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(oldTime) {
		t.Errorf("复用预装版本不应 Touch 修改 mtime：实际 %v，期望 %v", st.ModTime(), oldTime)
	}
	if exists(r.cfg.cachePath(rtDirName, hex)) {
		t.Error("命中系统盘预装版本时不应在缓存盘创建副本")
	}

	// 即使系统盘预装目录 mtime 超过 30 天，GC 与 Purge 也绝不扫描或删除它
	rep := GC(t.Context(), r.cfg, GCOptions{Evict: true}, slog.New(slog.DiscardHandler))
	if err := rep.Err(); err != nil {
		t.Fatal(err)
	}
	if !exists(preDir) {
		t.Fatal("GC 不应淘汰系统盘预装 runtime")
	}
	if inv, err := Inventory(t.Context(), r.cfg, ""); err != nil {
		t.Fatal(err)
	} else {
		for _, e := range inv.Entries {
			if e.Kind == kindRuntime && e.Name == hex {
				t.Errorf("系统盘预装 runtime 不应计入缓存清单：%v", e)
			}
		}
	}

	// 缓存盘同时存在相同摘要时，优先复用缓存盘并刷新 mtime
	cacheRtDir := r.cfg.cachePath(rtDirName, hex)
	mustWrite(t, filepath.Join(cacheRtDir, ".kiln-runtime.json"), string(metaBytes))
	if runtime.GOOS == "windows" {
		mustWrite(t, filepath.Join(cacheRtDir, "bin", "golden-tool.cmd"), "@echo off\r\necho from-cache-disk\r\n")
	} else {
		mustWrite(t, filepath.Join(cacheRtDir, "bin", "golden-tool"), "#!/bin/sh\necho from-cache-disk\n")
		if err := os.Chmod(filepath.Join(cacheRtDir, "bin", "golden-tool"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(cacheRtDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	spec2 := hostJob(2, step)
	spec2.Runtimes = []*runnerv1.RuntimeRef{{Name: "go", Version: "1.24.0", Platform: plat, Digest: digest}}
	got2, log2 := runJob(t, r, fs, spec2)
	wantOutcome(t, got2, log2, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if !strings.Contains(log2, "from-cache-disk") || !strings.Contains(log2, "已安装，直接使用") {
		t.Fatalf("缓存盘存在时应优先命中缓存盘：\n%s", log2)
	}
	st2, err := os.Stat(cacheRtDir)
	if err != nil {
		t.Fatal(err)
	}
	if !st2.ModTime().After(oldTime.Add(time.Hour)) {
		t.Errorf("命中缓存盘时应刷新 mtime：实际 %v", st2.ModTime())
	}
}
