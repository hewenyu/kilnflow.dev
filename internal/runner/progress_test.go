package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/toolchain"
)

func TestTimeoutResultKeepsScene(t *testing.T) {
	t.Parallel()
	scene := formatTimeoutScene(&runnerv1.Progress{
		Phase:          runnerv1.Phase_PHASE_PREPARE,
		Detail:         "准备 runtime node 24.24.0（linux/amd64）：下载发行包，已下载 3.5 MiB，总大小未知",
		PhaseElapsedMs: 263000,
	})
	got := timeoutResult(5*time.Minute, scene, &jobResult{msg: "runtime node@24.24.0：context deadline exceeded"})
	if got.outcome != runnerv1.Outcome_OUTCOME_TIMED_OUT || got.class != classTimeout {
		t.Fatalf("结果 = %+v", got)
	}
	if !strings.Contains(got.msg, "超过 5m0s") || !strings.Contains(got.msg, "下载发行包") || !strings.Contains(got.msg, "总大小未知") {
		t.Errorf("超时消息 = %q", got.msg)
	}
	if strings.Contains(got.msg, "context deadline exceeded") {
		t.Errorf("超时消息保留了取消错误：%q", got.msg)
	}
}

func TestTimeoutResultKeepsPrimaryErrorOnFallbackTimeout(t *testing.T) {
	t.Parallel()
	wrapped := fmt.Errorf("runtime node@24.24.0（linux/amd64）：%w", &toolchain.FallbackError{
		Notice: &toolchain.FallbackNotice{
			FromSource: "https://mirror.example/node",
			Stage:      toolchain.StageDownload,
			Reason:     "HTTP 502 Bad Gateway",
		},
		Err: context.DeadlineExceeded,
	})
	got := timeoutResult(5*time.Minute, "准备 runtime node", resultFromErr(wrapped))
	if !strings.Contains(got.msg, "源 https://mirror.example/node 下载发行包失败（HTTP 502 Bad Gateway）") {
		t.Fatalf("超时消息丢失了主源失败原因：%q", got.msg)
	}
	if strings.Contains(got.msg, "context deadline exceeded") {
		t.Fatalf("超时消息保留了取消错误：%q", got.msg)
	}
}

// fakeClock 是可以手动拨动的时钟。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestProgress() (*progress, *fakeClock) {
	c := &fakeClock{t: time.Unix(1_000_000, 0)}
	p := &progress{now: c.now}
	p.set(runnerv1.Phase_PHASE_PREPARE, "")
	return p, c
}

const mib = 1 << 20

// 上传进度：Server 已有的对象不计入；已发送和已确认分开计数；重试从 0 重新计数，不重复累计；
// 全部发送后还没确认时说明在等 Server 确认。
func TestProgressUpload(t *testing.T) {
	t.Parallel()
	p, clock := newTestProgress()
	clock.add(3 * time.Second)
	p.set(runnerv1.Phase_PHASE_UPLOAD, "上传产物到 Kiln Server")
	// 3 个对象共 101 MiB，其中 1 MiB 的那个 Server 已有
	p.planUpload(3, 101*mib, 1, 1*mib)
	p.startObject("dmg/Kiln.dmg", 80*mib)
	clock.add(10 * time.Second)
	p.sent(40 * mib)

	s := p.snapshot()
	if s.Phase != runnerv1.Phase_PHASE_UPLOAD || s.FilesTotal != 2 || s.FilesSkipped != 1 || s.BytesTotal != 100*mib ||
		s.BytesSent != 40*mib || s.BytesDone != 0 || s.PhaseElapsedMs != 10_000 || s.IdleMs != 0 {
		t.Fatalf("snapshot = %+v", s)
	}
	line := p.uploadLine()
	for _, want := range []string{"已确认 0/2 个文件", "40.0 MiB / 100.0 MiB（40%）", "平均 4.0 MiB/s", "当前 dmg/Kiln.dmg"} {
		if !strings.Contains(line, want) {
			t.Errorf("进度日志 %q 中没有 %q", line, want)
		}
	}

	// 失败后重试：已发送从 0 开始，不累计失败那次发送的字节
	p.failed("HTTP 502")
	p.startObject("dmg/Kiln.dmg", 80*mib)
	p.sent(10 * mib)
	if s := p.snapshot(); s.BytesSent != 10*mib || s.Retries != 1 || s.LastError != "HTTP 502" {
		t.Fatalf("重试后 snapshot = %+v", s)
	}
	if line := p.uploadLine(); !strings.Contains(line, "10.0 MiB / 100.0 MiB（10%）") || !strings.Contains(line, "第 1 次重试，上次失败：HTTP 502") {
		t.Errorf("重试后进度日志 = %q", line)
	}
}

