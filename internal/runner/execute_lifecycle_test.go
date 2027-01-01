package runner

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
)

// heartbeatAtStep 返回一个心跳钩子：Runner 上报已经开始执行 step 后调用 f 一次。
func heartbeatAtStep(f func() (*runnerv1.HeartbeatResponse, error)) func(*runnerv1.HeartbeatRequest) (*runnerv1.HeartbeatResponse, error) {
	return func(req *runnerv1.HeartbeatRequest) (*runnerv1.HeartbeatResponse, error) {
		if req.CurrentStep < 0 {
			return nil, nil
		}
		return f()
	}
}

// 心跳响应中带取消指令时，结束正在执行的 step，结果为 cancelled；step 收到的是 SIGTERM。
func TestExecuteCancelByHeartbeat(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	// 租约 1 秒：心跳间隔为 250ms
	spec := hostJob(1, bash("wait", "trap 'echo got-sigterm; exit 1' TERM\necho started\nsleep 30 &\nwait"), bash("next", "echo not-run"))
	spec.LeaseTtlSeconds = 1
	fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
		return &runnerv1.HeartbeatResponse{CancelRequested: true}, nil
	})
	start := time.Now()
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_CANCELLED, "")
	for _, s := range []string{"收到取消指令", "结果：已取消"} {
		if !strings.Contains(log, s) {
			t.Errorf("日志中没有 %q：\n%s", s, log)
		}
	}
	if strings.Contains(log, "not-run") {
		t.Error("取消后不应继续执行之后的 step")
	}
	if el := time.Since(start); el > 15*time.Second {
		t.Errorf("取消后用了 %s 才结束", el)
	}
	if got.Ref.Epoch != testEpoch {
		t.Errorf("提交的 epoch = %d，期望 %d", got.Ref.Epoch, testEpoch)
	}
}

// 心跳返回 STALE_EPOCH：attempt 已不属于本 Runner，立即停止并且不提交结果。
func TestExecuteStaleEpoch(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("wait", "sleep 30"))
	spec.LeaseTtlSeconds = 1
	fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
		return nil, rpcerr.StaleEpoch()
	})
	start := time.Now()
	got, log := runJob(t, r, fs, spec)
	if got != nil {
		t.Fatalf("epoch 过期后不应提交结果，实际提交了 %s；日志：\n%s", got.Outcome, log)
	}
	if el := time.Since(start); el > 15*time.Second {
		t.Errorf("epoch 过期后用了 %s 才结束", el)
	}
}

// 连续连不上 Server 超过上限（PLAN #6.3）：Runner 自行停止 job，结果为 infra.disconnected。
// 普通 job 的上限是 runner_max_disconnected，有副作用的 job 是租约时长（#6.7）。
func TestExecuteDisconnected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		effects bool
		limit   time.Duration // Runner 的 runner_max_disconnected
	}{
		{"普通 job", false, time.Second},
		{"有副作用的 job 按租约时长", true, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs)
			r.maxDisconnected = tc.limit
			spec := hostJob(1, bash("wait", "sleep 30"), bash("next", "echo not-run"))
			spec.LeaseTtlSeconds, spec.Effects = 1, tc.effects
			var stepBeats int
			var beatMu sync.Mutex
			fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
				if tc.effects {
					beatMu.Lock()
					stepBeats++
					first := stepBeats == 1
					beatMu.Unlock()
					if first {
						return nil, nil
					}
				}
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("网络不通"))
			})
			start := time.Now()
			got, log := runJob(t, r, fs, spec)
			wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classDisconnected)
			if el := time.Since(start); el > 15*time.Second {
				t.Errorf("连不上 Server 后用了 %s 才停止", el)
			}
			if !strings.Contains(log, "连不上 Kiln Server（上限 1s），停止执行") || strings.Contains(log, "not-run") {
				t.Errorf("日志：\n%s", log)
			}
		})
	}
}

// Server 不响应（心跳一直等不到结果）时同样按上限停止，不会因为等待单次心跳（heartbeatTimeout）而超过上限。
func TestExecuteDisconnectedHang(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("wait", "sleep 30"))
	spec.LeaseTtlSeconds, spec.Effects = 1, true
	release := make(chan struct{})
	t.Cleanup(func() { close(release) }) // 先于 fake server 关闭执行，让挂起的请求返回
	var hangBeats int
	var hangMu sync.Mutex
	fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
		hangMu.Lock()
		hangBeats++
		first := hangBeats == 1
		hangMu.Unlock()
		if first {
			return nil, nil
		}
		<-release
		return nil, nil
	})
	start := time.Now()
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classDisconnected)
	if el := time.Since(start); el > heartbeatTimeout/2 {
		t.Errorf("Server 不响应时用了 %s 才停止（上限 1s）", el)
	}
}

