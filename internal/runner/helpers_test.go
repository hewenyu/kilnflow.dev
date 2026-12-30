package runner

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/actionkey"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, p string) {
	t.Helper()
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

func newTestDirs(t *testing.T) *attemptDirs {
	t.Helper()
	d, err := newAttemptDirs(filepath.Join(t.TempDir(), "a"))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func runGit(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v：%v：%s", args, err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// newTestRepo 创建一个包含普通文件、可执行文件和符号链接的仓库，返回仓库目录和 tree 条目。
func newTestRepo(t *testing.T) (string, []actionkey.TreeEntry) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("需要 git")
	}
	repo := t.TempDir()
	runGit(t, repo, "", "init", "-q")
	mustWrite(t, filepath.Join(repo, "a.txt"), "hello\n")
	mustWrite(t, filepath.Join(repo, "bin", "run.sh"), "#!/bin/sh\necho run\n")
	if err := os.Chmod(filepath.Join(repo, "bin", "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, "a.txt", filepath.Join(repo, "link"))
	runGit(t, repo, "", "add", "-A")
	runGit(t, repo, "", "commit", "-q", "-m", "init")
	out := runGit(t, repo, "", "ls-tree", "-r", "-z", "--full-tree", "HEAD")
	return repo, parseLsTree([]byte(out))
}

// commitFiles 在仓库中写入文件（路径 → 内容）并提交，返回 commit sha。
func commitFiles(t *testing.T, repo string, files map[string]string) string {
	t.Helper()
	for p, c := range files {
		mustWrite(t, filepath.Join(repo, filepath.FromSlash(p)), c)
	}
	runGit(t, repo, "", "add", "-A")
	runGit(t, repo, "", "commit", "-q", "-m", "update")
	return runGit(t, repo, "", "rev-parse", "HEAD")
}

// testSeed 是测试 Runner 的 ed25519 私钥种子（固定值，签名可复现）。
var testSeed = bytes.Repeat([]byte{7}, ed25519.SeedSize)

// testProbeTimeout 是测试中探测命令的超时（Config.probeTimeout）。测试用的假 docker 等是刚写入的脚本：macOS 对新写入的
// 可执行文件第一次执行时要做系统检查，空闲时约 0.1–0.5 秒，全量 go test -race 同时链接几十个测试程序时可以超过
// runnerkit.ProbeTimeout（10 秒），所以测试给一个只防止卡死的宽松值。
const testProbeTimeout = 2 * time.Minute

// newTestRunner 创建连接到 fs 的 Runner（不经过 Enroll / New，不探测本机）。
func newTestRunner(t *testing.T, fs *fakeServer, opts ...func(*Config)) *Runner {
	t.Helper()
	cfg := &Config{Dir: t.TempDir(), MaxJobs: 2, ReserveCPU: 1, ReserveMemory: "1Gi", Docker: dockerDisabled, DiskHighWatermark: 100, probeTimeout: testProbeTimeout}
	for _, o := range opts {
		o(cfg)
	}
	key := ed25519.NewKeyFromSeed(testSeed)
	fs.mu.Lock()
	fs.pub = publicKey(t, key)
	fs.mu.Unlock()
	r := &Runner{
		cfg:     cfg,
		state:   &State{Server: fs.URL(), RunnerID: fs.runnerID, Name: "test-runner", Pool: "default"},
		c:       runnerkit.NewClient(fs.URL(), fs.runnerID, key),
		log:     slog.New(slog.DiscardHandler),
		host:    hostInfo{platforms: []string{runnerkit.NativePlatform()}, executors: []string{"host"}, totalCPU: 8, totalMem: 16 << 30},
		running: map[int64]*job{},
		done:    make(chan struct{}, 1),
		// 测试程序本身就是 kiln-runner：TestMain 按 argv[0] 和子命令分派 git 调用的命令（GitCommand）
		exe: testExe(t),
	}
	if err := os.MkdirAll(cfg.path(workDirName), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{casDirName, rtDirName, gitDirName, toolcacheDirName} {
		if err := os.MkdirAll(cfg.cachePath(d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// publicKey 返回私钥对应的公钥。
func publicKey(t *testing.T, key ed25519.PrivateKey) ed25519.PublicKey {
	t.Helper()
	pub, ok := key.Public().(ed25519.PublicKey)
	if !ok {
		t.Fatal("不是 ed25519 公钥")
	}
	return pub
}

// testEpoch 是测试 job 的 epoch。
const testEpoch = 3

// hostJob 返回在 host executor 上依次执行 steps 的 JobSpec。
func hostJob(attempt int64, steps ...*runnerv1.Step) *runnerv1.JobSpec {
	return &runnerv1.JobSpec{
		Ref:             &runnerv1.AttemptRef{AttemptId: attempt, Epoch: testEpoch},
		LeaseTtlSeconds: 60,
		Executor:        &runnerv1.ExecutorSpec{Kind: "host", Platform: runnerkit.NativePlatform()},
		Steps:           steps,
		JobId:           100 + attempt,
		RunId:           1,
		DisplayName:     "test",
		Workflow:        "ci",
	}
}

// bash 返回执行 script 的 step。
func bash(name, script string) *runnerv1.Step {
	return &runnerv1.Step{Name: name, Run: script, Shell: "bash"}
}

// runJob 直接执行 spec（不经过 Acquire），返回提交的结果和完整日志。
func runJob(t *testing.T, r *Runner, fs *fakeServer, spec *runnerv1.JobSpec) (*runnerv1.CompleteRequest, string) {
	t.Helper()
	fs.register(spec)
	r.newJob(spec).run(t.Context())
	return completedJob(fs, spec.Ref.AttemptId)
}

// completedJob 返回 attempt 最后提交的结果（没有时为 nil）和完整日志。
func completedJob(fs *fakeServer, attempt int64) (*runnerv1.CompleteRequest, string) {
	var got *runnerv1.CompleteRequest
	for _, c := range fs.completeCalls() {
		if c.Ref.AttemptId == attempt {
			got = c
		}
	}
	return got, fs.log(attempt)
}

// wantOutcome 断言结果的 outcome 和错误分类。
func wantOutcome(t *testing.T, got *runnerv1.CompleteRequest, log string, outcome runnerv1.Outcome, class string) {
	t.Helper()
	if got == nil {
		t.Fatalf("没有提交结果；日志：\n%s", logTail(log))
	}
	if got.Outcome != outcome || got.ErrorClass != class {
		t.Fatalf("结果 = %s / %q（%s），期望 %s / %q；日志：\n%s", got.Outcome, got.ErrorClass, got.Message, outcome, class, logTail(log))
	}
}

// logTail 返回日志最后的一部分，避免断言失败时输出过长。
func logTail(log string) string {
	const n = 4 << 10
	if len(log) > n {
		return "…" + log[len(log)-n:]
	}
	return log
}

// readResult 从 fs 的 CAS 中读出 result manifest，返回 输出名 → 输出 manifest。
func readResult(t *testing.T, fs *fakeServer, digest string) map[string]cas.OutputManifest {
	t.Helper()
	var rm cas.ResultManifest
	readJSONBlob(t, fs, digest, &rm)
	if rm.Schema != cas.ResultSchema {
		t.Fatalf("result manifest schema = %q", rm.Schema)
	}
	out := map[string]cas.OutputManifest{}
	for name, d := range rm.Outputs {
		var om cas.OutputManifest
		readJSONBlob(t, fs, d, &om)
		out[name] = om
	}
	return out
}

func readJSONBlob(t *testing.T, fs *fakeServer, digest string, v any) {
	t.Helper()
	b, ok := fs.blob(digest)
	if !ok {
		t.Fatalf("Server 的 CAS 中没有 %s", digest)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("解析 %s：%v", digest, err)
	}
}

// fakeDocker 在 dir 中生成一个假的 docker 命令：把每次调用的参数追加到 log 文件，
// 并按需输出 inspect 等命令的结果。返回命令路径和日志路径。
func fakeDocker(t *testing.T) (bin, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fakeDocker 需要 /bin/sh")
	}
	dir := t.TempDir()
	bin = filepath.Join(dir, "docker")
	log = filepath.Join(dir, "calls.log")
	volsDir := filepath.Join(dir, "vols")
	if err := os.MkdirAll(volsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
printf '%s\n' "$*" >> '` + log + `'
case "$1 $2" in
"info --format") echo "27.0.0" ;;
"image inspect")
  case "$*" in
  *missing*) exit 1 ;;
  *Config.User*nonroot*) echo "1000:1000" ;;
  *Config.User*) echo "" ;;
  *Config.Env*) printf 'PATH=/img/bin:/usr/bin\nHOME=/root\n' ;;
  *) echo sha256:abc ;;
  esac ;;
"inspect --format")
  case "$*" in
  *dead*) echo "exited none" ;;
  *) echo "running healthy" ;;
  esac ;;
