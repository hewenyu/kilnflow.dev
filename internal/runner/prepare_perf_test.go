package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/actionkey"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
	"github.com/hewenyu/kilnflow.dev/internal/toolchain"
)

// fakeQuotaDocker 生成假 docker：记录全部调用并在执行 step 时输出宿主机的 kiln-env-0.sh，
// 供测试同时验证 docker run 的资源配额参数与容器内注入的 KILN_CPU_COUNT。
func fakeQuotaDocker(t *testing.T, workRoot string) (bin, callsLog string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake docker 脚本需要 /bin/sh")
	}
	dir := t.TempDir()
	bin = filepath.Join(dir, "docker")
	callsLog = filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> '` + callsLog + `'
case "$1 $2" in
"info --format") echo "27.0.0" ;;
"image inspect")
  case "$*" in
  *Config.User*) echo "" ;;
  *Config.Env*) printf 'PATH=/img/bin:/usr/bin\n' ;;
  *) echo sha256:cached ;;
  esac ;;
"inspect --format")
  case "$*" in
  *OOMKilled*) echo "false" ;;
  *) echo "running healthy" ;;
  esac ;;
"run -d")
  echo "cid-quota" ;;
"exec "*)
  case "$*" in
  *"test -f /kiln/tmp/.kiln-mount-check"*) exit 0 ;;
  *)
    if [ -f '` + filepath.Join(workRoot, attemptTmpDir, stepEnvName(0)) + `' ]; then
      cat '` + filepath.Join(workRoot, attemptTmpDir, stepEnvName(0)) + `'
    fi
    exit 0 ;;
  esac ;;
esac
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, callsLog
}

func TestExecuteOCIUnifiedQuotas(t *testing.T) {
	t.Parallel()
	const gib = int64(1 << 30)
	cases := []struct {
		name        string
		ephemeral   bool
		cap         runnerCapacity
		services    []*runnerv1.Service
		jobEnv      map[string]string
		wantRunArgs []string
		wantCPUEnv  string
	}{
		{
			name:        "弹性机4C8G释放全核并扣留1GiB安全垫",
			ephemeral:   true,
			cap:         runnerCapacity{machine: runnerResources{cpu: 4, memory: 8 * gib}},
			wantRunArgs: []string{"--cpus 4.00", "--memory 7516192768"},
			wantCPUEnv:  "export KILN_CPU_COUNT='4'",
		},
		{
			name:        "弹性机4C8G含service额外扣留512MiB",
			ephemeral:   true,
			cap:         runnerCapacity{machine: runnerResources{cpu: 4, memory: 8 * gib}},
			services:    []*runnerv1.Service{{Name: "db", Image: "postgres:16"}},
			wantRunArgs: []string{"--cpus 4.00", "--memory 6979321856"},
			wantCPUEnv:  "export KILN_CPU_COUNT='4'",
		},
		{
			name:        "常驻机4C8G同样释放全核与安全内存",
			ephemeral:   false,
			cap:         runnerCapacity{machine: runnerResources{cpu: 4, memory: 8 * gib}},
			wantRunArgs: []string{"--cpus 4.00", "--memory 7516192768"},
			wantCPUEnv:  "export KILN_CPU_COUNT='4'",
		},
		{
			name:      "常驻机8C16G遵守reserve与services预留",
			ephemeral: false,
			cap: runnerCapacity{
				machine:  runnerResources{cpu: 8, memory: 16 * gib},
				reserved: runnerResources{cpu: 2, memory: 4 * gib},
			},
			services:    []*runnerv1.Service{{Name: "db", Image: "postgres:16"}},
			wantRunArgs: []string{"--cpus 6.00", "--memory 12348030976"},
			wantCPUEnv:  "export KILN_CPU_COUNT='6'",
		},
		{
			name:        "用户显式设置KILN_CPU_COUNT时保留用户值",
			ephemeral:   true,
			cap:         runnerCapacity{machine: runnerResources{cpu: 4, memory: 8 * gib}},
			jobEnv:      map[string]string{"KILN_CPU_COUNT": "2"},
			wantRunArgs: []string{"--cpus 4.00", "--memory 7516192768"},
			wantCPUEnv:  "export KILN_CPU_COUNT='2'",
		},
	}

	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			attemptID := int64(100 + i)
			fs := newFakeServer(t)
			r := newTestRunner(t, fs, func(cfg *Config) {
				cfg.ReserveCPU = 0
				cfg.ReserveMemory = "0"
			})
			docker, callsLog := fakeQuotaDocker(t, r.workDir(attemptID))
			r.cfg.Docker = docker
			r.ephemeral = EphemeralOptions{Enabled: c.ephemeral}
			r.capacityOverride = &c.cap

			spec := hostJob(attemptID, bash("check", "true"))
			spec.Executor = &runnerv1.ExecutorSpec{Kind: "oci", Image: "golang@sha256:abc", Platform: otherPlatform}
			spec.Resources = &runnerv1.Resources{Cpu: 2, MemoryBytes: 4 * gib}
			spec.Services = c.services
			spec.Env = c.jobEnv

			got, log := runJob(t, r, fs, spec)
			wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")

			var jobRun string
			for _, line := range dockerCalls(t, callsLog) {
				if strings.HasPrefix(line, "run -d --name ") && strings.Contains(line, "--entrypoint sleep") {
					jobRun = line
				}
			}
			if jobRun == "" {
				t.Fatalf("未找到主容器 docker run 调用：%v", dockerCalls(t, callsLog))
			}
			for _, want := range c.wantRunArgs {
				if !strings.Contains(jobRun, want) {
					t.Errorf("docker run 参数缺少 %q：\n  %s", want, jobRun)
				}
			}
			if !strings.Contains(log, c.wantCPUEnv) {
				t.Errorf("step 环境变量中缺少 %q：\n%s", c.wantCPUEnv, log)
			}
		})
	}
}

