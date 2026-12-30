package runner

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
	"github.com/hewenyu/kilnflow.dev/internal/toolchain"
)

func TestExecuteProfilePhaseDurationsAndUnusedCacheHits(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	step := bash("work", "sleep 0.03; echo hello > out.txt")
	if runtime.GOOS == "windows" {
		step = &runnerv1.Step{Name: "work", Run: "Start-Sleep -Milliseconds 30; Set-Content -Path out.txt -Value hello"}
	}
	spec := hostJob(1, step)
	spec.Outputs = []*runnerv1.OutputSpec{{Name: "art", Path: "out.txt"}}

	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")

	if got.PrepareMs < 0 {
		t.Errorf("PrepareMs = %d，期望 >= 0", got.PrepareMs)
	}
	if got.StepMs < 20 {
		t.Errorf("StepMs = %d，期望 >= 20", got.StepMs)
	}
	if got.UploadMs < 0 {
		t.Errorf("UploadMs = %d，期望 >= 0", got.UploadMs)
	}
	if got.OomKilled {
		t.Error("普通 host job 的 OomKilled 应为 false")
	}
	if len(got.CacheHits) != 0 {
		t.Errorf("未使用缓存能力时 CacheHits 应为空，实际 %v", got.CacheHits)
	}
	if runtime.GOOS != "windows" && got.PeakMemoryBytes <= 0 {
		t.Errorf("Unix host job 的 PeakMemoryBytes = %d，期望 > 0", got.PeakMemoryBytes)
	}
}