// 全部发送、还没确认时不算完成，说明在等确认；长时间没有进展时提示（不判定失败）；离开上传阶段时清空计数。
func TestProgressUploadWaits(t *testing.T) {
	t.Parallel()
	p, clock := newTestProgress()
	clock.add(3 * time.Second)
	p.set(runnerv1.Phase_PHASE_UPLOAD, "上传产物到 Kiln Server")
	p.planUpload(3, 101*mib, 1, 1*mib)
	p.startObject("dmg/Kiln.dmg", 80*mib)
	clock.add(10 * time.Second)
	p.sent(80 * mib)
	clock.add(40 * time.Second)
	if s := p.snapshot(); s.FilesDone != 0 || s.BytesDone != 0 {
		t.Fatalf("没有确认就计入了完成：%+v", s)
	}
	line := p.uploadLine()
	if !strings.Contains(line, "已全部发送，等待 Server 确认校验（40s）") {
		t.Errorf("等待确认时进度日志 = %q", line)
	}
	if strings.Contains(line, "没有新的进展") {
		t.Errorf("等待确认时不应提示没有进展：%q", line)
	}

	p.confirmed()
	if s := p.snapshot(); s.FilesDone != 1 || s.BytesDone != 80*mib || s.BytesSent != 0 || s.Retries != 0 || s.LastError != "" {
		t.Fatalf("确认后 snapshot = %+v", s)
	}

	// 第二个对象长时间没有进展：提示，但不判定失败
	p.startObject("dmg/SHA256SUMS", 20*mib)
	p.sent(mib)
	clock.add(45 * time.Second)
	if line := p.uploadLine(); !strings.Contains(line, "已 45s 没有新的进展（仍在等待，未判定失败）") || !strings.Contains(line, "（81%）") {
		t.Errorf("没有进展时进度日志 = %q", line)
	}
	if s := p.snapshot(); s.IdleMs != 45_000 {
		t.Errorf("idle_ms = %d", s.IdleMs)
	}
	p.sent(19 * mib)
	p.confirmed()
	if done := p.uploadDone(); !strings.Contains(done, "产物上传完成：2 个文件，100.0 MiB，用时 1m35s") {
		t.Errorf("完成日志 = %q", done)
	}

	// 离开上传阶段时清空计数
	p.set(runnerv1.Phase_PHASE_CLEANUP, "清理")
	if s := p.snapshot(); s.FilesTotal != 0 || s.BytesTotal != 0 || s.PhaseElapsedMs != 0 {
		t.Errorf("切换阶段后 snapshot = %+v", s)
	}
}

// percent 向下取整，不超过 100；总数为 0 时为 0。
func TestPercent(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ n, total, want int64 }{{0, 0, 0}, {5, 0, 0}, {999, 1000, 99}, {1000, 1000, 100}, {2000, 1000, 100}} {
		if got := percent(c.n, c.total); got != c.want {
			t.Errorf("percent(%d, %d) = %d，期望 %d", c.n, c.total, got, c.want)
		}
	}
}

// 执行时：心跳上报阶段；构建结束后立即说明在收集和上传产物；上传失败会重试并写明原因（不带预签名地址）；
// 提交结果前补发一次"正在提交结果"的心跳。
func TestExecuteUploadProgress(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	content := strings.Repeat("x", 4096)
	big := cas.Digest([]byte(content))
	var mu sync.Mutex
	failures := 0
	fs.putHook = func(d string) int {
		mu.Lock()
		defer mu.Unlock()
		if d == big && failures == 0 {
			failures++
			return http.StatusBadGateway
		}
		return 0
	}
	spec := hostJob(1, bash("build", "mkdir -p dist && printf '"+content+"' > dist/app.bin"))
	spec.Outputs = []*runnerv1.OutputSpec{{Name: "dist", Path: "dist/"}}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	for _, want := range []string{
		"构建完成，正在收集产物（1 个输出），之后上传到 Kiln Server",
		"输出 dist：1 个文件，4.0 KiB",
		"上传产物到 Kiln Server：1 个文件，4.0 KiB",
		"上传 dist/app.bin 失败（第 1/4 次）：上传失败：HTTP 502 injected failure",
		"产物上传完成：1 个文件，4.0 KiB",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("日志中没有 %q：\n%s", want, logTail(log))
		}
	}
	if strings.Contains(log, "sig=") {
		t.Errorf("日志中出现了预签名地址：\n%s", logTail(log))
	}
	hbs := fs.heartbeatCalls()
	if len(hbs) == 0 {
		t.Fatal("没有心跳")
	}
	last := hbs[len(hbs)-1].GetProgress()
	if last.GetPhase() != runnerv1.Phase_PHASE_COMPLETE {
		t.Errorf("提交结果前最后一次心跳的阶段 = %s，期望 PHASE_COMPLETE", last.GetPhase())
	}
}