// buildNodeRuntimeFixture 生成一个可供 toolchain.Installer 下载验证的 Node runtime 压缩包与镜像端点。
func buildNodeRuntimeFixture(t *testing.T, onRequest func(*http.Request)) (mirrorURL, digest string) {
	t.Helper()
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
	sum := sha256.Sum256(tarball)
	sumHex := hex.EncodeToString(sum[:])
	digest = cas.Digest(tarball)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if onRequest != nil {
			onRequest(req)
		}
		if req.Context().Err() != nil {
			return
		}
		switch req.URL.Path {
		case "/node/v24.25.0/SHASUMS256.txt":
			_, _ = w.Write([]byte(sumHex + "  " + fileName + "\n"))
		case "/node/v24.25.0/" + fileName:
			_, _ = w.Write(tarball)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/node", digest
}

func putServerFetchFixture(t *testing.T, fs *fakeServer, files map[string]string) string {
	t.Helper()
	entries := make([]cas.FileEntry, 0, len(files))
	fs.mu.Lock()
	for p, content := range files {
		b := []byte(content)
		d := cas.Digest(b)
		fs.blobs[d] = b
		entries = append(entries, cas.FileEntry{Path: p, Digest: d, Size: int64(len(b))})
	}
	mb, err := actionkey.Canonical(cas.OutputManifest{Schema: cas.OutputSchema, Files: entries})
	if err != nil {
		fs.mu.Unlock()
		t.Fatal(err)
	}
	md := cas.Digest(mb)
	fs.blobs[md] = mb
	fs.mu.Unlock()
	return md
}

type prepareBarrier struct {
	delay         time.Duration
	arrived       chan string
	release       chan struct{}
	allOverlapped atomic.Bool
	enteredFile   string
	releaseFile   string
	doneFile      string

	windowMu   sync.Mutex
	firstEnter time.Time
	lastLeave  time.Time
}

func newPrepareBarrier(t *testing.T, total int, delay time.Duration) *prepareBarrier {
	t.Helper()
	dir := t.TempDir()
	b := &prepareBarrier{
		delay:       delay,
		arrived:     make(chan string, total),
		release:     make(chan struct{}),
		enteredFile: filepath.Join(dir, "docker.entered"),
		releaseFile: filepath.Join(dir, "docker.release"),
		doneFile:    filepath.Join(dir, "docker.done"),
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go b.watchDocker(ctx)
	go b.coordinate(ctx, total)
	return b
}

func (b *prepareBarrier) recordEnter() {
	now := time.Now()
	b.windowMu.Lock()
	if b.firstEnter.IsZero() || now.Before(b.firstEnter) {
		b.firstEnter = now
	}
	b.windowMu.Unlock()
}

func (b *prepareBarrier) recordLeave() {
	now := time.Now()
	b.windowMu.Lock()
	if now.After(b.lastLeave) {
		b.lastLeave = now
	}
	b.windowMu.Unlock()
}

func (b *prepareBarrier) elapsed() time.Duration {
	b.windowMu.Lock()
	defer b.windowMu.Unlock()
	return b.lastLeave.Sub(b.firstEnter)
}

func (b *prepareBarrier) watchDocker(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	entered := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !entered {
				if _, err := os.Stat(b.enteredFile); err == nil {
					entered = true
					b.recordEnter()
					b.arrived <- "oci"
				}
				continue
			}
			if _, err := os.Stat(b.doneFile); err == nil {
				b.recordLeave()
				return
			}
		}
	}
}