"volume inspect")
  [ -f '` + volsDir + `/'$3 ] || { echo "Error: no such volume: $3" >&2; exit 1; } ;;
"volume create")
  for arg in "$@"; do last="$arg"; done
  : > '` + volsDir + `/'$last ;;
"volume rm")
  shift 2
  for arg in "$@"; do
    case "$arg" in
    -*) ;;
    *) rm -f '` + volsDir + `/'$arg ;;
    esac
  done ;;
"create "*) echo cid123 ;;
"cp "*) : > "$3" ;;
esac
exit 0
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

// dockerCalls 读出假 docker 的调用记录（每行一次调用）。
func dockerCalls(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// newTestShipper 创建向 fs 上传 attempt 1（epoch 3）日志的 LogShipper（与 job 相同，经 AppendLog 上传）。
func newTestShipper(t *testing.T, fs *fakeServer) *runnerkit.LogShipper {
	t.Helper()
	r := newTestRunner(t, fs)
	fs.mu.Lock()
	if _, ok := fs.epochs[1]; !ok {
		fs.epochs[1] = testEpoch
	}
	fs.mu.Unlock()
	j := r.newJob(&runnerv1.JobSpec{Ref: &runnerv1.AttemptRef{AttemptId: 1, Epoch: testEpoch}})
	return runnerkit.NewLogShipper(j.appendLog)
}

// shortTempDir 是放 unix socket 的临时目录：t.TempDir() 带测试名和随机数，在 macOS 的 $TMPDIR 下可能超过 sun_path 的
// 上限（104 字节），所以建在 /tmp 下（取 EvalSymlinks，macOS 上是 /private/tmp），测试结束时删除。
func shortTempDir(t *testing.T) string {
	t.Helper()
	parent := "/tmp"
	if runtime.GOOS == "windows" {
		parent = ""
	}
	//nolint:usetesting // t.TempDir() 的路径太长，见上
	d, err := os.MkdirTemp(parent, "kr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	resolved, err := filepath.EvalSymlinks(d)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}
