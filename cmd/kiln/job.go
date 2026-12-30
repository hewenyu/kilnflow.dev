package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/bytesize"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
)

const jobUsage = `用法：kiln job <ID | 子命令> [参数] [--json]

  job ID                                    查看 job 详情、尝试历史、排队位置、产物与发布结果
  job outputs ID                            查看 job 的产物清单与文件列表
  job release ID                            查看发布 job 的发布进度与各目标结果
  job download JOB_ID --output O --path P [-o FILE]
                                            获取短期 CAS 预签名地址并下载产物文件（不写 -o 时输出到标准输出）
`

func (a *app) jobCmd(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	switch sub {
	case "":
		if a.jsonOutput {
			return &cliError{
				Code:       "usage_error",
				Message:    "缺少 job ID 或子命令",
				Candidates: []string{"outputs", "release", "download"},
				NextSteps:  []string{"运行 kiln job --help 查看用法"},
				ExitCode:   exitUsage,
			}
		}
		fmt.Fprint(a.stderr, jobUsage)
		return &usageError{}
	case "-h", "--help", "help":
		fmt.Fprint(a.stdout, jobUsage)
		return nil
	case "outputs":
		return a.jobOutputs(ctx, rest)
	case "release":
		return a.jobRelease(ctx, rest)
	case "download":
		return a.jobDownload(ctx, rest)
	default:
		return a.jobDetail(ctx, args)
	}
}

func toJobJSON(j *apiv1.Job) map[string]any {
	if j == nil {
		return nil
	}
	m := map[string]any{
		"id":                 j.Id,
		"job_key":            j.JobKey,
		"display_name":       j.DisplayName,
		"state":              j.State,
		"kind":               j.Kind,
		"platform":           j.Platform,
		"executor":           j.Executor,
		"cached_from_job_id": j.CachedFromJobId,
		"reused_from_job_id": j.ReusedFromJobId,
		"current_attempt_id": j.CurrentAttemptId,
		"runner":             j.Runner,
		"attempts":           j.Attempts,
		"reason":             j.Reason,
		"wait_reason":        j.WaitReason,
		"action_key":         j.ActionKey,
		"started_at":         j.StartedAt,
		"finished_at":        j.FinishedAt,
		"rerun":              j.Rerun,
		"needs":              nonNilSlice(j.Needs),
		"waiting_on":         nonNilSlice(j.WaitingOn),
		"effects":            j.Effects,
		"keep_on_failure":    j.KeepOnFailure,
		"environment":        j.Environment,
	}
	if j.Progress != nil {
		m["progress"] = map[string]any{
			"phase":            j.Progress.Phase,
			"detail":           j.Progress.Detail,
			"step":             j.Progress.Step,
			"phase_started_at": j.Progress.PhaseStartedAt,
			"moved_at":         j.Progress.MovedAt,
			"reported_at":      j.Progress.ReportedAt,
			"files_total":      j.Progress.FilesTotal,
			"files_done":       j.Progress.FilesDone,
			"files_skipped":    j.Progress.FilesSkipped,
			"bytes_total":      j.Progress.BytesTotal,
			"bytes_done":       j.Progress.BytesDone,
			"bytes_sent":       j.Progress.BytesSent,
			"retries":          j.Progress.Retries,
			"last_error":       j.Progress.LastError,
		}
	}
	return m
}

func toRunJSON(r *apiv1.Run) map[string]any {
	if r == nil {
		return nil
	}
	return map[string]any{
		"id":            r.Id,
		"repo":          r.Repo,
		"workflow":      r.Workflow,
		"workflow_name": r.WorkflowName,
		"event":         r.Event,
		"ref":           r.Ref,
		"sha":           r.Sha,
		"state":         r.State,
		"rerun":         r.Rerun,
		"created_at":    r.CreatedAt,
		"finished_at":   r.FinishedAt,
		"source":        r.Source,
		"error":         r.Error,
		"sender_login":  r.SenderLogin,
		"sender_is_bot": r.SenderIsBot,
		"pr_number":     r.PrNumber,
		"purged_at":     r.PurgedAt,
	}
}

