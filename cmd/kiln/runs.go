package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/bytesize"
	"github.com/hewenyu/kilnflow.dev/internal/shorten"
)

// runs 列出最近的 run（支持多维度筛选与游标翻页）。
func (a *app) runs(ctx context.Context, args []string) error {
	fs := newFlags("runs")
	repo := fs.String("repo", "", "仓库（完整 owner/name 或子串）")
	state := fs.String("state", "", "状态（queued | active | succeeded | failed | cancelled | skipped）")
	wf := fs.String("workflow", "", "workflow 文件名或名称")
	ref := fs.String("ref", "", "分支、tag 或完整 ref")
	actor := fs.String("actor", "", "发起人 GitHub 登录名")
	before := fs.Int64("before", 0, "只列出 ID 小于该值的 run（更早一页）")
	after := fs.Int64("after", 0, "只列出 ID 大于该值的 run（较新一页）")
	n := int32Flag(fs, "n", 30, "数量")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := noExtraArgs(pos, "runs [--repo R] [--state S] [--workflow W] [--ref REF] [--actor A] [--before ID | --after ID] [-n 30]"); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListRuns(ctx, req(&apiv1.ListRunsRequest{
		Repo:     *repo,
		Limit:    *n,
		State:    *state,
		Workflow: *wf,
		Ref:      *ref,
		Actor:    *actor,
		Before:   *before,
		After:    *after,
	}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		runs := make([]map[string]any, 0, len(m.Runs))
		for _, r := range m.Runs {
			runs = append(runs, toRunJSON(r))
		}
		return a.writeJSON(map[string]any{
			"ok":          true,
			"runs":        runs,
			"has_more":    m.HasMore,
			"next_before": m.NextBefore,
			"next_after":  m.NextAfter,
		})
	}
	rows := make([][]string, 0, len(m.Runs))
	for _, r := range m.Runs {
		rows = append(rows, []string{"#" + strconv.FormatInt(r.Id, 10), r.State, r.Repo, r.Workflow, r.Event, r.Ref, shorten.Hash(r.Sha), ago(r.CreatedAt)})
	}
	a.table("RUN\t状态\t仓库\tworkflow\t事件\tref\tcommit\t创建", rows)
	if m.NextAfter > 0 {
		fmt.Fprintf(a.stdout, "较新一页：kiln runs --after %d\n", m.NextAfter)
	}
	if m.NextBefore > 0 {
		fmt.Fprintf(a.stdout, "更早一页：kiln runs --before %d\n", m.NextBefore)
	}
	return nil
}

// showRun 输出 run 详情、历史 rerun、活动记录、合并队列状态和 job 列表。
func (a *app) showRun(ctx context.Context, args []string) error {
	const use = "run RUN_ID [--rerun N]"
	fs := newFlags("run")
	rerunFlag := int32Flag(fs, "rerun", 0, "查看指定序号的运行（0 为首次运行）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, use); err != nil {
		return err
	}
	runID, err := parseID(pos[0])
	if err != nil {
		return err
	}
	getReq := &apiv1.GetRunRequest{Id: runID}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "rerun" {
			v := *rerunFlag
			getReq.Rerun = &v
		}
	})
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.GetRun(ctx, req(getReq))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		jobs := make([]map[string]any, 0, len(m.Jobs))
		for _, j := range m.Jobs {
			jobs = append(jobs, toJobJSON(j))
		}
		reruns := make([]map[string]any, 0, len(m.Reruns))
		for _, rr := range m.Reruns {
			reruns = append(reruns, map[string]any{
				"n":           rr.N,
				"state":       rr.State,
				"created_at":  rr.CreatedAt,
				"finished_at": rr.FinishedAt,
			})
		}
		activity := make([]map[string]any, 0, len(m.Activity))
		for _, act := range m.Activity {
			var detail any
			if act.DetailJson != "" {
				_ = json.Unmarshal([]byte(act.DetailJson), &detail)
			}
			activity = append(activity, map[string]any{
				"id":          act.Id,
				"actor":       act.Actor,
				"action":      act.Action,
				"detail_json": act.DetailJson,
				"detail":      detail,
				"created_at":  act.CreatedAt,
			})
		}
		var mq map[string]any
		if m.MergeQueue != nil {
			mq = map[string]any{
				"repo":     m.MergeQueue.Repo,
				"pr":       m.MergeQueue.Pr,
				"position": m.MergeQueue.Position,
			}
			if m.MergeQueue.Entry != nil {
				mq["entry"] = toMergeQueueEntryJSON(m.MergeQueue.Entry)
			}
		}
		return a.writeJSON(map[string]any{
			"ok":           true,
			"run":          toRunJSON(m.Run),
			"viewed_rerun": m.ViewedRerun,
			"jobs":         jobs,
			"reruns":       reruns,
			"activity":     activity,
			"merge_queue":  mq,
		})
	}
	r := m.Run
	fmt.Fprintf(a.stdout, "run #%d  %s  %s  %s  %s %s@%s  rerun %d  %s/runs/%d\n",
		r.Id, r.State, r.Repo, r.Workflow, r.Event, r.Ref, shorten.Hash(r.Sha), r.Rerun, a.server, r.Id)
	if r.Error != "" {
		fmt.Fprintln(a.stdout, "\n配置错误：\n"+r.Error)
	}
	if mq := m.MergeQueue; mq != nil && mq.Entry != nil {
		fmt.Fprintf(a.stdout, "合并队列：PR #%d  状态=%s", mq.Pr, mq.Entry.State)
		if mq.Position > 0 {
			fmt.Fprintf(a.stdout, "  排位=#%d", mq.Position)
		}
		if mq.Entry.Status != "" {
			fmt.Fprintf(a.stdout, "  %s", mq.Entry.Status)
		}
		fmt.Fprintln(a.stdout)
	}
	rows := make([][]string, 0, len(m.Jobs))
	for _, j := range m.Jobs {
		st := j.State
		if j.CachedFromJobId != 0 {
			st += fmt.Sprintf("（缓存 #%d）", j.CachedFromJobId)
		}
		dur := ""
		if j.StartedAt != 0 {
			end := j.FinishedAt
			if end == 0 {
				end = time.Now().Unix()
			}
			dur = (time.Duration(end-j.StartedAt) * time.Second).String()
		}
		rows = append(rows, []string{strconv.FormatInt(j.Id, 10), j.DisplayName, st, j.Platform, j.Runner, dur, jobNote(j)})
	}
	fmt.Fprintln(a.stdout)
	a.table("JOB\t名称\t状态\t平台\tRunner\t耗时\t说明", rows)
	if len(m.Activity) > 0 {
		fmt.Fprintln(a.stdout, "\n活动记录：")
		actRows := make([][]string, 0, len(m.Activity))
		for _, act := range m.Activity {
			actRows = append(actRows, []string{formatUnixShort(act.CreatedAt), act.Actor, act.Action, truncate(act.DetailJson, 60)})
		}
		a.table("时间\t操作者\t动作\t详情", actRows)
	}
	return nil
}