// Server 已有全部产物时不上传，日志说明跳过的原因，不出现上传进度。
func TestExecuteUploadAllCached(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	fs.putBlob([]byte("a"))
	spec := hostJob(1, bash("build", "mkdir -p dist && printf a > dist/a.txt"))
	spec.Outputs = []*runnerv1.OutputSpec{{Name: "dist", Path: "dist/"}}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	if !strings.Contains(log, "Server 已有全部 1 个文件（1 B），无需上传") {
		t.Errorf("日志中没有跳过上传的说明：\n%s", logTail(log))
	}
	if strings.Contains(log, "产物上传完成") || strings.Contains(log, "上传中：") {
		t.Errorf("没有上传时不应有上传进度：\n%s", logTail(log))
	}
}

// 没有声明输出的 job 不说"收集产物"。
func TestExecuteNoOutputs(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	got, log := runJob(t, r, fs, hostJob(1, bash("build", "true")))
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")
	// 没有输出时不应说明上传产物
	if strings.Contains(log, "收集产物") || strings.Contains(log, "上传产物") {
		t.Errorf("没有输出时不应说明上传产物：\n%s", logTail(log))
	}
}

// TestProgressUploadResumeOffset：分片上传中途中断后按 Server 已确认的断点偏移对齐，不重复累计，也不会清零已落盘字节。
func TestProgressUploadResumeOffset(t *testing.T) {
	t.Parallel()
	p, clock := newTestProgress()
	p.set(runnerv1.Phase_PHASE_UPLOAD, "上传产物到 Kiln Server")
	p.planUpload(1, 200*mib, 0, 0)
	p.startObject("dmg/sunshine-macos-arm64.dmg", 200*mib)

	// 前两片各 32 MiB 成功，第三片本地写出 20 MiB 后连接重置
	p.sent(32 * mib)
	p.setSent(32 * mib)
	p.sent(32 * mib)
	p.setSent(64 * mib)
	p.sent(20 * mib)
	if s := p.snapshot(); s.BytesSent != 84*mib {
		t.Fatalf("写出期间 BytesSent = %d，期望 %d", s.BytesSent, 84*mib)
	}

	// 失败时先回退到上一确认偏移 64 MiB，HEAD 查询发现 Server 实际已落盘 72 MiB 后对齐到 72 MiB
	p.setSent(64 * mib)
	p.failed("PATCH 请求失败：unexpected EOF")
	p.setSent(72 * mib)
	clock.add(10 * time.Second)
	if s := p.snapshot(); s.BytesSent != 72*mib || s.Retries != 1 {
		t.Fatalf("断点对齐后 snapshot = %+v", s)
	}
	if line := p.uploadLine(); !strings.Contains(line, "72.0 MiB / 200.0 MiB（36%）") {
		t.Fatalf("断点续传进度日志 = %q", line)
	}

	// 假设最后一片已全部写进本地套接字（200 MiB，触发 sentAll），但响应丢失后回退到 192 MiB：sentAll 应被清除
	p.sent(128 * mib)
	if line := p.uploadLine(); !strings.Contains(line, "等待 Server 确认校验") {
		t.Fatalf("全部发送完时应显示等待确认：%q", line)
	}
	p.setSent(192 * mib)
	if line := p.uploadLine(); strings.Contains(line, "等待 Server 确认校验") {
		t.Fatalf("回退到未完成偏移后不应继续显示已全部发送：%q", line)
	}

	p.sent(8 * mib)
	p.confirmed()
	if s := p.snapshot(); s.FilesDone != 1 || s.BytesDone != 200*mib || s.BytesSent != 0 {
		t.Fatalf("完成后 snapshot = %+v", s)
	}
}