// 短暂连不上 Server（没有超过上限）后恢复：job 照常执行完。
func TestExecuteDisconnectedRecovers(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	r.maxDisconnected = 2 * time.Second
	spec := hostJob(1, bash("wait", "sleep 3"))
	spec.LeaseTtlSeconds = 1 // 心跳间隔 250ms
	var mu sync.Mutex
	n := 0
	fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		// 每 4 次心跳（约 1 秒）中失败 3 次：断续连不上约 0.75 秒，每次都没有超过上限；总时长超过上限
		if n++; n%4 != 0 {
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("网络不通"))
		}
		return nil, nil
	})
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
}

// Runner 退出（parent ctx 结束）时中断 step，仍然提交 infra.runner_shutdown 的结果。
func TestExecuteRunnerShutdown(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("wait", "sleep 30"))
	spec.LeaseTtlSeconds = 1
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
		cancel()
		return nil, nil
	})
	fs.register(spec)
	r.newJob(spec).run(ctx)
	got, log := completedJob(fs, 1)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classRunnerShutdown)
}

// 提交结果遇到临时错误时重试；结果只提交一次，带领取时的 epoch。
func TestExecuteCompleteRetry(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	fs.completeErrs = []error{connect.NewError(connect.CodeUnavailable, errors.New("Server 重启中"))}
	got, log := runJob(t, r, fs, hostJob(1, bash("ok", "true")))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if n := len(fs.completeCalls()); n != 1 {
		t.Errorf("提交了 %d 次结果，期望 1 次", n)
	}
	if got.Ref.AttemptId != 1 || got.Ref.Epoch != testEpoch {
		t.Errorf("ref = %v", got.Ref)
	}
}

func TestExecuteEffectsConfirmsStepStart(t *testing.T) {
	t.Parallel()
	newEffectSpec := func(marker string) *runnerv1.JobSpec {
		spec := hostJob(1, bash("effect", `echo done > "$MARKER"`))
		spec.Effects = true
		spec.LeaseTtlSeconds = 60 // 周期心跳为 5s，远长于短 step 的执行时间
		spec.Env = map[string]string{"MARKER": marker}
		return spec
	}

	t.Run("step 0 启动前同步心跳确认落库", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		r := newTestRunner(t, fs)
		marker := filepath.Join(t.TempDir(), "side-effect.txt")
		spec := newEffectSpec(marker)

		var (
			mu            sync.Mutex
			confirmed     bool
			existedAtBeat bool
		)
		fs.heartbeatHook = func(req *runnerv1.HeartbeatRequest) (*runnerv1.HeartbeatResponse, error) {
			if req.CurrentStep == 0 {
				mu.Lock()
				if !confirmed {
					confirmed = true
					_, err := os.Stat(marker)
					existedAtBeat = err == nil
				}
				mu.Unlock()
			}
			return nil, nil
		}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
		mu.Lock()
		defer mu.Unlock()
		if !confirmed {
			t.Fatal("effects job 在 step 0 启动前应同步上报 CurrentStep=0")
		}
		if existedAtBeat {
			t.Fatal("同步确认心跳应在 step 0 执行副作用之前完成")
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("step 0 应已执行并写入标记文件：%v", err)
		}
	})

	t.Run("确认失败不执行副作用且不泄漏 started_step", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		r := newTestRunner(t, fs)
		marker := filepath.Join(t.TempDir(), "side-effect.txt")
		spec := newEffectSpec(marker)

		var (
			mu    sync.Mutex
			steps []int32
		)
		fs.heartbeatHook = func(req *runnerv1.HeartbeatRequest) (*runnerv1.HeartbeatResponse, error) {
			mu.Lock()
			steps = append(steps, req.CurrentStep)
			mu.Unlock()
			if req.CurrentStep >= 0 {
				return nil, connect.NewError(connect.CodeUnavailable, errors.New("网络中断"))
			}
			return nil, nil
		}
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classExec)
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("确认失败时绝不应执行 step 0 副作用（stat err=%v）", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(steps) < 2 || steps[len(steps)-1] != -1 {
			t.Fatalf("确认失败后收尾心跳不应上报 step>=0：steps=%v", steps)
		}
	})

	t.Run("确认时收到取消指令不执行副作用", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		r := newTestRunner(t, fs)
		marker := filepath.Join(t.TempDir(), "side-effect.txt")
		spec := newEffectSpec(marker)
		fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
			return &runnerv1.HeartbeatResponse{CancelRequested: true}, nil
		})
		got, log := runJob(t, r, fs, spec)
		wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_CANCELLED, "")
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("取消时不应执行 step 0 副作用（stat err=%v）", err)
		}
	})

	t.Run("确认时收到 STALE_EPOCH 不执行副作用且不提交结果", func(t *testing.T) {
		t.Parallel()
		fs := newFakeServer(t)
		r := newTestRunner(t, fs)
		marker := filepath.Join(t.TempDir(), "side-effect.txt")
		spec := newEffectSpec(marker)
		fs.heartbeatHook = heartbeatAtStep(func() (*runnerv1.HeartbeatResponse, error) {
			return nil, rpcerr.StaleEpoch()
		})
		got, log := runJob(t, r, fs, spec)
		if got != nil {
			t.Fatalf("STALE_EPOCH 后不应提交结果：%s\n%s", got.Outcome, log)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("STALE_EPOCH 时不应执行 step 0 副作用（stat err=%v）", err)
		}
	})
}

type lockedLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// 提交结果时 epoch 已过期（例如 sweeper 已经回收了 attempt）：不再重试且按 Warn 记录日志。
func TestExecuteCompleteStale(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	var logs lockedLogBuf
	r.log = slog.New(slog.NewTextHandler(&logs, nil))
	fs.completeErrs = []error{rpcerr.StaleEpoch(), rpcerr.StaleEpoch()}
	got, _ := runJob(t, r, fs, hostJob(1, bash("ok", "true")))
	if got != nil {
		t.Fatalf("不应提交成功：%v", got)
	}
	fs.mu.Lock()
	rest := len(fs.completeErrs)
	fs.mu.Unlock()
	if rest != 1 {
		t.Errorf("STALE_EPOCH 后又重试了（剩余注入的错误 %d 个，期望 1 个）", rest)
	}
	out := logs.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "提交结果被拒") {
		t.Errorf("STALE_EPOCH 应按 WARN 记录提交结果被拒，实际日志：%s", out)
	}
	if strings.Contains(out, "level=ERROR") {
		t.Errorf("STALE_EPOCH 不应记录 ERROR 级别日志，实际日志：%s", out)
	}
}

// secret 只替换进 env（不替换进 st.Run），日志中的原文、base64 都被脱敏（PLAN #16.3）。
func TestExecuteSecrets(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	const secret = "s3cr3t-value-123"
	fs.secrets = map[string]string{"TOKEN": secret}
	step := &runnerv1.Step{
		Name:  "use",
		Shell: "bash",
		Run:   `echo "env=$FROM_ENV"; echo 'inline=${{ secrets.TOKEN }}'; printf %s "$FROM_ENV" | base64; test "$FROM_ENV" = "` + secret + `"`,
		Env:   map[string]string{"FROM_ENV": "${{ secrets.TOKEN }}"},
	}
	got, log := runJob(t, r, fs, hostJob(1, step))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	for _, leak := range []string{secret, "czNjcjN0LXZhbHVlLTEyMw"} {
		if strings.Contains(log, leak) {
			t.Errorf("日志中出现了 secret（%s）：\n%s", leak, log)
		}
	}
	for _, s := range []string{"env=***", "inline=${{ secrets.TOKEN }}"} {
		if !strings.Contains(log, s) {
			t.Errorf("日志中没有 %q：\n%s", s, log)
		}
	}
}

// 提交给 Server 的结果说明（会显示在 Dashboard 和 Check Run 中）与日志一样脱敏：错误信息中可能带有命令输出。
func TestExecuteResultMessageMasked(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	const secret = "s3cr3t-in-error-456"
	fs.secrets = map[string]string{"TOKEN": secret}
	spec := hostJob(1, bash("never", "true"))
	// git 的错误信息中带有 clone 地址
	spec.Source = &runnerv1.Source{RepoId: 1, Repository: "o/r", CloneUrl: "file://" + filepath.Join(t.TempDir(), secret), Sha: strings.Repeat("a", 40)}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_INFRA_ERROR, classFetch)
	if strings.Contains(got.Message, secret) || !strings.Contains(got.Message, "***") {
		t.Errorf("结果说明没有脱敏：%s", got.Message)
	}
}