func toJobOutputsJSON(o *apiv1.JobOutputs) map[string]any {
	if o == nil {
		return nil
	}
	outputs := make([]map[string]any, 0, len(o.Outputs))
	for _, item := range o.Outputs {
		files := make([]map[string]any, 0, len(item.Files))
		for _, f := range item.Files {
			files = append(files, map[string]any{
				"path":       f.Path,
				"digest":     f.Digest,
				"size_bytes": f.SizeBytes,
				"mode":       f.Mode,
				"symlink":    f.Symlink,
				"missing":    f.Missing,
			})
		}
		outputs = append(outputs, map[string]any{
			"name":       item.Name,
			"digest":     item.Digest,
			"missing":    item.Missing,
			"file_count": item.FileCount,
			"size_bytes": item.SizeBytes,
			"files":      files,
		})
	}
	return map[string]any{
		"manifest": o.Manifest,
		"missing":  o.Missing,
		"outputs":  outputs,
	}
}

func toReleaseJSON(r *apiv1.ReleaseInfo) map[string]any {
	if r == nil {
		return nil
	}
	targets := make([]map[string]any, 0, len(r.Targets))
	for _, t := range r.Targets {
		var detail any
		if t.DetailJson != "" {
			_ = json.Unmarshal([]byte(t.DetailJson), &detail)
		}
		targets = append(targets, map[string]any{
			"kind":        t.Kind,
			"name":        t.Name,
			"target":      t.Target,
			"state":       t.State,
			"detail_json": t.DetailJson,
			"detail":      detail,
			"error":       t.Error,
			"url":         t.Url,
		})
	}
	var progress any
	if r.ProgressJson != "" {
		_ = json.Unmarshal([]byte(r.ProgressJson), &progress)
	}
	return map[string]any{
		"target_repo":   r.TargetRepo,
		"tag":           r.Tag,
		"state":         r.State,
		"stage":         r.Stage,
		"progress_json": r.ProgressJson,
		"progress":      progress,
		"error":         r.Error,
		"targets":       targets,
	}
}