// TestExecuteChunkedUploadResumeAndGatewayLimit：模拟网关请求体上限（超限返回 Cloudflare 413）与传输中断，
// job 执行后通过多分片与断点续传完成大产物上传并校验成功，心跳进度快照在续传时精确对齐已落盘偏移量，日志不泄露预签名参数。
func TestExecuteChunkedUploadResumeAndGatewayLimit(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	fs.casChunkSize = 32 << 10 // 32 KiB 分片
	fs.casMaxBody = 100 << 10  // 模拟网关单请求 100 KiB 上限（200 KiB 整文件会触发 413）

	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("build", "mkdir -p dmg && head -c 204800 /dev/urandom > dmg/sunshine-macos-arm64.dmg"))
	spec.Outputs = []*runnerv1.OutputSpec{{Name: "dmg", Path: "dmg/sunshine-macos-arm64.dmg"}}
	fs.register(spec)
	j := r.newJob(spec)

	var mu sync.Mutex
	injected502 := false
	droppedConn := false
	expiredManifestOnce := false
	checkedResumeProgress := false
	var resumedBytesSent int64

	// manifest 走 labels==nil 的整包 PUT 路径：首次 PUT 触发签名过期返回 403，覆盖无进度标签分支通过 PrepareUpload 真实续签
	fs.putHook = func(string) int {
		mu.Lock()
		if !expiredManifestOnce {
			expiredManifestOnce = true
			mu.Unlock()
			fs.mu.Lock()
			fs.casSigGen++
			fs.mu.Unlock()
			return http.StatusForbidden
		}
		mu.Unlock()
		return 0
	}

	fs.patchHook = func(w http.ResponseWriter, r *http.Request, d, uploadID string, off int64) bool {
		mu.Lock()
		// 第一次到达 offset=32KiB：先读完客户端发出的整片 32KiB（客户端计数到达 64KiB），服务端只落盘前 12KiB（44KiB）即断开连接
		if off == 32<<10 && !droppedConn {
			droppedConn = true
			mu.Unlock()
			fullChunk, err := io.ReadAll(r.Body)
			if err == nil && len(fullChunk) >= 12<<10 {
				_, _, _ = fs.casUploads.AppendUpload(r.Context(), d, uploadID, off, 12<<10, bytes.NewReader(fullChunk[:12<<10]))
				fs.mu.Lock()
				fs.patchBytes += 12 << 10
				fs.casSigGen++
				fs.mu.Unlock()
			}
			if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				_ = conn.Close()
			}
			return true
		}
		// 客户端经 HEAD 获知 44KiB 并从 44KiB 续传下一整片 32KiB：读完请求体后、写回响应前，客户端已发送进度必须精确为 44KiB+32KiB=76KiB
		if off == 44<<10 && !checkedResumeProgress {
			checkedResumeProgress = true
			mu.Unlock()
			chunk, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return true
			}
			resumedBytesSent = j.prog.snapshot().GetBytesSent()
			r.Body = io.NopCloser(bytes.NewReader(chunk))
			if newOff, complete, ok := fs.commitCASAppend(w, r, d, uploadID, off); ok {
				fs.writeCASAppendResponse(w, newOff, complete)
			}
			return true
		}
		// 后续分片再注入一次网关 502
		if off > 44<<10 && !injected502 {
			injected502 = true
			mu.Unlock()
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
			return true
		}
		mu.Unlock()
		return false
	}

	j.run(t.Context())
	got, log := completedJob(fs, spec.Ref.AttemptId)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")

	if !checkedResumeProgress || resumedBytesSent != 76<<10 {
		t.Fatalf("断点续传期间进度快照 BytesSent = %d（checked=%v），期望精确对齐到 %d（44KiB 已落盘 + 32KiB 续传分片）", resumedBytesSent, checkedResumeProgress, 76<<10)
	}
	if !expiredManifestOnce {
		t.Fatal("未触发 manifest 的 403 续签分支")
	}

	outs := readResult(t, fs, got.ResultManifestDigest)
	files := outs["dmg"].Files
	if len(files) != 1 || files[0].Size != 204800 {
		t.Fatalf("产物清单 = %+v，期望 1 个 204800 字节文件", files)
	}
	blobData, ok := fs.blob(files[0].Digest)
	if !ok || len(blobData) != 204800 || cas.Digest(blobData) != files[0].Digest {
		t.Fatalf("Server CAS 产物大小 = %d, ok=%v", len(blobData), ok)
	}

	// 验证断点续传只补传了尚未落盘的字节：服务端累计写入分片字节数恰好等于文件大小 204800（第 1 片 32KiB + 断连前已落盘 12KiB 均未重传）
	fs.mu.Lock()
	totalWritten := fs.patchBytes
	fs.mu.Unlock()
	if totalWritten != 204800 {
		t.Fatalf("服务端分片累计落盘字节 = %d，期望恰好 204800（不重传已落盘部分）", totalWritten)
	}
	if strings.Contains(log, "sig=") || strings.Contains(log, "upload=") {
		t.Fatalf("日志中泄露了签名或会话参数：\n%s", logTail(log))
	}
	if !strings.Contains(log, "产物上传完成：1 个文件，200.0 KiB") {
		t.Fatalf("缺少上传完成日志：\n%s", logTail(log))
	}
}