func (b *prepareBarrier) coordinate(ctx context.Context, total int) {
	seen := map[string]bool{}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for len(seen) < total {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			return
		case name := <-b.arrived:
			seen[name] = true
		}
	}
	b.allOverlapped.Store(true)
	_ = os.WriteFile(b.releaseFile, []byte("go"), 0o644)
	close(b.release)
}

func (b *prepareBarrier) wait(ctx context.Context, name string) {
	b.recordEnter()
	b.arrived <- name
	select {
	case <-b.release:
	case <-ctx.Done():
		return
	}
	select {
	case <-time.After(b.delay):
	case <-ctx.Done():
		return
	}
	b.recordLeave()
}

func fakeParallelDocker(t *testing.T, wsDir string, b *prepareBarrier) (bin, callsLog string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "docker")
	callsLog = filepath.Join(dir, "calls.log")
	pulledFlag := filepath.Join(dir, "pulled")
	script := `#!/bin/sh
printf '%s\n' "$*" >> '` + callsLog + `'
case "$1 $2" in
"info --format") echo "27.0.0" ;;
"image inspect")
  if [ ! -f '` + pulledFlag + `' ]; then exit 1; fi
  case "$*" in
  *Config.User*) echo "" ;;
  *Config.Env*) printf 'PATH=/img/bin:/usr/bin\n' ;;
  *) echo sha256:pulled ;;
  esac ;;
"pull -q")
  : > '` + b.enteredFile + `'
  while [ ! -f '` + b.releaseFile + `' ]; do sleep 0.01; done
  sleep 0.25
  : > '` + b.doneFile + `'
  : > '` + pulledFlag + `' ;;
"run -d")
  echo "cid-parallel" ;;
"inspect --format")
  case "$*" in
  *OOMKilled*) echo "false" ;;
  *) echo "running healthy" ;;
  esac ;;
"exec "*)
  case "$*" in
  *"test -f /kiln/tmp/.kiln-mount-check"*) exit 0 ;;
  *)
    printf 'SHARED=%s\n' "$(cat '` + filepath.Join(wsDir, "shared.txt") + `')"
    printf 'SOURCE_ONLY=%s\n' "$(cat '` + filepath.Join(wsDir, "source-only.txt") + `')"
    printf 'FROM_CAS=%s\n' "$(cat '` + filepath.Join(wsDir, "from-cas.txt") + `')"
    exit 0 ;;
  esac ;;
esac
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _ = dockerOutput(t.Context(), bin, "info", "--format", "{{.ServerVersion}}")
	_ = os.Remove(callsLog)
	return bin, callsLog
}

func writePreinstalledGoRuntime(t *testing.T, r *Runner, plat, digest string) {
	t.Helper()
	preHex := strings.TrimPrefix(digest, cas.DigestPrefix)
	preDir := r.cfg.path(rtDirName, preHex)
	metaBytes, err := json.Marshal(toolchain.Meta{
		Name: "go", Version: "1.24.0", Platform: plat, Digest: digest,
		Env: map[string]toolchain.EnvSpec{"GOROOT": {Path: "."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(preDir, ".kiln-runtime.json"), string(metaBytes))
}

func TestExecuteParallelPrepareFourWaysOverlap(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("假 docker 脚本需要 /bin/sh")
	}

	repo, _ := newTestRepo(t)
	sha := commitFiles(t, repo, map[string]string{
		"source-only.txt": "from-source\n",
		"shared.txt":      "from-source\n",
	})

	const perPathDelay = 250 * time.Millisecond
	barrier := newPrepareBarrier(t, 4, perPathDelay)

	var rtOnce sync.Once
	nodeMirror, nodeDigest := buildNodeRuntimeFixture(t, func(req *http.Request) {
		rtOnce.Do(func() { barrier.wait(req.Context(), "runtime") })
	})

	fs := newFakeServer(t)
	var srcOnce sync.Once
	fs.issueCtxHook = func(ctx context.Context, _ *runnerv1.IssueGitTokenRequest) error {
		srcOnce.Do(func() { barrier.wait(ctx, "source") })
		return ctx.Err()
	}
	var casOnce sync.Once
	fs.prepareDownloadHook = func(ctx context.Context, _ *runnerv1.PrepareDownloadRequest) error {
		casOnce.Do(func() { barrier.wait(ctx, "cas") })
		return ctx.Err()
	}

	manifestDigest := putServerFetchFixture(t, fs, map[string]string{
		"shared.txt":   "from-fetch\n",
		"from-cas.txt": "cas-data\n",
	})

	cacheDir := t.TempDir()
	r := newTestRunner(t, fs, func(c *Config) {
		c.CacheDir = cacheDir
		c.RuntimeSources = toolchain.Sources{Node: nodeMirror}
	})

	wsDir := filepath.Join(r.workDir(1), attemptWorkspaceDir)
	dockerBin, dockerLog := fakeParallelDocker(t, wsDir, barrier)
	r.cfg.Docker = dockerBin

	plat := runnerkit.NativePlatform()
	preDigest := cas.Digest([]byte("preinstalled-go-rt-parallel"))
	writePreinstalledGoRuntime(t, r, plat, preDigest)

	spec := hostJob(1, bash("verify", "true"))
	spec.Executor = &runnerv1.ExecutorSpec{Kind: "oci", Image: "golang@sha256:parallel", Platform: otherPlatform}
	spec.Source = &runnerv1.Source{RepoId: 88, Repository: "acme/parallel", CloneUrl: repo, Sha: sha}
	spec.Runtimes = []*runnerv1.RuntimeRef{
		{Name: "go", Version: "1.24.0", Platform: plat, Digest: preDigest},
		{Name: "node", Version: "24.25.0", Platform: plat, Digest: nodeDigest},
	}
	spec.Fetch = []*runnerv1.FetchSpec{
		{From: "upstream.out", To: "", ManifestDigest: manifestDigest},
	}

	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")

	if !barrier.allOverlapped.Load() {
		t.Fatal("准备阶段 4 路（源码、OCI 镜像、runtime、CAS 预下载）未能同时进入并发屏障")
	}
	if !strings.Contains(log, "SHARED=from-fetch") || !strings.Contains(log, "SOURCE_ONLY=from-source") || !strings.Contains(log, "FROM_CAS=cas-data") {
		t.Errorf("上游 CAS 输出应在源码检出之后落盘工作区：\n%s", log)
	}

	var jobRun string
	for _, line := range dockerCalls(t, dockerLog) {
		if strings.HasPrefix(line, "run -d --name kiln-1 ") {
			jobRun = line
		}
	}
	goIdx := strings.Index(jobRun, ":/opt/kiln/rt/go:ro")
	nodeIdx := strings.Index(jobRun, ":/opt/kiln/rt/node:ro")
	if goIdx < 0 || nodeIdx < 0 || goIdx >= nodeIdx {
		t.Errorf("runtime 挂载顺序应保持 spec 声明顺序（go 在 node 之前）：%s", jobRun)
	}
	for _, k := range []string{cacheHitGit, cacheHitImage, cacheHitRuntime} {
		if hit, ok := got.CacheHits[k]; !ok || hit {
			t.Errorf("cache_hits[%s] = (%v, %v)，期望 (false, true)", k, hit, ok)
		}
	}
	if got.PrepareMs < int64(perPathDelay/time.Millisecond) {
		t.Errorf("PrepareMs = %dms，应至少包含单路延迟 %dms", got.PrepareMs, perPathDelay/time.Millisecond)
	}
	if windowElapsed, sumDelay := barrier.elapsed(), 4*perPathDelay; windowElapsed >= sumDelay {
		t.Errorf("4 路并发窗口耗时 %s，未小于 4 路串行延迟之和 %s", windowElapsed, sumDelay)
	}
}

func TestExecuteParallelPrepareCancelsPeersOnFailure(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("假 docker 脚本需要 /bin/sh")
	}

	cases := []struct {
		name      string
		failPath  string
		wantClass string
	}{
		{name: "CAS预下载失败取消其余并发路", failPath: "cas", wantClass: classFetch},
		{name: "OCI镜像拉取失败取消其余并发路", failPath: "oci", wantClass: classPrepare},
		{name: "Runtime下载失败取消其余并发路", failPath: "runtime", wantClass: classRuntime},
	}

	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			repo, _ := newTestRepo(t)
			sha := runGit(t, repo, "", "rev-parse", "HEAD")

			peersStarted := make(chan string, 3)
			peersReady := make(chan struct{})
			var cancelledPeers atomic.Int32

			ctxWatch, cancelWatch := context.WithCancel(t.Context())
			defer cancelWatch()
			go func() {
				seen := map[string]bool{}
				for len(seen) < 2 {
					select {
					case <-ctxWatch.Done():
						return
					case name := <-peersStarted:
						seen[name] = true
					}
				}
				close(peersReady)
			}()

			fs := newFakeServer(t)
			var srcOnce sync.Once
			fs.issueCtxHook = func(ctx context.Context, _ *runnerv1.IssueGitTokenRequest) error {
				srcOnce.Do(func() { peersStarted <- "source" })
				<-ctx.Done()
				cancelledPeers.Add(1)
				return ctx.Err()
			}

			var rtOnce sync.Once
			rtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if c.failPath == "runtime" {
					select {
					case <-peersReady:
					case <-req.Context().Done():
						return
					case <-time.After(3 * time.Second):
					}
					http.Error(w, "mirror error", http.StatusInternalServerError)
					return
				}
				rtOnce.Do(func() { peersStarted <- "runtime" })
				<-req.Context().Done()
				cancelledPeers.Add(1)
			}))
			t.Cleanup(rtSrv.Close)

			var casOnce sync.Once
			fs.prepareDownloadHook = func(ctx context.Context, _ *runnerv1.PrepareDownloadRequest) error {
				if c.failPath == "cas" {
					select {
					case <-peersReady:
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(3 * time.Second):
					}
					return connect.NewError(connect.CodeNotFound, errors.New("上游对象缺失"))
				}
				casOnce.Do(func() { peersStarted <- "cas" })
				<-ctx.Done()
				cancelledPeers.Add(1)
				return ctx.Err()
			}

			dockerDir := t.TempDir()
			dockerBin := filepath.Join(dockerDir, "docker")
			dockerReadyFile := filepath.Join(dockerDir, "ready")
			go func() {
				select {
				case <-peersReady:
					_ = os.WriteFile(dockerReadyFile, []byte("go"), 0o644)
				case <-ctxWatch.Done():
				}
			}()

			var pullBody string
			if c.failPath == "oci" {
				pullBody = `while [ ! -f '` + dockerReadyFile + `' ]; do sleep 0.01; done; echo "pull failed" >&2; exit 1`
			} else {
				pullBody = `exec sleep 30`
			}
			dockerScript := `#!/bin/sh