// 日志按 offset 分段上传：超过单次上限的输出分多次追加，Server 上的内容完整、连续。
func TestExecuteLogChunks(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	const lines = 250000 // 每行 11 字节，约 2.6MB，超过 maxAppendChunk
	got, log := runJob(t, r, fs, hostJob(1, bash("big", "awk 'BEGIN { for (i = 0; i < "+strconv.Itoa(lines)+"; i++) print \"abcdefghij\" }'")))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if n := strings.Count(log, "abcdefghij\n"); n != lines {
		t.Errorf("日志中有 %d 行输出，期望 %d 行", n, lines)
	}
	fs.mu.Lock()
	calls := fs.appendCalls
	fs.mu.Unlock()
	if calls < 3 {
		t.Errorf("AppendLog 调用了 %d 次，期望分段上传（至少 3 次）", calls)
	}
	// 头部和结果行都在
	if !strings.HasPrefix(log, "\x1b[36m[kiln]\x1b[0m ci · test · run #1 · job #101 · attempt #1 · Runner test-runner\n") {
		t.Errorf("日志开头：%q", log[:min(len(log), 200)])
	}
	if !strings.Contains(log, "结果：成功") {
		t.Error("日志中没有结果行")
	}
}

// step 结束后，发送剩余日志和提交结果很慢时心跳仍要续约，否则 Server 可能在结果提交前判定租约过期、
// 把已经成功的 job 当作丢失重新调度。收尾期间收到的取消指令不再改变结果。
func TestHeartbeatDuringFinish(t *testing.T) {
	t.Parallel()
	const block = 1500 * time.Millisecond // 超过 1 秒的租约
	cases := []struct {
		name    string
		slowLog bool
		cancel  bool
		outcome runnerv1.Outcome
	}{
		{name: "发送剩余日志慢", slowLog: true, outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED},
		{name: "提交结果慢", outcome: runnerv1.Outcome_OUTCOME_SUCCEEDED},
		{name: "取消后发送剩余日志慢", slowLog: true, cancel: true, outcome: runnerv1.Outcome_OUTCOME_CANCELLED},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fs := newFakeServer(t)
			r := newTestRunner(t, fs)
			script := "echo done"
			if tc.cancel {
				script = "sleep 30"
			}
			spec := hostJob(1, bash("build", script))
			spec.LeaseTtlSeconds = 1 // 心跳间隔 250ms

			var mu sync.Mutex
			var beats []time.Time
			var blockedFrom, blockedTo time.Time
			fs.heartbeatHook = func(req *runnerv1.HeartbeatRequest) (*runnerv1.HeartbeatResponse, error) {
				mu.Lock()
				defer mu.Unlock()
				beats = append(beats, time.Now())
				return &runnerv1.HeartbeatResponse{CancelRequested: tc.cancel && req.CurrentStep >= 0}, nil
			}
			slow := func() {
				mu.Lock()
				if !blockedFrom.IsZero() {
					mu.Unlock()
					return
				}
				blockedFrom = time.Now()
				mu.Unlock()
				time.Sleep(block)
				mu.Lock()
				blockedTo = time.Now()
				mu.Unlock()
			}
			if tc.slowLog {
				fs.appendHook = func(req *runnerv1.AppendLogRequest) {
					if strings.Contains(string(req.Data), "结果：") {
						slow()
					}
				}
			} else {
				fs.completeHook = func(*runnerv1.CompleteRequest) { slow() }
			}
			got, log := runJob(t, r, fs, spec)
			wantOutcome(t, got, log, tc.outcome, "")
			mu.Lock()
			defer mu.Unlock()
			if blockedFrom.IsZero() {
				t.Fatal("收尾时没有经过慢请求")
			}
			n := 0
			for _, b := range beats {
				if b.After(blockedFrom) && b.Before(blockedTo) {
					n++
				}
			}
			if n < 3 {
				t.Fatalf("收尾的 %s 内只收到 %d 次心跳，租约 1 秒会过期", block, n)
			}
			if strings.Count(log, "收到取消指令") > 1 {
				t.Errorf("取消指令只应记录一次：\n%s", log)
			}
		})
	}
}