// TestExecuteUploadLegacyZeroChunkSize：旧版 Server 的 PrepareUploadResponse 未返回 chunk_size（解码为 0）时，
// Runner 通过整包 PUT 回退完成产物与清单上传，不发起任何分片 POST / HEAD / PATCH 请求。
func TestExecuteUploadLegacyZeroChunkSize(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	fs.casChunkSize = 0
	r := newTestRunner(t, fs)

	spec := hostJob(1, bash("build", "mkdir -p dist && head -c 131072 /dev/urandom > dist/legacy.bin"))
	spec.Outputs = []*runnerv1.OutputSpec{{Name: "dist", Path: "dist/legacy.bin"}}
	got, log := runJob(t, r, fs, spec)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")

	wantMethods := []string{http.MethodPut, http.MethodPut, http.MethodPut}
	if methods := fs.casRequestMethods(); !slices.Equal(methods, wantMethods) {
		t.Fatalf("旧版 Server（chunk_size=0）CAS 请求方法序列 = %v，期望仅整包 %v", methods, wantMethods)
	}
	fs.mu.Lock()
	putCalls, patchCalls := fs.putCalls, fs.patchCalls
	fs.mu.Unlock()
	if putCalls != 3 || patchCalls != 0 {
		t.Fatalf("putCalls=%d, patchCalls=%d，期望 putCalls=3 且 patchCalls=0", putCalls, patchCalls)
	}

	outs := readResult(t, fs, got.ResultManifestDigest)
	files := outs["dist"].Files
	if len(files) != 1 || files[0].Size != 131072 {
		t.Fatalf("产物清单 = %+v，期望 1 个 131072 字节文件", files)
	}
	blobData, ok := fs.blob(files[0].Digest)
	if !ok || len(blobData) != 131072 || cas.Digest(blobData) != files[0].Digest {
		t.Fatalf("Server CAS 产物校验失败：ok=%v, len=%d", ok, len(blobData))
	}
	if !strings.Contains(log, "产物上传完成：1 个文件，128.0 KiB") {
		t.Fatalf("缺少上传完成日志：\n%s", logTail(log))
	}
}

