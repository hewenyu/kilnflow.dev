package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/npm"
	"github.com/hewenyu/kilnflow.dev/internal/release"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/planner"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// run、job 和日志的查询与操作（CLI 和 Dashboard 共用）。

const (
	defaultRunListLimit = 30
	maxRunListLimit     = 500
	runActivityLimit    = 50
	// OutputURLTTL 是产物下载地址（CAS 预签名 URL）的有效期。
	OutputURLTTL = 5 * time.Minute
	// logChunk 是一次读取日志的最大字节数。
	logChunk            = 1 << 20
	initialLogTailBytes = 2 << 20
)

var npmjsHost = func() string {
	u, _ := url.Parse(npm.DefaultRegistry)
	return u.Host
}()

func toAPIRun(r *cistore.Run, repo string) *apiv1.Run {
	out := &apiv1.Run{
		Id: r.ID, Repo: repo, Workflow: r.Workflow, WorkflowName: r.WorkflowName, Event: r.Event, Ref: r.Ref, Sha: r.SHA,
		State: string(r.State), Rerun: clampInt32(r.CurrentRerun), CreatedAt: r.CreatedAt.Unix(), Source: r.Source,
		Error: deref(r.ConfigError), SenderLogin: r.SenderLogin, SenderIsBot: r.SenderIsBot,
	}
	if r.FinishedAt != nil {
		out.FinishedAt = r.FinishedAt.Unix()
	}
	if r.PRNumber != nil {
		out.PrNumber = clampInt32(*r.PRNumber)
	}
	if r.PurgedAt != nil {
		out.PurgedAt = r.PurgedAt.Unix()
	}
	return out
}

func toAPIAttemptProgress(p *store.AttemptProgress) *apiv1.AttemptProgress {
	if p == nil {
		return nil
	}
	return &apiv1.AttemptProgress{
		Phase:          p.Phase,
		Detail:         p.Detail,
		Step:           clampInt32(p.Step),
		PhaseStartedAt: p.PhaseStartedAt,
		MovedAt:        p.MovedAt,
		ReportedAt:     p.ReportedAt,
		FilesTotal:     clampInt32(p.FilesTotal),
		FilesDone:      clampInt32(p.FilesDone),
		FilesSkipped:   clampInt32(p.FilesSkipped),
		BytesTotal:     p.BytesTotal,
		BytesDone:      p.BytesDone,
		BytesSent:      p.BytesSent,
		Retries:        clampInt32(p.Retries),
		LastError:      p.LastError,
	}
}

func toAPIJob(j *cistore.Job, runner string) *apiv1.Job {
	out := &apiv1.Job{
		Id: j.ID, JobKey: j.JobKey, DisplayName: j.DisplayName, State: string(j.State), Kind: string(j.Kind), Platform: j.Platform,
		Executor: string(j.Executor), Attempts: clampInt32(j.AttemptCount), Reason: deref(j.Reason), ActionKey: deref(j.ActionKey),
		Rerun: clampInt32(j.Rerun), Runner: runner, Effects: j.Effects, KeepOnFailure: j.KeepOnFailure, Environment: deref(j.Environment),
	}
	if j.CachedFrom != nil {
		out.CachedFromJobId = *j.CachedFrom
	}
	if j.ReusedFrom != nil {
		out.ReusedFromJobId = *j.ReusedFrom
	}
	if j.CurrentAttemptID != nil {
		out.CurrentAttemptId = *j.CurrentAttemptID
	}
	if j.State == store.JobPending {
		out.WaitReason = deref(j.WaitReason)
	}
	if j.StartedAt != nil {
		out.StartedAt = j.StartedAt.Unix()
	}
	if j.FinishedAt != nil {
		out.FinishedAt = j.FinishedAt.Unix()
	}
	return out
}

func (s *Service) enrichAPIJobs(ctx context.Context, jobs []*cistore.Job) ([]*apiv1.Job, error) {
	runners, err := s.RunnerNames(ctx, jobs)
	if err != nil {
		return nil, err
	}
	var running []int64
	byID := make(map[int64]*cistore.Job, len(jobs))
	for _, j := range jobs {
		byID[j.ID] = j
		if j.State == store.JobRunning && j.CurrentAttemptID != nil {
			running = append(running, *j.CurrentAttemptID)
		}
	}
	progress, err := cistore.AttemptProgresses(ctx, s.db, running)
	if err != nil {
		return nil, err
	}
	out := make([]*apiv1.Job, 0, len(jobs))
	for _, j := range jobs {
		item := toAPIJob(j, runners[j.ID])
		for _, n := range j.Needs {
			up, ok := byID[n]
			if !ok {
				item.Needs = append(item.Needs, "")
				continue
			}
			item.Needs = append(item.Needs, up.DisplayName)
			if j.State == store.JobWaiting && !up.State.Terminal() {
				item.WaitingOn = append(item.WaitingOn, up.DisplayName)
			}
		}
		if j.State == store.JobRunning && j.CurrentAttemptID != nil {
			item.Progress = toAPIAttemptProgress(progress[*j.CurrentAttemptID])
		}
		out = append(out, item)
	}
	return out, nil
}