case "$1 $2" in
"info --format") echo "27.0.0" ;;
"image inspect") exit 1 ;;
"pull -q") ` + pullBody + ` ;;
esac
exit 0
`
			if err := os.WriteFile(dockerBin, []byte(dockerScript), 0o755); err != nil {
				t.Fatal(err)
			}

			r := newTestRunner(t, fs, func(cfg *Config) {
				cfg.Docker = dockerBin
				cfg.RuntimeSources = toolchain.Sources{Node: rtSrv.URL + "/node"}
			})

			spec := hostJob(int64(200+i), bash("never", "echo should-not-run"))
			spec.Executor = &runnerv1.ExecutorSpec{Kind: "oci", Image: "broken@sha256:fail", Platform: otherPlatform}
			spec.Source = &runnerv1.Source{RepoId: int64(90 + i), Repository: "acme/cancel", CloneUrl: repo, Sha: sha}
			spec.Runtimes = []*runnerv1.RuntimeRef{
				{Name: "node", Version: "24.25.0", Platform: runnerkit.NativePlatform(), Digest: cas.Digest([]byte("fake-node"))},
			}
			spec.Fetch = []*runnerv1.FetchSpec{
				{From: "upstream.out", To: "deps", ManifestDigest: cas.Digest([]byte("fake-manifest"))},
			}

			start := time.Now()
			got, log := runJob(t, r, fs, spec)
			elapsed := time.Since(start)
			wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, c.wantClass)
			if elapsed > 5*time.Second {
				t.Errorf("一路失败后未及时取消其余并发路，耗时 %s", elapsed)
			}
			if cancelledPeers.Load() < 2 {
				t.Errorf("至少应取消 2 路阻塞的并发准备，实际仅取消 %d 路", cancelledPeers.Load())
			}
			if strings.Contains(log, "should-not-run") {
				t.Errorf("准备失败后不应执行 step：\n%s", log)
			}
		})
	}
}

func TestExecuteHostParallelPrepareAndCPUCount(t *testing.T) {
	t.Parallel()
	repo, _ := newTestRepo(t)
	sha := commitFiles(t, repo, map[string]string{
		"shared.txt": "from-source\n",
	})

	arrived := make(chan string, 3)
	release := make(chan struct{})
	var overlapped atomic.Bool

	ctxWatch, cancelWatch := context.WithCancel(t.Context())
	defer cancelWatch()
	go func() {
		seen := map[string]bool{}
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for len(seen) < 3 {
			select {
			case <-ctxWatch.Done():
				return
			case <-timer.C:
				return
			case name := <-arrived:
				seen[name] = true
			}
		}
		overlapped.Store(true)
		close(release)
	}()

	waitBarrier := func(ctx context.Context, name string) {
		arrived <- name
		select {
		case <-release:
		case <-ctx.Done():
		}
	}

	var rtOnce sync.Once
	nodeMirror, nodeDigest := buildNodeRuntimeFixture(t, func(req *http.Request) {
		rtOnce.Do(func() { waitBarrier(req.Context(), "runtime") })
	})

	fs := newFakeServer(t)
	var srcOnce sync.Once
	fs.issueCtxHook = func(ctx context.Context, _ *runnerv1.IssueGitTokenRequest) error {
		srcOnce.Do(func() { waitBarrier(ctx, "source") })
		return ctx.Err()
	}
	var casOnce sync.Once
	fs.prepareDownloadHook = func(ctx context.Context, _ *runnerv1.PrepareDownloadRequest) error {
		casOnce.Do(func() { waitBarrier(ctx, "cas") })
		return ctx.Err()
	}

	manifestDigest := putServerFetchFixture(t, fs, map[string]string{"shared.txt": "from-fetch\n"})

	r := newTestRunner(t, fs, func(cfg *Config) {
		cfg.RuntimeSources = toolchain.Sources{Node: nodeMirror}
	})
	r.capacityOverride = &runnerCapacity{
		machine:  runnerResources{cpu: 6, memory: 12 << 30},
		reserved: runnerResources{cpu: 2, memory: 2 << 30},
	}

	step := bash("check", `printf 'CPU=%s\nSHARED=%s\n' "$KILN_CPU_COUNT" "$(cat shared.txt)"`)
	if runtime.GOOS == "windows" {
		step = &runnerv1.Step{Name: "check", Run: `Write-Output "CPU=$env:KILN_CPU_COUNT"; Write-Output "SHARED=$(Get-Content -Raw shared.txt)"`}
	}
	spec := hostJob(301, step)
	spec.Source = &runnerv1.Source{RepoId: 120, Repository: "acme/host-parallel", CloneUrl: repo, Sha: sha}
	spec.Runtimes = []*runnerv1.RuntimeRef{
		{Name: "node", Version: "24.25.0", Platform: runnerkit.NativePlatform(), Digest: nodeDigest},
	}
	spec.Fetch = []*runnerv1.FetchSpec{
		{From: "up.out", To: "", ManifestDigest: manifestDigest},
	}

	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if !overlapped.Load() {
		t.Fatal("host 模式下源码、runtime、CAS 预下载未能并发重叠执行")
	}
	if !strings.Contains(log, "CPU=4") {
		t.Errorf("host 模式 KILN_CPU_COUNT 应为可分配核数 4：\n%s", log)
	}
	if !strings.Contains(log, "SHARED=from-fetch") {
		t.Errorf("CAS 输出应覆盖源码同名文件：\n%s", log)
	}
}