func (a *app) fetchJob(ctx context.Context, args []string, use string) (*apiv1.GetJobResponse, error) {
	fs := newFlags(use)
	pos, err := a.parse(fs, args)
	if err != nil {
		return nil, err
	}
	if err := exactArgs(pos, 1, use); err != nil {
		return nil, err
	}
	jobID, err := parseID(pos[0])
	if err != nil {
		return nil, err
	}
	cl, err := a.client()
	if err != nil {
		return nil, err
	}
	resp, err := cl.GetJob(ctx, req(&apiv1.GetJobRequest{Id: jobID}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func (a *app) jobDetail(ctx context.Context, args []string) error {
	m, err := a.fetchJob(ctx, args, "job ID")
	if err != nil {
		return err
	}
	if a.jsonOutput {
		attempts := make([]map[string]any, 0, len(m.Attempts))
		for _, at := range m.Attempts {
			cacheHits := map[string]bool{}
			if len(at.CacheHits) > 0 {
				cacheHits = maps.Clone(at.CacheHits)
			}
			item := map[string]any{
				"id":                at.Id,
				"n":                 at.N,
				"epoch":             at.Epoch,
				"runner":            at.Runner,
				"outcome":           at.Outcome,
				"error_class":       at.ErrorClass,
				"message":           at.Message,
				"started_at":        at.StartedAt,
				"finished_at":       at.FinishedAt,
				"current":           at.Current,
				"prepare_ms":        at.PrepareMs,
				"step_ms":           at.StepMs,
				"upload_ms":         at.UploadMs,
				"peak_memory_bytes": at.PeakMemoryBytes,
				"oom_killed":        at.OomKilled,
				"cache_hits":        cacheHits,
			}
			if at.ExitCode != nil {
				item["exit_code"] = *at.ExitCode
			}
			attempts = append(attempts, item)
		}
		var queue map[string]any
		if m.Queue != nil {
			queue = map[string]any{"ahead": m.Queue.Ahead, "first_run_id": m.Queue.FirstRunId}
		}
		return a.writeJSON(map[string]any{
			"ok":               true,
			"job":              toJobJSON(m.Job),
			"run":              toRunJSON(m.Run),
			"attempts":         attempts,
			"queue":            queue,
			"spec_json":        m.SpecJson,
			"declared_outputs": nonNilSlice(m.DeclaredOutputs),
			"outputs":          toJobOutputsJSON(m.Outputs),
			"release":          toReleaseJSON(m.Release),
			"purged_at":        m.PurgedAt,
		})
	}
	j := m.Job
	fmt.Fprintf(a.stdout, "job #%d  %s  %s  kind=%s  platform=%s  executor=%s\n",
		j.Id, j.DisplayName, j.State, j.Kind, dashText(j.Platform), dashText(j.Executor))
	if m.Run != nil {
		fmt.Fprintf(a.stdout, "run #%d  %s  %s  %s  rerun %d  %s/jobs/%d\n",
			m.Run.Id, m.Run.Repo, m.Run.Workflow, m.Run.Ref, j.Rerun, a.server, j.Id)
	}
	if j.Runner != "" {
		fmt.Fprintf(a.stdout, "Runner：%s\n", j.Runner)
	}
	if j.Environment != "" {
		fmt.Fprintf(a.stdout, "Environment：%s\n", j.Environment)
	}
	if len(j.Needs) > 0 {
		fmt.Fprintf(a.stdout, "依赖：%s\n", strings.Join(j.Needs, ", "))
	}
	if len(j.WaitingOn) > 0 {
		fmt.Fprintf(a.stdout, "等待上游：%s\n", strings.Join(j.WaitingOn, ", "))
	}
	if j.WaitReason != "" {
		fmt.Fprintf(a.stdout, "等待原因：%s\n", j.WaitReason)
	}
	if m.Queue != nil && m.Queue.Ahead > 0 {
		fmt.Fprintf(a.stdout, "排队位置：前方还有 %d 个待领取 job（队首 run #%d）\n", m.Queue.Ahead, m.Queue.FirstRunId)
	}
	if j.Reason != "" {
		fmt.Fprintf(a.stdout, "说明：%s\n", j.Reason)
	}
	if j.Progress != nil {
		fmt.Fprintf(a.stdout, "进度：%s（%s）\n", j.Progress.Phase, j.Progress.Detail)
	}
	if len(m.Attempts) > 0 {
		fmt.Fprintln(a.stdout, "\n尝试记录：")
		showProfile := slices.ContainsFunc(m.Attempts, hasAttemptProfile)
		rows := make([][]string, 0, len(m.Attempts))
		for _, at := range m.Attempts {
			cur := ""
			if at.Current {
				cur = "*"
			}
			code := "-"
			if at.ExitCode != nil {
				code = strconv.Itoa(int(*at.ExitCode))
			}
			row := []string{
				cur + "#" + strconv.FormatInt(at.Id, 10), strconv.Itoa(int(at.N)), dashText(at.Runner),
				dashText(at.Outcome), code, dashText(at.ErrorClass), truncate(at.Message, 60), ago(at.StartedAt),
			}
			if showProfile {
				row = append(row, formatAttemptPhases(at), formatAttemptMemory(at), formatAttemptCacheHits(at.CacheHits))
			}
			rows = append(rows, row)
		}
		header := "ATTEMPT\t次序\tRunner\t结果\t退出码\t错误类\t说明\t开始"
		if showProfile {
			header += "\t分段耗时\t内存峰值\t缓存命中"
		}
		a.table(header, rows)
	}
	if m.Outputs != nil && len(m.Outputs.Outputs) > 0 {
		fmt.Fprintln(a.stdout, "\n产物：")
		a.printJobOutputs(m.Outputs)
	}
	if m.Release != nil {
		fmt.Fprintln(a.stdout, "\n发布：")
		a.printJobRelease(m.Release)
	}
	return nil
}

func (a *app) jobOutputs(ctx context.Context, args []string) error {
	m, err := a.fetchJob(ctx, args, "job outputs ID")
	if err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":               true,
			"job_id":           m.Job.GetId(),
			"declared_outputs": nonNilSlice(m.DeclaredOutputs),
			"outputs":          toJobOutputsJSON(m.Outputs),
			"purged_at":        m.PurgedAt,
		})
	}
	if m.Outputs == nil || (m.Outputs.Manifest == "" && len(m.Outputs.Outputs) == 0) {
		fmt.Fprintln(a.stdout, "没有产物")
		return nil
	}
	if m.Outputs.Missing {
		fmt.Fprintf(a.stdout, "结果 manifest %s 已不在存储中\n", m.Outputs.Manifest)
		return nil
	}
	a.printJobOutputs(m.Outputs)
	return nil
}