// logs 输出 job 日志；-f 时持续输出直到 job 结束或被中断，--tail 从尾部读取，-o FILE 完整写入文件。
func (a *app) logs(ctx context.Context, args []string) error {
	const use = "logs JOB_ID [-f] [--attempt ID] [--tail] [-o FILE]"
	fs := newFlags("logs")
	follow := fs.Bool("f", false, "持续输出直到结束")
	attempt := fs.Int64("attempt", 0, "attempt ID，默认最新")
	tail := fs.Bool("tail", false, "从日志尾部开始读取")
	outFile := fs.String("o", "", "写入完整日志到本地文件")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, use); err != nil {
		return err
	}
	if *follow && a.jsonOutput {
		return usageErrorf("--json 不支持与 -f 流式日志同时使用")
	}
	jobID, err := parseID(pos[0])
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}

	dst := a.stdout
	var file *os.File
	var tmpPath string
	var buf bytes.Buffer
	defer func() {
		if file != nil {
			_ = file.Close()
		}
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()
	if *outFile == "" && a.jsonOutput {
		dst = &buf
	}

	var (
		off        int64
		totalBytes int64
		first      = true
		startOff   int64
		lastResp   *apiv1.GetJobLogResponse
	)
	for {
		resp, err := cl.GetJobLog(ctx, req(&apiv1.GetJobLogRequest{
			JobId:     jobID,
			AttemptId: *attempt,
			Offset:    off,
			Tail:      first && *tail,
		}))
		if err != nil {
			return err // 包括用户按 Ctrl-C 中断 -f，由 exitCode 映射为 130
		}
		m := resp.Msg
		if first {
			startOff = m.StartOffset
			first = false
			if *outFile != "" {
				f, err := os.CreateTemp(filepath.Dir(*outFile), ".kiln-log-*")
				if err != nil {
					return fmt.Errorf("创建临时日志文件 %s：%w", *outFile, err)
				}
				file = f
				tmpPath = f.Name()
				dst = f
			}
		}
		lastResp = m
		if len(m.Data) > 0 {
			n, werr := dst.Write(m.Data)
			totalBytes += int64(n)
			if werr != nil {
				return werr
			}
		}
		off = m.NextOffset
		if len(m.Data) > 0 {
			continue
		}
		if !*follow || m.Finished {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if file != nil {
		if err := file.Close(); err != nil {
			return fmt.Errorf("关闭日志文件 %s：%w", *outFile, err)
		}
		file = nil
		if err := os.Rename(tmpPath, *outFile); err != nil {
			return fmt.Errorf("保存日志文件 %s：%w", *outFile, err)
		}
		tmpPath = ""
		if a.jsonOutput {
			return a.writeJSON(map[string]any{
				"ok":                 true,
				"job_id":             jobID,
				"attempt_id":         lastResp.GetAttemptId(),
				"current_attempt_id": lastResp.GetCurrentAttemptId(),
				"start_offset":       startOff,
				"next_offset":        off,
				"finished":           lastResp.GetFinished(),
				"job_state":          lastResp.GetJobState(),
				"job_terminal":       lastResp.GetJobTerminal(),
				"size_bytes":         totalBytes,
				"saved_to":           *outFile,
			})
		}
		fmt.Fprintf(a.stdout, "已写入日志（%s）到 %s\n", bytesize.Format(totalBytes), *outFile)
		return nil
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{
			"ok":                 true,
			"job_id":             jobID,
			"attempt_id":         lastResp.GetAttemptId(),
			"current_attempt_id": lastResp.GetCurrentAttemptId(),
			"start_offset":       startOff,
			"next_offset":        off,
			"finished":           lastResp.GetFinished(),
			"job_state":          lastResp.GetJobState(),
			"job_terminal":       lastResp.GetJobTerminal(),
			"data":               buf.String(),
		})
	}
	return nil
}

func (a *app) cancel(ctx context.Context, args []string) error {
	fs := newFlags("cancel")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, "cancel RUN_ID"); err != nil {
		return err
	}
	runID, err := parseID(pos[0])
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	if _, err := cl.CancelRun(ctx, req(&apiv1.CancelRunRequest{Id: runID})); err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "run_id": runID})
	}
	fmt.Fprintln(a.stdout, "已请求取消")
	return nil
}