func TestExecuteProfileCacheHitsGitAndToolcache(t *testing.T) {
	t.Parallel()
	repo, _ := newTestRepo(t)
	sha := runGit(t, repo, "", "rev-parse", "HEAD")

	fs := newFakeServer(t)
	r := newTestRunner(t, fs)

	step := bash("write", `printf ok > "$TC_A/item"`)
	if runtime.GOOS == "windows" {
		step = &runnerv1.Step{Name: "write", Run: `Set-Content -Path (Join-Path $env:TC_A "item") -Value "ok"`}
	}

	makeSpec := func(attempt int64, toolcaches ...*runnerv1.ToolCache) *runnerv1.JobSpec {
		spec := hostJob(attempt, step)
		spec.Source = &runnerv1.Source{
			RepoId:     42,
			Repository: "acme/demo",
			CloneUrl:   repo,
			Sha:        sha,
		}
		spec.Toolcache = toolcaches
		return spec
	}

	got1, log1 := runJob(t, r, fs, makeSpec(1, &runnerv1.ToolCache{Name: "tc-a", Env: "TC_A"}))
	wantOutcome(t, got1, log1, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if hit, ok := got1.CacheHits["git"]; !ok || hit {
		t.Errorf("首次拉取源码 cache_hits[git] = (%v, %v)，期望 (false, true)", hit, ok)
	}
	if hit, ok := got1.CacheHits["toolcache"]; !ok || hit {
		t.Errorf("首次空 toolcache cache_hits[toolcache] = (%v, %v)，期望 (false, true)", hit, ok)
	}
	if _, ok := got1.CacheHits["image"]; ok {
		t.Errorf("host job 不应记录 image cache_hits：%v", got1.CacheHits)
	}
	if _, ok := got1.CacheHits["runtime"]; ok {
		t.Errorf("无 runtime 时不应记录 runtime cache_hits：%v", got1.CacheHits)
	}

	got2, log2 := runJob(t, r, fs, makeSpec(2,
		&runnerv1.ToolCache{Name: "tc-empty", Env: "TC_EMPTY"},
		&runnerv1.ToolCache{Name: "tc-a", Env: "TC_A"},
	))
	wantOutcome(t, got2, log2, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if hit, ok := got2.CacheHits["git"]; !ok || !hit {
		t.Errorf("第二次命中 bare 镜像 cache_hits[git] = (%v, %v)，期望 (true, true)", hit, ok)
	}
	if hit, ok := got2.CacheHits["toolcache"]; !ok || !hit {
		t.Errorf("至少一个 toolcache 非空时 cache_hits[toolcache] = (%v, %v)，期望 (true, true)", hit, ok)
	}
}

func TestExecuteProfileCacheHitsRuntime(t *testing.T) {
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
		fileName = "node-v24.25.0-" + np + ".zip"
		tarball = testNodeZip(t, "node-v24.25.0-"+np)
	} else {
		np := runtime.GOOS + "-" + arch
		fileName = "node-v24.25.0-" + np + ".tar.gz"
		tarball = testNodeTarGz(t, "node-v24.25.0-"+np, "#!/bin/sh\necho ok\n")
	}
	sumBytes := sha256.Sum256(tarball)
	sumHex := hex.EncodeToString(sumBytes[:])
	nodeDigest := cas.Digest(tarball)

	mirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/node/v24.25.0/SHASUMS256.txt":
			_, _ = w.Write([]byte(sumHex + "  " + fileName + "\n"))
		case "/node/v24.25.0/" + fileName:
			_, _ = w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mirror.Close)

	fs := newFakeServer(t)
	cacheDir := t.TempDir()
	r := newTestRunner(t, fs, func(c *Config) {
		c.CacheDir = cacheDir
		c.RuntimeSources = toolchain.Sources{Node: mirror.URL + "/node"}
	})

	preDigest := cas.Digest([]byte("preinstalled-go-rt"))
	preHex := strings.TrimPrefix(preDigest, cas.DigestPrefix)
	preDir := r.cfg.path(rtDirName, preHex)
	metaBytes, err := json.Marshal(toolchain.Meta{
		Name: "go", Version: "1.24.0", Platform: plat, Digest: preDigest,
		Env: map[string]toolchain.EnvSpec{"GOROOT": {Path: "."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(preDir, ".kiln-runtime.json"), string(metaBytes))

	step := bash("ok", "true")
	if runtime.GOOS == "windows" {
		step = &runnerv1.Step{Name: "ok", Run: "exit 0"}
	}

	// 1) 一个预装命中 + 一个冷下载：runtime 应为 false
	spec1 := hostJob(1, step)
	spec1.Runtimes = []*runnerv1.RuntimeRef{
		{Name: "go", Version: "1.24.0", Platform: plat, Digest: preDigest},
		{Name: "node", Version: "24.25.0", Platform: plat, Digest: nodeDigest},
	}
	got1, log1 := runJob(t, r, fs, spec1)
	wantOutcome(t, got1, log1, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if hit, ok := got1.CacheHits["runtime"]; !ok || hit {
		t.Errorf("存在下载安装时 cache_hits[runtime] = (%v, %v)，期望 (false, true)", hit, ok)
	}

	// 2) 全部命中（预装 + 本地缓存）：runtime 应为 true
	spec2 := hostJob(2, step)
	spec2.Runtimes = []*runnerv1.RuntimeRef{
		{Name: "go", Version: "1.24.0", Platform: plat, Digest: preDigest},
		{Name: "node", Version: "24.25.0", Platform: plat, Digest: nodeDigest},
	}
	got2, log2 := runJob(t, r, fs, spec2)
	wantOutcome(t, got2, log2, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if hit, ok := got2.CacheHits["runtime"]; !ok || !hit {
		t.Errorf("全部本地/预装命中时 cache_hits[runtime] = (%v, %v)，期望 (true, true)", hit, ok)
	}
}

func fakeOCIProfileDocker(t *testing.T, stepExitCode int, oomKilled bool, containerID string) (bin, callsLog string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake docker 脚本需要 /bin/sh")
	}
	dir := t.TempDir()
	bin = filepath.Join(dir, "docker")
	callsLog = filepath.Join(dir, "calls.log")
	pulledFlag := filepath.Join(dir, "pulled")
	oomVal := "false"
	if oomKilled {
		oomVal = "true"
	}
	script := `#!/bin/sh
printf '%s\n' "$*" >> '` + callsLog + `'
case "$1 $2" in
"info --format") echo "27.0.0" ;;
"image inspect")
  case "$*" in
  *pull-needed*)
    if [ ! -f '` + pulledFlag + `' ]; then exit 1; fi
    case "$*" in
    *Config.User*) echo "" ;;
    *Config.Env*) printf 'PATH=/img/bin:/usr/bin\n' ;;
    *) echo sha256:pulled ;;
    esac ;;
  *Config.User*) echo "" ;;
  *Config.Env*) printf 'PATH=/img/bin:/usr/bin\n' ;;
  *) echo sha256:cached ;;
  esac ;;
"pull -q")
  : > '` + pulledFlag + `' ;;
"run -d")
  echo '` + containerID + `' ;;
"inspect --format")
  case "$*" in
  *OOMKilled*) echo '` + oomVal + `' ;;
  *{{.Id}}*) echo '` + containerID + `' ;;
  *) echo "running healthy" ;;
  esac ;;
"exec "*)
  case "$*" in
  *"test -f /kiln/tmp/.kiln-mount-check"*) exit 0 ;;
  *) exit ` + strconv.Itoa(stepExitCode) + ` ;;
  esac ;;
esac
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, callsLog
}

func TestExecuteProfileCacheHitsOCIImage(t *testing.T) {
	t.Parallel()
	docker, _ := fakeOCIProfileDocker(t, 0, false, "0123456789abcdef0123456789abcdef")

	t.Run("本地镜像命中", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		r := newTestRunner(t, fs, func(c *Config) { c.Docker = docker })
		spec := hostJob(1, bash("build", "true"))
		spec.Executor = &runnerv1.ExecutorSpec{Kind: "oci", Image: "cached@sha256:abc", Platform: otherPlatform}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
		if hit, ok := got.CacheHits["image"]; !ok || !hit {
			t.Errorf("本地镜像命中时 cache_hits[image] = (%v, %v)，期望 (true, true)", hit, ok)
		}
	})

	t.Run("触发pull未命中", func(t *testing.T) {
		t.Parallel()
		dockerPull, _ := fakeOCIProfileDocker(t, 0, false, "0123456789abcdef0123456789abcdef")
		fs := newFakeServer(t)
		r := newTestRunner(t, fs, func(c *Config) { c.Docker = dockerPull })
		spec := hostJob(2, bash("build", "true"))
		spec.Executor = &runnerv1.ExecutorSpec{Kind: "oci", Image: "pull-needed@sha256:def", Platform: otherPlatform}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
		if hit, ok := got.CacheHits["image"]; !ok || hit {
			t.Errorf("触发 pull 时 cache_hits[image] = (%v, %v)，期望 (false, true)", hit, ok)
		}
	})
}

func TestExecuteOCIOOMDetection(t *testing.T) {
	t.Parallel()
	const cid = "aabbccddeeff00112233445566778899"

	t.Run("step退出码137且OOMKilled为true判为user.oom", func(t *testing.T) {
		t.Parallel()
		docker, callsLog := fakeOCIProfileDocker(t, 137, true, cid)
		fs := newFakeServer(t)
		r := newTestRunner(t, fs, func(c *Config) { c.Docker = docker })
		spec := hostJob(10, bash("oom-step", "alloc"), bash("never-run", "echo should-not-run"))
		spec.Executor = &runnerv1.ExecutorSpec{Kind: "oci", Image: "cached@sha256:abc", Platform: otherPlatform}
		spec.Resources = &runnerv1.Resources{Cpu: 2, MemoryBytes: 512 << 20}

		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_FAILED, classUserOOM)
		if !got.OomKilled {
			t.Error("OomKilled 应为 true")
		}
		if got.ExitCode != 137 {
			t.Errorf("ExitCode = %d，期望 137", got.ExitCode)
		}
		if !strings.Contains(got.Message, "OOM") || !strings.Contains(got.Message, "容器上限") {
			t.Errorf("Message 应包含 OOM 与容器上限说明：%q", got.Message)
		}
		if !strings.Contains(log, "OOM") || !strings.Contains(log, "容器上限") {
			t.Errorf("日志应包含 OOM 与容器上限说明：\n%s", log)
		}
		if strings.Contains(log, "never-run") {
			t.Errorf("OOM 后不应继续执行后续 step：\n%s", log)
		}
		calls := dockerCalls(t, callsLog)
		inspectIdx := slices.Index(calls, "inspect --format {{.State.OOMKilled}} kiln-10")
		rmIdx := slices.Index(calls, "rm -f -v kiln-10")
		if inspectIdx < 0 || rmIdx < 0 || inspectIdx >= rmIdx {
			t.Errorf("应在 rm 容器之前执行 OOMKilled inspect：calls = %v", calls)
		}
	})

	t.Run("非137退出码但在destroy前检出OOMKilled仍判为user.oom", func(t *testing.T) {
		t.Parallel()
		docker, callsLog := fakeOCIProfileDocker(t, 2, true, cid)
		fs := newFakeServer(t)
		r := newTestRunner(t, fs, func(c *Config) { c.Docker = docker })
		spec := hostJob(11, bash("compile", "make"))
		spec.Executor = &runnerv1.ExecutorSpec{Kind: "oci", Image: "cached@sha256:abc", Platform: otherPlatform}
		spec.Resources = &runnerv1.Resources{Cpu: 2, MemoryBytes: 1 << 30}

		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_FAILED, classUserOOM)
		if !got.OomKilled {
			t.Error("OomKilled 应为 true")
		}
		if !strings.Contains(got.Message, "OOM") || !strings.Contains(got.Message, "容器上限") {
			t.Errorf("Message 应包含 OOM 与容器上限说明：%q", got.Message)
		}
		if !strings.Contains(log, "OOM") {
			t.Errorf("日志应包含 OOM 说明：\n%s", log)
		}
		calls := dockerCalls(t, callsLog)
		inspectIdx := slices.Index(calls, "inspect --format {{.State.OOMKilled}} kiln-11")
		rmIdx := slices.Index(calls, "rm -f -v kiln-11")
		if inspectIdx < 0 || rmIdx < 0 || inspectIdx >= rmIdx {
			t.Errorf("destroy 应在 rm 容器之前检测 OOMKilled：calls = %v", calls)
		}
	})

	t.Run("退出码137但OOMKilled为false判为普通user失败", func(t *testing.T) {
		t.Parallel()
		docker, _ := fakeOCIProfileDocker(t, 137, false, cid)
		fs := newFakeServer(t)
		r := newTestRunner(t, fs, func(c *Config) { c.Docker = docker })
		spec := hostJob(12, bash("killed", "kill -9 $$"))
		spec.Executor = &runnerv1.ExecutorSpec{Kind: "oci", Image: "cached@sha256:abc", Platform: otherPlatform}

		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_FAILED, classUser)
		if got.OomKilled {
			t.Error("非 OOM 时 OomKilled 应为 false")
		}
		if got.ExitCode != 137 {
			t.Errorf("ExitCode = %d，期望 137", got.ExitCode)
		}
	})
}

func TestReadCgroupPeakMemory(t *testing.T) {
	t.Parallel()
	const cid = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	cases := []struct {
		name string
		rel  string
		body string
		want int64
	}{
		{
			name: "cgroup v2 systemd",
			rel:  filepath.Join("system.slice", "docker-"+cid+".scope", "memory.peak"),
			body: "268435456\n",
			want: 268435456,
		},
		{
			name: "cgroup v2 cgroupfs",
			rel:  filepath.Join("docker", cid, "memory.peak"),
			body: "134217728\n",
			want: 134217728,
		},
		{
			name: "cgroup v1 systemd",
			rel:  filepath.Join("memory", "system.slice", "docker-"+cid+".scope", "memory.max_usage_in_bytes"),
			body: "67108864\n",
			want: 67108864,
		},
		{
			name: "cgroup v1 cgroupfs",
			rel:  filepath.Join("memory", "docker", cid, "memory.max_usage_in_bytes"),
			body: "33554432\n",
			want: 33554432,
		},
		{
			name: "自定义层级回退遍历",
			rel:  filepath.Join("kiln.slice", "nested", "docker-"+cid+".scope", "memory.peak"),
			body: "536870912\n",
			want: 536870912,
		},
		{
			name: "非法数值静默回退0",
			rel:  filepath.Join("docker", cid, "memory.peak"),
			body: "max\n",
			want: 0,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			mustWrite(t, filepath.Join(root, c.rel), c.body)
			if got := readCgroupPeakMemory(root, cid); got != c.want {
				t.Errorf("readCgroupPeakMemory = %d，期望 %d", got, c.want)
			}
		})
	}

	if got := readCgroupPeakMemory(t.TempDir(), "../escape"); got != 0 {
		t.Errorf("非法容器 ID 应返回 0，实际 %d", got)
	}
	if got := readCgroupPeakMemory(t.TempDir(), ""); got != 0 {
		t.Errorf("空容器 ID 应返回 0，实际 %d", got)
	}
}

func TestOCIExecPeakMemoryAndOOMMessage(t *testing.T) {
	t.Parallel()
	const cid = "deadbeef0123456789abcdef01234567"
	docker, _ := fakeOCIProfileDocker(t, 137, true, cid)
	cgroupDir := t.TempDir()
	mustWrite(t, filepath.Join(cgroupDir, "system.slice", "docker-"+cid+".scope", "memory.peak"), "536870912\n")

	d := newTestDirs(t)
	log := newTestShipper(t, newFakeServer(t))
	defer log.Close()

	spec := ociSpec()
	spec.Resources = &runnerv1.Resources{Cpu: 1, MemoryBytes: 512 << 20}
	o := newOCIExec(docker, d, spec, testRunnerID)
	o.peakMemFn = func(id string) int64 { return readCgroupPeakMemory(cgroupDir, id) }

	if err := o.prepare(t.Context(), log); err != nil {
		t.Fatal(err)
	}
	code, err := o.run(t.Context(), stepSpec{index: 0, script: "alloc"}, &bytes.Buffer{})
	if code != 137 {
		t.Fatalf("code = %d，期望 137", code)
	}
	ue, ok := errors.AsType[*userError](err)
	if !ok || ue.class != classUserOOM {
		t.Fatalf("期望 classUserOOM userError，实际 %v", err)
	}
	if !strings.Contains(ue.msg, "峰值内存") || !strings.Contains(ue.msg, "容器上限") {
		t.Errorf("OOM 消息应包含峰值内存与容器上限：%q", ue.msg)
	}
	o.destroy(t.Context())
	st := o.stats()
	if !st.oomKilled || st.peakMemoryBytes != 536870912 {
		t.Errorf("stats = %+v，期望 oomKilled=true peakMemoryBytes=536870912", st)
	}
}

func TestRusageMaxRSSBytes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		goos   string
		maxRSS int64
		want   int64
	}{
		{goos: "darwin", maxRSS: 16 * 1024 * 1024, want: 16 * 1024 * 1024},
		{goos: "linux", maxRSS: 16384, want: 16384 * 1024},
		{goos: "darwin", maxRSS: 0, want: 0},
		{goos: "linux", maxRSS: -1, want: 0},
	}
	for _, c := range cases {
		if got := rusageMaxRSSBytes(c.maxRSS, c.goos); got != c.want {
			t.Errorf("rusageMaxRSSBytes(%d, %q) = %d，期望 %d", c.maxRSS, c.goos, got, c.want)
		}
	}
}

func TestHostExecMultiStepPeakMemory(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Unix Rusage Maxrss 采集测试")
	}
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("s1", "true"), bash("s2", "echo done"))
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if got.PeakMemoryBytes <= 0 {
		t.Errorf("多 step host job 的 PeakMemoryBytes = %d，期望 > 0", got.PeakMemoryBytes)
	}
}

func TestResultFromErrUserOOM(t *testing.T) {
	t.Parallel()
	err := infra(classExec, &userError{class: classUserOOM, exitCode: 137, msg: "容器内存超限"})
	res := resultFromErr(err)
	if res.outcome != runnerv1.Outcome_OUTCOME_FAILED || res.class != classUserOOM || res.exitCode != 137 {
		t.Errorf("resultFromErr = %+v，期望 OUTCOME_FAILED / %q / 137", res, classUserOOM)
	}
}