func (a *app) printJobOutputs(o *apiv1.JobOutputs) {
	rows := make([][]string, 0)
	for _, out := range o.Outputs {
		if out.Missing {
			rows = append(rows, []string{out.Name, "-", "-", "missing"})
			continue
		}
		if len(out.Files) == 0 {
			rows = append(rows, []string{out.Name, "-", bytesize.Format(out.SizeBytes), fmt.Sprintf("%d 文件", out.FileCount)})
			continue
		}
		for _, f := range out.Files {
			st := "ok"
			if f.Missing {
				st = "missing"
			} else if f.Symlink != "" {
				st = "-> " + f.Symlink
			}
			rows = append(rows, []string{out.Name, f.Path, bytesize.Format(f.SizeBytes), st})
		}
	}
	a.table("输出\t路径\t大小\t状态", rows)
}

func (a *app) jobRelease(ctx context.Context, args []string) error {
	m, err := a.fetchJob(ctx, args, "job release ID")
	if err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":      true,
			"job_id":  m.Job.GetId(),
			"release": toReleaseJSON(m.Release),
		})
	}
	if m.Release == nil {
		fmt.Fprintln(a.stdout, "没有发布记录")
		return nil
	}
	a.printJobRelease(m.Release)
	return nil
}

func (a *app) printJobRelease(r *apiv1.ReleaseInfo) {
	fmt.Fprintf(a.stdout, "目标仓库：%s  tag：%s  状态：%s  阶段：%s\n", dashText(r.TargetRepo), dashText(r.Tag), r.State, dashText(r.Stage))
	if r.Error != "" {
		fmt.Fprintf(a.stdout, "错误：%s\n", r.Error)
	}
	if len(r.Targets) > 0 {
		rows := make([][]string, 0, len(r.Targets))
		for _, t := range r.Targets {
			rows = append(rows, []string{t.Kind, dashText(t.Name), dashText(t.Target), t.State, dashText(t.Url), truncate(t.Error, 60)})
		}
		a.table("类型\t名称\t目标\t状态\t链接\t错误", rows)
	}
}