// TestExecuteChunkedUploadScrubsEchoedGatewayURIInRetryLogs：
// 网关在 PATCH / POST / HEAD 失败错误页中回显原请求 URI（含 sig 与 upload 参数）且随后重试成功时，
// job 重试日志、心跳进度 LastError 及最终结果均必须彻底剥离预签名与会话标识。
func TestExecuteChunkedUploadScrubsEchoedGatewayURIInRetryLogs(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	fs.casChunkSize = 32 << 10
	r := newTestRunner(t, fs)

	spec := hostJob(1, bash("build", "mkdir -p dist && head -c 65536 /dev/urandom > dist/echo.bin"))
	spec.Outputs = []*runnerv1.OutputSpec{{Name: "dist", Path: "dist/echo.bin"}}
	fs.register(spec)
	j := r.newJob(spec)

	var mu sync.Mutex
	failedOnce := false
	capturedBeat := false
	var beatErr error
	var leakedSig, leakedUpload string
	fs.patchHook = func(w http.ResponseWriter, req *http.Request, d, uploadID string, _ int64) bool {
		mu.Lock()
		if !failedOnce {
			failedOnce = true
			leakedSig = req.URL.Query().Get("sig")
			leakedUpload = uploadID
			mu.Unlock()
			_, _ = io.Copy(io.Discard, req.Body)
			http.Error(w, "502 Bad Gateway for "+req.URL.RequestURI()+" ("+d+")", http.StatusBadGateway)
			return true
		}
		if !capturedBeat {
			capturedBeat = true
			mu.Unlock()
			// 重试分片尚未确认前主动触发一次真实心跳上报，确保采集到携带首次失败 LastError 的 PHASE_UPLOAD 心跳样本
			_, beatErr = j.beat(req.Context())
			return false
		}
		mu.Unlock()
		return false
	}

	j.run(t.Context())
	got, log := completedJob(fs, spec.Ref.AttemptId)
	wantOutcome(t, got, log, runnerv1.Outcome_OUTCOME_SUCCEEDED, "")

	if !failedOnce || !capturedBeat || beatErr != nil || leakedSig == "" || leakedUpload == "" {
		t.Fatalf("未完成首次 502 与重试期心跳采集：failedOnce=%v, capturedBeat=%v, beatErr=%v, sig=%q, upload=%q",
			failedOnce, capturedBeat, beatErr, leakedSig, leakedUpload)
	}
	if !strings.Contains(log, "HTTP 502") {
		t.Fatalf("重试日志应保留 HTTP 502 诊断状态码：\n%s", logTail(log))
	}

	var uploadLastErrors []string
	for _, hb := range fs.heartbeatCalls() {
		p := hb.GetProgress()
		if p.GetPhase() == runnerv1.Phase_PHASE_UPLOAD && p.GetLastError() != "" {
			uploadLastErrors = append(uploadLastErrors, p.GetLastError())
		}
	}
	if len(uploadLastErrors) == 0 || !strings.Contains(uploadLastErrors[0], "HTTP 502") {
		t.Fatalf("未采集到携带 HTTP 502 的上传阶段非空 LastError 心跳样本：%v", uploadLastErrors)
	}

	for _, forbidden := range []string{"sig=", "upload=", leakedSig, leakedUpload} {
		if strings.Contains(log, forbidden) {
			t.Fatalf("job 重试日志泄露了网关回显的预签名或会话参数 %q：\n%s", forbidden, logTail(log))
		}
		for _, lastErr := range uploadLastErrors {
			if strings.Contains(lastErr, forbidden) {
				t.Fatalf("上传阶段心跳 LastError 泄露了敏感参数 %q：%q", forbidden, lastErr)
			}
		}
	}
}

// TestJobPutObjectRefreshAlreadyUploaded：上传遇到 403 触发 job.refreshUploadURL 时，若 Server 侧对象已在 CAS 中（PrepareUpload 返回空 uploads），
// putObject 直接确认完成且不再发起额外 HTTP 上传；Runner 被吊销时续签立即返回错误。
func TestJobPutObjectRefreshAlreadyUploaded(t *testing.T) {
	t.Parallel()
	fs := newFakeServer(t)
	r := newTestRunner(t, fs)
	spec := hostJob(1, bash("noop", "true"))
	fs.register(spec)
	j := r.newJob(spec)

	data, digest, file := writeTestArtifact(t, 64<<10)
	expiredTarget := &runnerv1.UploadTarget{
		Digest: digest,
		Url:    "/cas/" + digest + "?sig=expired",
	}
	// 预先将对象放入 Server CAS：首次请求因签名过期返回 403，随后 job.refreshUploadURL 经 PrepareUpload 获知对象已存在并直接完成
	fs.putBlob(data)
	j.prog.set(runnerv1.Phase_PHASE_UPLOAD, "上传产物")
	j.prog.planUpload(1, int64(len(data)), 0, 0)
	if err := j.putObject(t.Context(), expiredTarget, 16<<10, file, int64(len(data)), map[string]string{digest: "dist/bin"}); err != nil {
		t.Fatalf("续签发现 Server 已有对象时应直接完成：%v", err)
	}
	if s := j.prog.snapshot(); s.GetFilesDone() != 1 || s.GetBytesDone() != int64(len(data)) {
		t.Fatalf("直接确认完成后进度快照 = %+v", s)
	}

	// Runner 被吊销时，续签调用 PrepareUpload 应返回错误而非吞掉失败
	missingData, missingDigest, missingFile := writeTestArtifact(t, 128)
	fs.mu.Lock()
	fs.revoked = true
	fs.mu.Unlock()
	err := j.putObject(t.Context(), &runnerv1.UploadTarget{
		Digest: missingDigest,
		Url:    "/cas/" + missingDigest + "?sig=expired",
	}, 16<<10, missingFile, int64(len(missingData)), nil)
	if err == nil {
		t.Fatal("Runner 已吊销时续签上传应返回错误")
	}
}