// RunnerNames 一次查出各 job 当前 attempt 所在的 Runner 名称（job ID → 名称）。
func (s *Service) RunnerNames(ctx context.Context, jobs []*cistore.Job) (map[int64]string, error) {
	attempts := map[int64]int64{} // attempt → job
	ids := make([]int64, 0, len(jobs))
	for _, j := range jobs {
		if j.CurrentAttemptID != nil {
			attempts[*j.CurrentAttemptID] = j.ID
			ids = append(ids, *j.CurrentAttemptID)
		}
	}
	out := map[int64]string{}
	if len(ids) == 0 {
		return out, nil
	}
	type attemptRunner struct {
		AttemptID int64
		Name      string
	}
	rows, err := s.db.Query(ctx, `SELECT a.id, `+cistore.AttemptExecutorSQL+` FROM attempts a LEFT JOIN runners r ON r.id=a.runner_id WHERE a.id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[attemptRunner])
	if err != nil {
		return nil, err
	}
	for _, ar := range list {
		out[attempts[ar.AttemptID]] = ar.Name
	}
	return out, nil
}

func validRunState(state string) bool {
	switch store.RunState(state) {
	case "", store.RunQueued, store.RunActive, store.RunSucceeded, store.RunFailed, store.RunCancelled, store.RunSkipped:
		return true
	}
	return false
}

func (a *rpcAPI) ListRuns(ctx context.Context, req *connect.Request[apiv1.ListRunsRequest]) (*connect.Response[apiv1.ListRunsResponse], error) {
	m := req.Msg
	if !validRunState(m.State) {
		return nil, invalid(fmt.Errorf("未知的 run 状态 %q（支持 queued、active、succeeded、failed、cancelled 或 skipped）", m.State))
	}
	if m.Before < 0 || m.After < 0 {
		return nil, invalid(errors.New("before 和 after 不能为负数"))
	}
	if m.Before > 0 && m.After > 0 {
		return nil, invalid(errors.New("before 和 after 不能同时指定"))
	}
	limit := int(m.Limit)
	if limit <= 0 {
		limit = defaultRunListLimit
	}
	limit = min(limit, maxRunListLimit)

	sf := &cistore.RunFilter{
		State:    store.RunState(m.State),
		Workflow: strings.TrimSpace(m.Workflow),
		Ref:      strings.TrimSpace(m.Ref),
		Actor:    strings.TrimSpace(m.Actor),
		Before:   m.Before,
		After:    m.After,
		Limit:    limit + 1,
	}
	repo := strings.TrimSpace(m.Repo)
	if repo != "" {
		if strings.Contains(repo, "/") {
			r, err := store.FindRepo(ctx, a.s.db, repo)
			if err != nil {
				return nil, rpcError(connect.CodeInvalidArgument, err)
			}
			sf.RepoID = r.ID
		} else {
			sf.RepoLike = repo
		}
	}
	runs, repos, err := cistore.QueryRuns(ctx, a.s.db, sf)
	if err != nil {
		return nil, err
	}
	hasMore := len(runs) > limit
	if hasMore {
		if sf.After > 0 {
			runs, repos = runs[1:], repos[1:]
		} else {
			runs, repos = runs[:limit], repos[:limit]
		}
	}
	resp := &apiv1.ListRunsResponse{HasMore: hasMore}
	for i, r := range runs {
		resp.Runs = append(resp.Runs, toAPIRun(r, repos[i]))
	}
	if len(runs) > 0 {
		newest, oldest := runs[0].ID, runs[len(runs)-1].ID
		if sf.Before > 0 || (sf.After > 0 && hasMore) {
			resp.NextAfter = newest
		}
		if sf.After > 0 || (sf.After == 0 && hasMore) {
			resp.NextBefore = oldest
		}
	}
	return connect.NewResponse(resp), nil
}

// ListRuns 返回最近的 run 及其仓库全名。repo 为空时列出全部仓库。
func (s *Service) ListRuns(ctx context.Context, repo string, limit int) ([]*cistore.Run, []string, error) {
	var repoID int64
	if repo != "" {
		r, err := store.FindRepo(ctx, s.db, repo)
		if err != nil {
			return nil, nil, rpcError(connect.CodeInvalidArgument, err)
		}
		repoID = r.ID
	}
	return cistore.ListRuns(ctx, s.db, repoID, limit)
}

func (s *Service) runReruns(ctx context.Context, run *cistore.Run) ([]*apiv1.RunRerun, error) {
	rows, err := s.db.Query(ctx, `SELECT rerun, state, created_at, finished_at FROM run_reruns WHERE run_id=$1 AND rerun <= $2 ORDER BY rerun`, run.ID, run.CurrentRerun)
	if err != nil {
		return nil, err
	}
	type rowData struct {
		n        int
		state    string
		created  *time.Time
		finished *time.Time
	}
	recorded, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (rowData, error) {
		var r rowData
		err := row.Scan(&r.n, &r.state, &r.created, &r.finished)
		return r, err
	})
	if err != nil {
		return nil, err
	}
	out := make([]*apiv1.RunRerun, run.CurrentRerun+1)
	for i := range out {
		out[i] = &apiv1.RunRerun{N: clampInt32(i)}
	}
	for _, r := range recorded {
		if r.n < 0 || r.n >= len(out) {
			continue
		}
		item := out[r.n]
		item.State = r.state
		if r.created != nil {
			item.CreatedAt = r.created.Unix()
		}
		if r.finished != nil {
			item.FinishedAt = r.finished.Unix()
		}
	}
	out[run.CurrentRerun].State = string(run.State)
	if run.FinishedAt != nil {
		out[run.CurrentRerun].FinishedAt = run.FinishedAt.Unix()
	}
	return out, nil
}

func (s *Service) runActivity(ctx context.Context, runID int64) ([]*apiv1.AuditEntry, error) {
	rows, err := s.db.Query(ctx, `SELECT id, actor, action, detail, created_at FROM audit_log
		WHERE action LIKE 'run.%' AND detail ? 'run_id' AND (detail->>'run_id')::bigint = $1 ORDER BY id LIMIT $2`, runID, runActivityLimit)
	if err != nil {
		return nil, fmt.Errorf("读取 run 的活动：%w", err)
	}
	return pgx.CollectRows(rows, scanAPIAuditEntry)
}

func (a *rpcAPI) GetRun(ctx context.Context, req *connect.Request[apiv1.GetRunRequest]) (*connect.Response[apiv1.GetRunResponse], error) {
	s := a.s
	run, err := cistore.GetRun(ctx, s.db, req.Msg.Id, false)
	if isNotFound(err) {
		return nil, notFound("没有 run #%d", req.Msg.Id)
	}
	if err != nil {
		return nil, err
	}
	viewedRerun := run.CurrentRerun
	if req.Msg.Rerun != nil {
		n := int(*req.Msg.Rerun)
		if n < 0 || n > run.CurrentRerun {
			return nil, notFound("run #%d 没有第 %d 次运行", run.ID, n)
		}
		viewedRerun = n
	}
	repo, err := store.GetRepo(ctx, s.db, run.RepoID)
	if err != nil {
		return nil, err
	}
	jobs, err := cistore.RerunJobs(ctx, s.db, run.ID, viewedRerun, false)
	if err != nil {
		return nil, err
	}
	apiJobs, err := s.enrichAPIJobs(ctx, jobs)
	if err != nil {
		return nil, err
	}
	reruns, err := s.runReruns(ctx, run)
	if err != nil {
		return nil, err
	}
	activity, err := s.runActivity(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	resp := &apiv1.GetRunResponse{
		Run:         toAPIRun(run, repo.FullName()),
		Jobs:        apiJobs,
		Reruns:      reruns,
		Activity:    activity,
		ViewedRerun: clampInt32(viewedRerun),
	}
	if run.Event == "pull_request" && run.PRNumber != nil {
		pr := *run.PRNumber
		e, pos, err := s.PullMergeQueue(ctx, run.RepoID, pr)
		if err != nil {
			return nil, err
		}
		mq := &apiv1.RunMergeQueue{Repo: repo.FullName(), Pr: clampInt32(pr), Position: clampInt32(pos)}
		if e != nil {
			mq.Entry = mergeQueueEntryMsg(e)
		}
		resp.MergeQueue = mq
	}
	return connect.NewResponse(resp), nil
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func (s *Service) jobAttempts(ctx context.Context, j *cistore.Job) ([]*apiv1.JobAttempt, error) {
	attempts, err := cistore.AttemptsByJob(ctx, s.db, j.ID)
	if err != nil {
		return nil, err
	}
	list := make([]*apiv1.JobAttempt, 0, len(attempts))
	for i, a := range attempts {
		item := &apiv1.JobAttempt{
			Id:              a.ID,
			N:               clampInt32(i + 1),
			Epoch:           a.Epoch,
			Runner:          a.Runner,
			Outcome:         string(a.Outcome),
			ErrorClass:      a.ErrorClass,
			Message:         a.Message,
			StartedAt:       a.StartedAt.Unix(),
			FinishedAt:      unixOrZero(a.FinishedAt),
			Current:         j.CurrentAttemptID != nil && a.ID == *j.CurrentAttemptID,
			PrepareMs:       derefInt64(a.PrepareMS),
			StepMs:          derefInt64(a.StepMS),
			UploadMs:        derefInt64(a.UploadMS),
			PeakMemoryBytes: derefInt64(a.PeakMemoryBytes),
			OomKilled:       a.OOMKilled,
			CacheHits:       maps.Clone(a.CacheHits),
		}
		if a.ExitCode != nil {
			v := clampInt32(*a.ExitCode)
			item.ExitCode = &v
		}
		list = append(list, item)
	}
	return list, nil
}

func sanitizeReleaseDetail(detail map[string]any) {
	assets, ok := detail["assets"].([]any)
	if !ok {
		return
	}
	kept := assets[:0]
	for _, a := range assets {
		am, ok := a.(map[string]any)
		if !ok {
			kept = append(kept, a)
			continue
		}
		if u, ok := am["url"].(string); ok && !release.SafeWebURL(u) {
			delete(am, "url")
		}
		kept = append(kept, am)
	}
	detail["assets"] = kept
}

func npmReleaseURL(detail map[string]any) string {
	name, _ := detail["package"].(string)
	version, _ := detail["version"].(string)
	tarball, _ := detail["tarball"].(string)
	u, err := url.Parse(tarball)
	if npm.ValidName(name) != nil || version == "" || err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, npmjsHost) {
		return ""
	}
	return "https://www.npmjs.com/package/" + name + "/v/" + url.PathEscape(version)
}

func (s *Service) releaseInfoFor(ctx context.Context, jobID int64) (*apiv1.ReleaseInfo, error) {
	var info apiv1.ReleaseInfo
	var progress []byte
	var errMsg *string
	err := s.db.QueryRow(ctx, `SELECT target_repo, tag, state, stage, progress, error FROM releases WHERE job_id=$1`, jobID).
		Scan(&info.TargetRepo, &info.Tag, &info.State, &info.Stage, &progress, &errMsg)
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info.ProgressJson = string(progress)
	info.Error = deref(errMsg)
	rows, err := s.db.Query(ctx, `SELECT kind, name, target, state, detail, coalesce(error, '') FROM release_targets WHERE job_id=$1 ORDER BY seq`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t apiv1.ReleaseTargetInfo
		var detailRaw []byte
		if err := rows.Scan(&t.Kind, &t.Name, &t.Target, &t.State, &detailRaw, &t.Error); err != nil {
			return nil, err
		}
		var detail map[string]any
		if len(detailRaw) > 0 {
			if err := json.Unmarshal(detailRaw, &detail); err != nil {
				return nil, fmt.Errorf("发布目标的结果无法解析：%w", err)
			}
			sanitizeReleaseDetail(detail)
			if t.Kind == "npm" && t.State == "committed" {
				t.Url = npmReleaseURL(detail)
			}
			sanitized, err := json.Marshal(detail)
			if err != nil {
				return nil, err
			}
			t.DetailJson = string(sanitized)
		}
		info.Targets = append(info.Targets, &t)
	}
	return &info, rows.Err()
}

func toAPIJobOutputs(o *JobOutputs) *apiv1.JobOutputs {
	if o == nil {
		return nil
	}
	out := &apiv1.JobOutputs{Manifest: o.Manifest, Missing: o.Missing}
	for _, item := range o.Outputs {
		jo := &apiv1.JobOutput{
			Name:      item.Name,
			Digest:    item.Digest,
			Missing:   item.Missing,
			FileCount: clampInt32(item.FileCount),
			SizeBytes: item.Size,
		}
		for _, f := range item.Files {
			var mode uint32
			if f.Symlink == "" {
				mode = 0o644
				if f.Exec {
					mode = 0o755
				}
			}
			jo.Files = append(jo.Files, &apiv1.JobOutputFile{
				Path:      f.Path,
				Digest:    f.Digest,
				SizeBytes: f.Size,
				Mode:      mode,
				Symlink:   f.Symlink,
				Missing:   f.Missing,
			})
		}
		out.Outputs = append(out.Outputs, jo)
	}
	return out
}

func (a *rpcAPI) GetJob(ctx context.Context, req *connect.Request[apiv1.GetJobRequest]) (*connect.Response[apiv1.GetJobResponse], error) {
	s := a.s
	j, err := cistore.GetJob(ctx, s.db, req.Msg.Id, false)
	if isNotFound(err) || (err == nil && j.RunID == 0) {
		return nil, notFound("没有 job #%d", req.Msg.Id)
	}
	if err != nil {
		return nil, err
	}
	run, err := cistore.GetRun(ctx, s.db, j.RunID, false)
	if err != nil {
		return nil, err
	}
	repo, err := store.GetRepo(ctx, s.db, run.RepoID)
	if err != nil {
		return nil, err
	}
	siblings, err := cistore.RerunJobs(ctx, s.db, run.ID, j.Rerun, false)
	if err != nil {
		return nil, err
	}
	enriched, err := s.enrichAPIJobs(ctx, siblings)
	if err != nil {
		return nil, err
	}
	var apiJob *apiv1.Job
	for _, item := range enriched {
		if item.Id == j.ID {
			apiJob = item
			break
		}
	}
	if apiJob == nil {
		single, err := s.enrichAPIJobs(ctx, []*cistore.Job{j})
		if err != nil {
			return nil, err
		}
		apiJob = single[0]
	}
	attempts, err := s.jobAttempts(ctx, j)
	if err != nil {
		return nil, err
	}
	specBytes, err := json.MarshalIndent(j.Spec, "", "  ")
	if err != nil {
		return nil, err
	}
	resp := &apiv1.GetJobResponse{
		Job:      apiJob,
		Run:      toAPIRun(run, repo.FullName()),
		Attempts: attempts,
		SpecJson: string(specBytes),
	}
	if j.WaitReason == nil {
		q, err := cistore.QueueAhead(ctx, s.db, j)
		if err != nil {
			return nil, err
		}
		if q != nil {
			resp.Queue = &apiv1.QueuePosition{Ahead: clampInt32(q.Ahead), FirstRunId: q.FirstRunID}
		}
	}
	if run.JobPurged(j) && run.PurgedAt != nil {
		resp.PurgedAt = run.PurgedAt.Unix()
	}
	switch j.Kind {
	case workflow.JobKindPublish:
		if resp.Release, err = s.releaseInfoFor(ctx, j.ID); err != nil {
			return nil, err
		}
	default:
		for _, o := range j.Spec.Outputs {
			resp.DeclaredOutputs = append(resp.DeclaredOutputs, o.Name)
		}
		if s.cas != nil {
			outputs, err := s.JobOutputs(ctx, j)
			if err != nil {
				return nil, err
			}
			resp.Outputs = toAPIJobOutputs(outputs)
		}
	}
	return connect.NewResponse(resp), nil
}

func (a *rpcAPI) GetJobOutputDownloadURL(ctx context.Context, req *connect.Request[apiv1.GetJobOutputDownloadURLRequest]) (*connect.Response[apiv1.GetJobOutputDownloadURLResponse], error) {
	m := req.Msg
	if m.JobId <= 0 {
		return nil, invalid(errors.New("需要有效的 job_id"))
	}
	outputName := strings.TrimSpace(m.Output)
	filePath := strings.TrimSpace(m.Path)
	if outputName == "" || filePath == "" {
		return nil, invalid(errors.New("需要指定 output 和 path"))
	}
	if a.s.keys == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("未配置 CAS 签名密钥"))
	}
	if a.s.cas == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("未配置 CAS 存储"))
	}
	f, err := a.s.JobOutputFile(ctx, m.JobId, outputName, filePath)
	if errors.Is(err, ErrOutputGone) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if err != nil {
		return nil, err
	}
	filename := path.Base(f.Path)
	rawURL := a.s.keys.CASURL(auth.CASOpGet, f.Digest, OutputURLTTL) + "&filename=" + url.QueryEscape(filename)
	var exp int64
	if parsed, perr := url.Parse(rawURL); perr == nil {
		exp, _ = strconv.ParseInt(parsed.Query().Get("exp"), 10, 64)
	}
	if exp == 0 {
		exp = time.Now().Add(OutputURLTTL).Unix()
	}
	return connect.NewResponse(&apiv1.GetJobOutputDownloadURLResponse{
		Url:       rawURL,
		Digest:    f.Digest,
		Filename:  filename,
		SizeBytes: f.Size,
		ExpiresAt: exp,
	}), nil
}

func (a *rpcAPI) CancelRun(ctx context.Context, req *connect.Request[apiv1.CancelRunRequest]) (*connect.Response[apiv1.CancelRunResponse], error) {
	if err := a.s.CancelRun(ctx, req.Msg.Id, rpcActor(ctx)); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.CancelRunResponse{}), nil
}

// CancelRun 取消 run（用户操作）并记录审计日志。run 不存在时返回 NotFound。
func (s *Service) CancelRun(ctx context.Context, id int64, actor string) error {
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if err := s.engine.CancelRun(ctx, tx, id, store.CancelByUser); err != nil {
			return err
		}
		return store.Audit(ctx, tx, actor, "run.cancel", map[string]any{"run_id": id})
	})
	if isNotFound(err) {
		return notFound("没有 run #%d", id)
	}
	if err == nil {
		s.kickAll()
	}
	return err
}

// DispatchRequest 是一次手动触发（workflow_dispatch）。
type DispatchRequest struct {
	Repo     string // owner/name
	Workflow string // 文件名，可以省略 .yml
	Ref      string // 分支、tag 或完整的 ref；空表示默认分支
	Inputs   map[string]string
	// RequestID 用于幂等：同一个 RequestID 只创建一个 run。空时自动生成。
	RequestID string
	Actor     string
	Source    string // dashboard | cli
}

// Dispatch 手动触发 workflow_dispatch（CLI 和 Dashboard 共用），返回 run ID。
func (s *Service) Dispatch(ctx context.Context, req *DispatchRequest) (int64, error) {
	return s.planner.Dispatch(ctx, &planner.DispatchRequest{
		Repo: req.Repo, Workflow: req.Workflow, Ref: req.Ref, Inputs: req.Inputs, RequestID: req.RequestID,
		Actor: req.Actor, Source: req.Source,
	})
}

// DispatchWorkflows 解析仓库 repo 的 ref，列出其中的 workflow 及能否手动触发（Dashboard 和 CLI 共用）。
func (s *Service) DispatchWorkflows(ctx context.Context, repo, ref string) (*planner.DispatchTarget, error) {
	return s.planner.DispatchWorkflows(ctx, repo, ref)
}

func (a *rpcAPI) ListDispatchWorkflows(ctx context.Context, req *connect.Request[apiv1.ListDispatchWorkflowsRequest]) (*connect.Response[apiv1.ListDispatchWorkflowsResponse], error) {
	repo := strings.TrimSpace(req.Msg.Repo)
	if repo == "" {
		return nil, invalid(errors.New("需要指定仓库（owner/name）"))
	}
	target, err := a.s.DispatchWorkflows(ctx, repo, strings.TrimSpace(req.Msg.Ref))
	if err != nil {
		return nil, rpcError(connect.CodeFailedPrecondition, err)
	}
	resp := &apiv1.ListDispatchWorkflowsResponse{
		Repo:          target.Repo.FullName(),
		Ref:           target.Ref,
		Sha:           target.SHA,
		DefaultBranch: target.Repo.DefaultBranch,
	}
	for _, w := range target.Workflows {
		dw := &apiv1.DispatchWorkflow{
			File:         w.File,
			Name:         w.Name,
			Dispatchable: w.Dispatchable,
			ConfigError:  w.ConfigError,
		}
		for _, in := range w.Inputs {
			dw.Inputs = append(dw.Inputs, &apiv1.DispatchInput{
				Name:         in.Name,
				Description:  in.Description,
				Type:         in.Type,
				DefaultValue: in.Default,
				Required:     in.Required,
				Options:      in.Options,
			})
		}
		resp.Workflows = append(resp.Workflows, dw)
	}
	return connect.NewResponse(resp), nil
}

func (a *rpcAPI) Dispatch(ctx context.Context, req *connect.Request[apiv1.DispatchRequest]) (*connect.Response[apiv1.DispatchResponse], error) {
	m := req.Msg
	id, err := a.s.Dispatch(ctx, &DispatchRequest{
		Repo: m.Repo, Workflow: m.Workflow, Ref: m.Ref, Inputs: m.Inputs, RequestID: m.RequestId,
		Actor: rpcActor(ctx), Source: planner.SourceCLI,
	})
	if err != nil {
		return nil, rpcError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&apiv1.DispatchResponse{RunId: id}), nil
}

// RerunRun 为已结束的 run 创建新的 rerun（mode 为空等同于 failed），返回新的 rerun 序号。
// run 不存在时返回 NotFound，其他原因（例如 run 还没有结束）返回 FailedPrecondition，内部错误原样返回。
func (s *Service) RerunRun(ctx context.Context, runID int64, mode store.RerunMode, actor string, keepOnFailure bool) (int, error) {
	n, err := s.planner.Rerun(ctx, planner.RerunRequest{RunID: runID, Mode: mode, Actor: actor, KeepOnFailure: keepOnFailure})
	switch {
	case isNotFound(err):
		return 0, notFound("没有 run #%d", runID)
	case err != nil:
		return 0, rpcError(connect.CodeFailedPrecondition, err)
	}
	return n, nil
}

func (a *rpcAPI) RerunRun(ctx context.Context, req *connect.Request[apiv1.RerunRunRequest]) (*connect.Response[apiv1.RerunRunResponse], error) {
	n, err := a.s.RerunRun(ctx, req.Msg.Id, store.RerunMode(req.Msg.Mode), rpcActor(ctx), req.Msg.KeepOnFailure)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.RerunRunResponse{Rerun: clampInt32(n)}), nil
}

func (a *rpcAPI) RerunJob(ctx context.Context, req *connect.Request[apiv1.RerunJobRequest]) (*connect.Response[apiv1.RerunJobResponse], error) {
	_, n, err := a.s.RerunJob(ctx, req.Msg.JobId, rpcActor(ctx), req.Msg.KeepOnFailure)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.RerunJobResponse{Rerun: clampInt32(n)}), nil
}

// RerunJob 重跑一个 job 及其下游，返回 job 所属的 run 和新的 rerun 序号。
func (s *Service) RerunJob(ctx context.Context, jobID int64, actor string, keepOnFailure bool) (runID int64, rerun int, err error) {
	runID, err = s.jobRunID(ctx, jobID)
	if err != nil {
		return 0, 0, err
	}
	rerun, err = s.planner.Rerun(ctx, planner.RerunRequest{RunID: runID, Mode: store.RerunJob, JobID: jobID, Actor: actor, KeepOnFailure: keepOnFailure})
	if err != nil {
		return runID, 0, rpcError(connect.CodeFailedPrecondition, err)
	}
	return runID, rerun, nil
}

// jobRunID 返回 job 所属的 run。
func (s *Service) jobRunID(ctx context.Context, jobID int64) (int64, error) {
	var runID int64
	err := s.db.QueryRow(ctx, `SELECT run_id FROM jobs WHERE id=$1 AND run_id IS NOT NULL`, jobID).Scan(&runID)
	if isNotFound(err) {
		return 0, notFound("没有 job #%d", jobID)
	}
	return runID, err
}

func (a *rpcAPI) GetJobLog(ctx context.Context, req *connect.Request[apiv1.GetJobLogRequest]) (*connect.Response[apiv1.GetJobLogResponse], error) {
	l, err := a.s.JobLogTail(ctx, req.Msg.JobId, req.Msg.AttemptId, req.Msg.Offset, req.Msg.Tail)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.GetJobLogResponse{
		Data:             l.Data,
		NextOffset:       l.Next,
		Finished:         l.Finished,
		StartOffset:      l.Start,
		JobState:         l.State,
		JobTerminal:      l.Terminal,
		AttemptId:        l.Attempt,
		CurrentAttemptId: l.CurrentAttempt,
	}), nil
}

// LogChunk 是一次日志读取的结果。
type LogChunk struct {
	Data  []byte
	Start int64
	Next  int64
	// Finished 表示日志不会再增长（attempt 已结束且已读到末尾）。
	Finished bool
	// State 是 job 当前的状态，Terminal 表示已经结束（Dashboard 用它们判断是否需要刷新页面）。
	State    string
	Terminal bool
	// Attempt 是实际读取的 attempt（发布 job、还没有 attempt 时为 0）。
	Attempt int64
	// CurrentAttempt 是 job 当前的 attempt（没有时为 0）。attempt 自动重试后与 Attempt 不同。
	CurrentAttempt int64
}

// logSource 是一次日志读取的对象。
type logSource struct {
	job *cistore.Job
	// id 是 logstore 中的日志编号；0 表示还没有日志（job 还没有 attempt）。
	id int64
	// attempt 是读取的 attempt（发布 job 为 0）。
	attempt int64
	// ended 表示日志不会再增长：attempt 已有结果，或发布 job、没有 attempt 的 job 已到终态。
	ended bool
}

// resolveLog 找出 job 的日志。attemptID 为 0 时取当前 attempt；指定的 attempt 不属于这个 job 时返回 NotFound。
func (s *Service) resolveLog(ctx context.Context, jobID, attemptID int64) (*logSource, error) {
	j, err := cistore.GetJob(ctx, s.db, jobID, false)
	if isNotFound(err) {
		return nil, notFound("没有 job #%d", jobID)
	}
	if err != nil {
		return nil, err
	}
	src := &logSource{job: j}
	if !cistore.LogsPerAttempt(j.Kind) {
		// 发布 job 没有 attempt，日志按 job 保存
		if attemptID != 0 {
			return nil, notFound("job #%d 是发布 job，没有 attempt #%d", jobID, attemptID)
		}
		src.id, src.ended = j.LogID(), j.State.Terminal()
		return src, nil
	}
	if attemptID == 0 {
		if attemptID = j.LogID(); attemptID == 0 {
			src.ended = j.State.Terminal()
			return src, nil
		}
	}
	var outcome *string
	err = s.db.QueryRow(ctx, `SELECT outcome FROM attempts WHERE id=$1 AND job_id=$2`, attemptID, jobID).Scan(&outcome)
	if isNotFound(err) {
		return nil, notFound("job #%d 没有 attempt #%d", jobID, attemptID)
	}
	if err != nil {
		return nil, err
	}
	src.id, src.attempt, src.ended = attemptID, attemptID, outcome != nil
	return src, nil
}

// JobLog 从 offset 开始读取 job 的日志。attemptID 为 0 时读取当前 attempt。
// offset 为负数时返回 InvalidArgument；job 不存在、attempt 不属于这个 job 时返回 NotFound。
func (s *Service) JobLog(ctx context.Context, jobID, attemptID, offset int64) (*LogChunk, error) {
	return s.JobLogTail(ctx, jobID, attemptID, offset, false)
}

func (s *Service) JobLogTail(ctx context.Context, jobID, attemptID, offset int64, tail bool) (*LogChunk, error) {
	if offset < 0 {
		return nil, invalid(fmt.Errorf("offset 不能为负数：%d", offset))
	}
	src, err := s.resolveLog(ctx, jobID, attemptID)
	if err != nil {
		return nil, err
	}
	res := &LogChunk{State: string(src.job.State), Terminal: src.job.State.Terminal(), Attempt: src.attempt}
	if src.job.CurrentAttemptID != nil {
		res.CurrentAttempt = *src.job.CurrentAttemptID
	}
	if src.id == 0 {
		res.Finished = src.ended
		return res, nil
	}
	start := offset
	if tail && offset == 0 {
		size, err := s.logs.Size(src.id)
		if err != nil {
			return nil, err
		}
		if size > initialLogTailBytes {
			start = size - initialLogTailBytes
		}
	}
	res.Data, res.Next, err = s.logs.Read(src.id, start, logChunk)
	if err != nil {
		return nil, err
	}
	if start > offset && len(res.Data) > 0 {
		if nl := bytes.IndexByte(res.Data, '\n'); nl >= 0 && nl+1 < len(res.Data) {
			start += int64(nl + 1)
			res.Data = res.Data[nl+1:]
		} else {
			skip := 0
			for skip < len(res.Data) && skip < utf8.UTFMax && !utf8.RuneStart(res.Data[skip]) {
				skip++
			}
			if skip > 0 && skip < len(res.Data) {
				start += int64(skip)
				res.Data = res.Data[skip:]
			}
		}
	}
	res.Start = start
	res.Finished = src.ended && len(res.Data) == 0
	return res, nil
}

// LogFile 是一份完整的日志（下载用）。
type LogFile struct {
	io.ReadCloser
	Size int64
	// Attempt 是日志所属的 attempt（发布 job、还没有 attempt 时为 0）。
	Attempt int64
}

// OpenJobLog 打开 job 某个 attempt（0 为当前 attempt）的完整日志。错误与 JobLog 相同。
func (s *Service) OpenJobLog(ctx context.Context, jobID, attemptID int64) (*LogFile, error) {
	src, err := s.resolveLog(ctx, jobID, attemptID)
	if err != nil {
		return nil, err
	}
	if src.id == 0 {
		return &LogFile{ReadCloser: io.NopCloser(strings.NewReader(""))}, nil
	}
	rc, size, err := s.logs.Open(src.id)
	if err != nil {
		return nil, err
	}
	return &LogFile{ReadCloser: rc, Size: size, Attempt: src.attempt}, nil
}