func (a *app) jobDownload(ctx context.Context, args []string) error {
	const use = "job download JOB_ID --output O --path P [-o FILE]"
	fs := newFlags("job download")
	output := fs.String("output", "", "产物输出名称")
	filePath := fs.String("path", "", "输出内的文件路径")
	outFile := fs.String("o", "", "保存到本地文件路径（省略时写入标准输出）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, use); err != nil {
		return err
	}
	if *output == "" || *filePath == "" {
		return usageErrorf("用法：kiln %s", use)
	}
	if a.jsonOutput && *outFile == "" {
		return usageErrorf("--json 模式下下载产物请使用 -o FILE 指定输出文件")
	}
	jobID, err := parseID(pos[0])
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.GetJobOutputDownloadURL(ctx, req(&apiv1.GetJobOutputDownloadURLRequest{
		JobId:  jobID,
		Output: *output,
		Path:   *filePath,
	}))
	if err != nil {
		return err
	}
	dlURL := resp.Msg.Url
	if strings.HasPrefix(dlURL, "/") {
		dlURL = a.server + dlURL
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, http.NoBody)
	if err != nil {
		return fmt.Errorf("构造下载请求：%w", err)
	}
	hc := downloadHTTPClient()
	httpResp, err := hc.Do(httpReq)
	if err != nil {
		return fmt.Errorf("下载产物：%w", err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		return fmt.Errorf("下载产物失败（HTTP %d）：%s", httpResp.StatusCode, strings.TrimSpace(string(body)))
	}
	h := sha256.New()
	verifyDownload := func(written int64) error {
		if want := resp.Msg.SizeBytes; want > 0 && written != want {
			return fmt.Errorf("下载产物大小不符：实际 %d 字节，期望 %d 字节", written, want)
		}
		if want := resp.Msg.Digest; want != "" {
			got := "sha256:" + hex.EncodeToString(h.Sum(nil))
			if got != want {
				return fmt.Errorf("下载产物摘要不符：实际 %s，期望 %s", got, want)
			}
		}
		return nil
	}
	if *outFile != "" {
		written, err := writeVerifiedDownloadFile(*outFile, httpResp.Body, h, verifyDownload)
		if err != nil {
			return err
		}
		if a.jsonOutput {
			return a.writeJSON(map[string]any{
				"ok":         true,
				"job_id":     jobID,
				"output":     *output,
				"path":       *filePath,
				"filename":   resp.Msg.Filename,
				"digest":     resp.Msg.Digest,
				"size_bytes": written,
				"expires_at": resp.Msg.ExpiresAt,
				"saved_to":   *outFile,
			})
		}
		fmt.Fprintf(a.stdout, "已下载 %s（%s）到 %s\n", resp.Msg.Filename, bytesize.Format(written), *outFile)
		return nil
	}
	written, err := io.Copy(io.MultiWriter(a.stdout, h), httpResp.Body)
	if err != nil {
		return fmt.Errorf("写出产物：%w", err)
	}
	return verifyDownload(written)
}

func writeVerifiedDownloadFile(dstPath string, body io.Reader, h io.Writer, verify func(int64) error) (int64, error) {
	f, err := os.CreateTemp(filepath.Dir(dstPath), ".kiln-dl-*")
	if err != nil {
		return 0, fmt.Errorf("创建临时文件 %s：%w", dstPath, err)
	}
	tmpPath := f.Name()
	defer func() {
		if f != nil {
			_ = f.Close()
		}
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()
	written, err := io.Copy(io.MultiWriter(f, h), body)
	cerr := f.Close()
	f = nil
	if err != nil {
		return 0, fmt.Errorf("写入文件 %s：%w", dstPath, err)
	}
	if cerr != nil {
		return 0, fmt.Errorf("关闭文件 %s：%w", dstPath, cerr)
	}
	if err := verify(written); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return 0, fmt.Errorf("保存文件 %s：%w", dstPath, err)
	}
	tmpPath = ""
	return written, nil
}

func downloadHTTPClient() *http.Client {
	var tr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = base.Clone()
	} else {
		tr = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	tr.ResponseHeaderTimeout = apiTimeout
	return &http.Client{Transport: tr, CheckRedirect: gh.SafeRedirect}
}

// formatUnixShort 用于 CLI 简短时间戳显示。
func formatUnixShort(ts int64) string {
	if ts == 0 {
		return "-"
	}
	return time.Unix(ts, 0).Local().Format("2006-01-02 15:04")
}

func hasAttemptProfile(at *apiv1.JobAttempt) bool {
	return at.PrepareMs > 0 || at.StepMs > 0 || at.UploadMs > 0 || at.PeakMemoryBytes > 0 || at.OomKilled || len(at.CacheHits) > 0
}

func formatDurationMS(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	if ms < 60_000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	}
	return fmt.Sprintf("%dm%ds", ms/60_000, (ms%60_000)/1000)
}

func formatAttemptPhases(at *apiv1.JobAttempt) string {
	if at.PrepareMs <= 0 && at.StepMs <= 0 && at.UploadMs <= 0 {
		return "-"
	}
	return fmt.Sprintf("准备 %s / 步骤 %s / 上传 %s", formatDurationMS(at.PrepareMs), formatDurationMS(at.StepMs), formatDurationMS(at.UploadMs))
}

func formatAttemptMemory(at *apiv1.JobAttempt) string {
	switch {
	case at.PeakMemoryBytes > 0 && at.OomKilled:
		return bytesize.Format(at.PeakMemoryBytes) + " [OOM]"
	case at.PeakMemoryBytes > 0:
		return bytesize.Format(at.PeakMemoryBytes)
	case at.OomKilled:
		return "[OOM]"
	default:
		return "-"
	}
}

var cacheHitOrder = []string{"git", "image", "runtime", "toolcache"}

func formatAttemptCacheHits(hits map[string]bool) string {
	if len(hits) == 0 {
		return "-"
	}
	var keys []string
	seen := make(map[string]bool, len(hits))
	for _, k := range cacheHitOrder {
		if _, ok := hits[k]; ok {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	var extra []string
	for k := range hits {
		if !seen[k] {
			extra = append(extra, k)
		}
	}
	slices.Sort(extra)
	keys = append(keys, extra...)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		state := "未命中"
		if hits[k] {
			state = "命中"
		}
		parts = append(parts, k+":"+state)
	}
	return strings.Join(parts, ", ")
}