func (a *app) rerun(ctx context.Context, args []string) error {
	const use = "rerun RUN_ID [--mode failed|all|all_no_cache] [--keep]"
	fs := newFlags("rerun")
	mode := fs.String("mode", "failed", "failed | all | all_no_cache")
	keep := fs.Bool("keep", false, "失败时保留工作区供排查")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, use); err != nil {
		return err
	}
	runID, err := parseID(pos[0])
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.RerunRun(ctx, req(&apiv1.RerunRunRequest{Id: runID, Mode: *mode, KeepOnFailure: *keep}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "run_id": runID, "rerun": resp.Msg.Rerun})
	}
	fmt.Fprintf(a.stdout, "已创建 rerun %d\n", resp.Msg.Rerun)
	return nil
}

func (a *app) rerunJob(ctx context.Context, args []string) error {
	const use = "rerun-job JOB_ID [--keep]"
	fs := newFlags("rerun-job")
	keep := fs.Bool("keep", false, "失败时保留工作区供排查")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, use); err != nil {
		return err
	}
	jobID, err := parseID(pos[0])
	if err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.RerunJob(ctx, req(&apiv1.RerunJobRequest{JobId: jobID, KeepOnFailure: *keep}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "job_id": jobID, "rerun": resp.Msg.Rerun})
	}
	fmt.Fprintf(a.stdout, "已创建 rerun %d\n", resp.Msg.Rerun)
	return nil
}

const dispatchUsage = `用法：kiln dispatch <子命令或参数> [--json]

  dispatch list REPO [--ref REF]            列出仓库指定 ref 下的 workflow 及手动触发 inputs 定义
  dispatch REPO WORKFLOW [--ref REF] [-i key=value ...] [--request-id ID]
                                            手动触发 workflow_dispatch 构建
`

func (a *app) dispatch(ctx context.Context, args []string) error {
	sub, rest, err := a.splitSub(args)
	if err != nil {
		return err
	}
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprint(a.stdout, dispatchUsage)
		return nil
	case "list":
		return a.dispatchList(ctx, rest)
	}
	const use = "dispatch REPO WORKFLOW [--ref REF] [-i key=value ...] [--request-id ID]"
	fs := newFlags("dispatch")
	ref := fs.String("ref", "", "分支或 tag，默认为默认分支")
	var inputs multi
	fs.Var(&inputs, "i", "输入 key=value（可重复）")
	requestID := fs.String("request-id", "", "幂等请求 ID（同一 ID 只创建一个 run）")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 2, use); err != nil {
		return err
	}
	in := make(map[string]string, len(inputs))
	for _, kv := range inputs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return usageErrorf("输入应写成 key=value：%s", kv)
		}
		in[k] = v
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.Dispatch(ctx, req(&apiv1.DispatchRequest{
		Repo:      pos[0],
		Workflow:  pos[1],
		Ref:       *ref,
		Inputs:    in,
		RequestId: *requestID,
	}))
	if err != nil {
		return err
	}
	if a.jsonOutput {
		return a.writeJSON(map[string]any{"ok": true, "run_id": resp.Msg.RunId})
	}
	fmt.Fprintf(a.stdout, "已创建 run #%d\n", resp.Msg.RunId)
	return nil
}

func (a *app) dispatchList(ctx context.Context, args []string) error {
	const use = "dispatch list REPO [--ref REF]"
	fs := newFlags("dispatch list")
	ref := fs.String("ref", "", "分支、tag 或完整 ref，默认为默认分支")
	pos, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := exactArgs(pos, 1, use); err != nil {
		return err
	}
	cl, err := a.client()
	if err != nil {
		return err
	}
	resp, err := cl.ListDispatchWorkflows(ctx, req(&apiv1.ListDispatchWorkflowsRequest{
		Repo: pos[0],
		Ref:  *ref,
	}))
	if err != nil {
		return err
	}
	m := resp.Msg
	if a.jsonOutput {
		wfs := make([]map[string]any, 0, len(m.Workflows))
		for _, w := range m.Workflows {
			ins := make([]map[string]any, 0, len(w.Inputs))
			for _, in := range w.Inputs {
				ins = append(ins, map[string]any{
					"name":          in.Name,
					"description":   in.Description,
					"type":          in.Type,
					"default_value": in.DefaultValue,
					"required":      in.Required,
					"options":       nonNilSlice(in.Options),
				})
			}
			wfs = append(wfs, map[string]any{
				"file":         w.File,
				"name":         w.Name,
				"dispatchable": w.Dispatchable,
				"config_error": w.ConfigError,
				"inputs":       ins,
			})
		}
		return a.writeJSON(map[string]any{
			"ok":             true,
			"repo":           m.Repo,
			"ref":            m.Ref,
			"sha":            m.Sha,
			"default_branch": m.DefaultBranch,
			"workflows":      wfs,
		})
	}
	fmt.Fprintf(a.stdout, "%s  %s@%s（默认分支 %s）\n", m.Repo, m.Ref, shorten.Hash(m.Sha), dashText(m.DefaultBranch))
	rows := make([][]string, 0, len(m.Workflows))
	for _, w := range m.Workflows {
		inNames := make([]string, 0, len(w.Inputs))
		for _, in := range w.Inputs {
			label := in.Name
			if in.Required {
				label += "*"
			}
			inNames = append(inNames, label)
		}
		note := strings.Join(inNames, ", ")
		if w.ConfigError != "" {
			note = "配置错误：" + truncate(w.ConfigError, 60)
		}
		rows = append(rows, []string{
			w.File, dashText(w.Name), boolText(w.Dispatchable, "是", "否"), dashText(note),
		})
	}
	a.table("文件\t名称\t可手动触发\tinputs / 说明", rows)
	return nil
}

// jobNote 返回 job 列表中的"说明"：排队中的 job 显示等待原因（例如资源不够时需要多少、各 Runner 能提供多少），
// 其他显示原因。
func jobNote(j *apiv1.Job) string {
	if j.WaitReason != "" {
		return truncate("等待："+j.WaitReason, 160)
	}
	return truncate(j.Reason, 60)
}
