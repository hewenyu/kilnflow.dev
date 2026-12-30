// Package runnerapi 实现 Runner 使用的 RunnerService（PLAN #9.1）：注册与认证（PLAN #9.3）、
// 调度（Acquire，PLAN #14.1）、心跳、日志、CAS 预签名和结果提交。
package runnerapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1/runnerv1connect"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/gitcred"
	"github.com/hewenyu/kilnflow.dev/internal/server/logstore"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/repodir"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"

	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
)

const (
	// casURLTTL 是下发给 Runner 的 CAS 预签名 URL 的有效期。
	casURLTTL = time.Hour
	// maxPrepareUploadBlobs 是单次 PrepareUpload 允许查询的对象数上限。
	maxPrepareUploadBlobs = 1000
	// maxLogDecompressBytes 是单次 AppendLog zstd 解压允许的最大未压缩字节数，防止压缩炸弹。
	maxLogDecompressBytes = 4 << 20
	// errClassUpload 是结果不完整（上传的对象缺失或 manifest 无效）时 attempt 的错误分类，与 Runner 上报的相同。
	errClassUpload = "infra.upload"
	// errClassPreempted 是 Spot 实例收到云厂商抢占通知时 attempt 的错误分类。
	errClassPreempted = "infra.preempted"
)

// Config 是 RunnerService 需要的配置（由 server.Config 映射）。
type Config struct {
	// LeaseTTL 是 Runner 租约的有效期。
	LeaseTTL time.Duration
	// AcquireLongPoll 是 Acquire 长轮询的最长等待时间。
	AcquireLongPoll time.Duration
	// MasterKey 用于解密下发给 job 的 secret。
	MasterKey []byte
	// CASChunkSize 是下发给 Runner 的 CAS 分片上传单片字节上限，0 表示 cas.DefaultChunkSize。
	CASChunkSize int64
}

// Deps 是 Service 的依赖。
type Deps struct {
	DB *store.DB
	// GitHub 没有配置 GitHub App 时为 nil，此时不签发源码 token。
	GitHub *gh.Client
	// GitCred 是按操作签发源码 token 的登记；没有配置 GitHub App 时为 nil。
	GitCred *gitcred.Registry
	CAS     cas.Store
	// Keys 签名 CAS URL 与 Runner access token。
	Keys *auth.Keys
	Logs *logstore.Store
	// Engine 在 Complete 时结束 attempt，并读取上游输出的 manifest。
	Engine *engine.Engine
	// Scheduler 是 CI 调度核心的原子领取入口：Acquire 经它选 job 并领取（PLAN #32）。
	Scheduler *scheduler.Reserver
	// Hub 用于 Acquire 的长轮询，以及状态变化后唤醒各组件。
	Hub *notify.Hub
	Log *slog.Logger
}

// Service 实现 RunnerService（PLAN #9.1）。
type Service struct {
	cfg Config
	db  *store.DB
	gh  *gh.Client
	// gitcred 没有配置 GitHub App 时为 nil。
	gitcred *gitcred.Registry
	cas     cas.Store
	keys    *auth.Keys
	logs    *logstore.Store
	engine  *engine.Engine
	sched   *scheduler.Reserver
	hub     *notify.Hub
	log     *slog.Logger
}

var _ runnerv1connect.RunnerServiceHandler = (*Service)(nil)

// New 返回 RunnerService 的实现。
func New(cfg Config, d Deps) *Service {
	return &Service{
		cfg: cfg, db: d.DB, gh: d.GitHub, gitcred: d.GitCred, cas: d.CAS, keys: d.Keys, logs: d.Logs,
		engine: d.Engine, sched: d.Scheduler, hub: d.Hub, log: d.Log,
	}
}

// Acquire 长轮询领取 job：领取即 running（PLAN #14.1）；同一个 request_id 重试时返回已经分配的那批 job。
func (s *Service) Acquire(ctx context.Context, req *connect.Request[runnerv1.AcquireRequest]) (*connect.Response[runnerv1.AcquireResponse], error) {
	id, err := s.authorize(ctx, req)
	if err != nil {
		return nil, err
	}
	resp, err := s.acquire(ctx, id, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// lockAttemptRuns 在锁 attempt 的 job 之前按加锁顺序锁住 job 所在的 run（cistore.LockRuns），返回已锁定的 run ID。
// attempt 不存在时什么都不做，由 attemptJob 返回 STALE_EPOCH。
func lockAttemptRuns(ctx context.Context, tx pgx.Tx, ref *runnerv1.AttemptRef) ([]int64, error) {
	ids, err := store.QueryIDs(ctx, tx, `SELECT job_id FROM attempts WHERE id=$1`, ref.GetAttemptId())
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	return cistore.LockRunsOfJob(ctx, tx, ids[0])
}

// attemptJob 校验 (attempt_id, epoch)：必须属于这个 Runner、epoch 是当前值、job 仍在运行。
// 已删除的 Runner 的 attempt 的 runner_id 为 NULL（按 0 读取），不属于任何 Runner。
func (s *Service) attemptJob(ctx context.Context, q store.Querier, runnerID int64, ref *runnerv1.AttemptRef, lock bool) (*cistore.Job, error) {
	if ref == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("缺少 AttemptRef"))
	}
	var jobID, epoch, owner int64
	err := q.QueryRow(ctx, `SELECT job_id, epoch, coalesce(runner_id, 0) FROM attempts WHERE id=$1`, ref.AttemptId).Scan(&jobID, &epoch, &owner)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (owner != runnerID || epoch != ref.Epoch)) {
		return nil, rpcerr.StaleEpoch()
	}
	if err != nil {
		return nil, err
	}
	j, err := cistore.GetJob(ctx, q, jobID, lock)
	if err != nil {
		return nil, err
	}
	if j.Epoch != ref.Epoch || j.State != store.JobRunning {
		return nil, rpcerr.StaleEpoch()
	}
	return j, nil
}

// credentialJob 是下发凭据、secret 之前校验过的 job：attempt 属于调用的 Runner、epoch 是当前值、job 仍在运行，
// environment（如果有）仍存在且 ref 策略允许这个 run 的 ref。
type credentialJob struct {
	job  *cistore.Job
	run  *cistore.Run
	repo *store.Repo
	// env 是 job 的 environment；没有时为 nil。
	env *store.Environment
}

// credentialJob 校验 attempt 并重新检查 environment 的授权（FetchCredentials、FetchSecrets、IssueGitToken 共用）。
func (s *Service) credentialJob(ctx context.Context, runnerID int64, ref *runnerv1.AttemptRef) (*credentialJob, error) {
	j, err := s.attemptJob(ctx, s.db, runnerID, ref, false)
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
	c := &credentialJob{job: j, run: run, repo: repo}
	// 排队或执行期间管理员可能已删除 environment 或收紧 ref 策略。
	// 发放任何凭据前重新校验，不能沿用规划时的授权或回退到其他作用域的同名 secret。
	if name := j.Spec.Environment; name != "" {
		c.env, err = store.LookupEnvironment(ctx, s.db, repo.ID, name)
		if err != nil {
			return nil, err
		}
		if c.env == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("environment %s 不存在，不发放凭据", name))
		}
		if !c.env.RefAllowed(run.Ref) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("environment %s 的 ref 策略不允许 %s，不发放凭据", c.env.Name, run.Ref))
		}
	}
	return c, nil
}

// secrets 返回 job 引用的 secret（environment 级覆盖仓库级，仓库级覆盖账号级）。
func (s *Service) secrets(ctx context.Context, c *credentialJob) (map[string]string, error) {
	return store.SecretsFor(ctx, s.db, s.cfg.MasterKey, c.repo, c.env, c.job.Spec.Secrets)
}

// dependency 查找 job 的 repositories 中的仓库 name：必须与任务仓库 repo 在同一个 installation 下。不在 Kiln 中时只定向读取
// 这一个仓库。暂时的故障（GitHub、数据库）让 Runner 重试（Unavailable），不在授权范围内时拒绝。
func (s *Service) dependency(ctx context.Context, repo *store.Repo, name string) (*store.Repo, error) {
	r, err := repodir.Lookup(ctx, s.db, s.gh, repo.InstallationID, name)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("查找仓库 %s：%w", name, err))
	}
	if r == nil || r.InstallationID != repo.InstallationID {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("仓库 %s 不在同一个 installation 下", name))
	}
	return r, nil
}

// FetchCredentials 已停用：新版 Runner 使用 FetchSecrets 与 IssueGitToken（保留 RPC 以兼容 proto）。
func (s *Service) FetchCredentials(context.Context, *connect.Request[runnerv1.FetchCredentialsRequest]) (*connect.Response[runnerv1.FetchCredentialsResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("FetchCredentials 已停用"))
}

// FetchSecrets 下发 job 引用的 secret（校验与 credentialJob 相同且要求租约未过期），不签发任何 token。
func (s *Service) FetchSecrets(ctx context.Context, req *connect.Request[runnerv1.FetchSecretsRequest]) (*connect.Response[runnerv1.FetchSecretsResponse], error) {
	id, err := s.authorize(ctx, req)
	if err != nil {
		return nil, err
	}
	c, err := s.credentialJob(ctx, id, req.Msg.Ref)
	if err != nil {
		return nil, err
	}
	if err := leasedAttempt(ctx, s.db, id, req.Msg.Ref); err != nil {
		return nil, err
	}
	secrets, err := s.secrets(ctx, c)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&runnerv1.FetchSecretsResponse{Secrets: secrets}), nil
}

// Heartbeat 续租 attempt 的租约并记录当前 step，返回是否已请求取消。
func (s *Service) Heartbeat(ctx context.Context, req *connect.Request[runnerv1.HeartbeatRequest]) (*connect.Response[runnerv1.HeartbeatResponse], error) {
	id, err := s.authorize(ctx, req)
	if err != nil {
		return nil, err
	}
	ref := req.Msg.Ref
	if ref == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("缺少 AttemptRef"))
	}
	// 旧版 Runner 不上报进度（nil）：保留原值（NULL），Dashboard 显示"进度暂不可用"
	var prog *string
	if p := req.Msg.Progress; p != nil {
		raw, err := json.Marshal(progressFromProto(p, req.Msg.CurrentStep, time.Now()))
		if err != nil {
			return nil, err
		}
		str := string(raw)
		prog = &str
	}
	var cancel bool
	var exp time.Time
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		var attUpdated bool
		err := tx.QueryRow(ctx, `WITH att AS (
				SELECT job_id FROM attempts
				WHERE id=$1 AND epoch=$2 AND runner_id=$3
				  AND ($6::jsonb IS NULL OR outcome IS NULL)
			),
			upd_job AS (
				UPDATE jobs j
				SET lease_expires_at=now()+make_interval(secs => $4),
				    started_step=j.started_step OR $5
				FROM att
				WHERE j.id=att.job_id AND j.current_attempt_id=$1 AND j.epoch=$2 AND j.state='running'
				RETURNING j.cancel_requested, j.lease_expires_at
			),
			upd_att AS (
				UPDATE attempts a
				SET progress=$6::jsonb
				FROM upd_job
				WHERE $6::jsonb IS NOT NULL
				  AND a.id=$1 AND a.epoch=$2 AND a.runner_id=$3 AND a.outcome IS NULL
				RETURNING 1
			),
			upd_runner AS (
				UPDATE runners
				SET last_seen_at=now()
				WHERE id=$3
				  AND EXISTS (SELECT 1 FROM upd_job)
				  AND ($6::jsonb IS NULL OR EXISTS (SELECT 1 FROM upd_att))
			)
			SELECT cancel_requested, lease_expires_at,
			       ($6::jsonb IS NULL OR EXISTS (SELECT 1 FROM upd_att))
			FROM upd_job`,
			ref.AttemptId, ref.Epoch, id, s.cfg.LeaseTTL.Seconds(), req.Msg.CurrentStep >= 0, prog,
		).Scan(&cancel, &exp, &attUpdated)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !attUpdated) {
			return rpcerr.StaleEpoch()
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&runnerv1.HeartbeatResponse{CancelRequested: cancel, LeaseExpiresAt: exp.Unix()}), nil
}

// AppendLog 追加 attempt 的日志（按 offset 去重，重传是幂等的）。
func (s *Service) AppendLog(ctx context.Context, req *connect.Request[runnerv1.AppendLogRequest]) (*connect.Response[runnerv1.AppendLogResponse], error) {
	id, err := s.authorize(ctx, req)
	if err != nil {
		return nil, err
	}
	ref := req.Msg.Ref
	if req.Msg.Offset < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("无效的 offset %d", req.Msg.Offset))
	}
	compression := req.Msg.GetCompression()
	if compression != "" && compression != cas.EncodingZstd {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("不支持的日志压缩格式 %q", compression))
	}
	// 日志要求 attempt 属于这个 Runner、没有被 Server 判为失联，且所属 job 未被保留策略清理；
	// 重跑已清理 run 时新 job 的 created_at >= r.purged_at，正常放行。
	var owner int64
	var errClass string
	var purged bool
	err = s.db.QueryRow(ctx, `SELECT coalesce(a.runner_id, 0), coalesce(a.error_class, ''), (r.purged_at IS NOT NULL AND j.created_at < r.purged_at)
		FROM attempts a JOIN jobs j ON j.id=a.job_id LEFT JOIN runs r ON r.id=j.run_id
		WHERE a.id=$1 AND a.epoch=$2`,
		ref.GetAttemptId(), ref.GetEpoch()).Scan(&owner, &errClass, &purged)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (owner != id || errClass == engine.ErrClassLost || purged)) {
		return nil, rpcerr.StaleEpoch()
	}
	if err != nil {
		return nil, err
	}
	data := req.Msg.Data
	if compression == cas.EncodingZstd {
		data, err = cas.DecompressZstd(req.Msg.Data, maxLogDecompressBytes)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("解压日志失败：%w", err))
		}
	}
	n, err := s.logs.Append(ref.AttemptId, req.Msg.Offset, data)
	if errors.Is(err, logstore.ErrBadOffset) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if err != nil {
		// 存储故障（磁盘满、权限等）：作为内部错误记录日志，Runner 稍后重传
		return nil, fmt.Errorf("写入日志：%w", err)
	}
	return connect.NewResponse(&runnerv1.AppendLogResponse{Committed: n}), nil
}

func (s *Service) chunkSize() int64 {
	if s.cfg.CASChunkSize <= 0 {
		return cas.DefaultChunkSize
	}
	return min(s.cfg.CASChunkSize, cas.MaxChunkSize)
}

// PrepareUpload 返回 CAS 中还没有的对象的上传地址（预签名 URL）；已有的对象校准大小并刷新引用时间（last_ref_at）。
func (s *Service) PrepareUpload(ctx context.Context, req *connect.Request[runnerv1.PrepareUploadRequest]) (*connect.Response[runnerv1.PrepareUploadResponse], error) {
	id, err := s.authorize(ctx, req)
	if err != nil {
		return nil, err
	}
	if _, err := s.attemptJob(ctx, s.db, id, req.Msg.Ref, false); err != nil {
		return nil, err
	}
	if len(req.Msg.Blobs) > maxPrepareUploadBlobs {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("单次 PrepareUpload 最多 %d 个对象，收到 %d 个", maxPrepareUploadBlobs, len(req.Msg.Blobs)))
	}
	hitSizes := make(map[string]int64)
	for _, b := range req.Msg.Blobs {
		if !cas.ValidDigest(b.Digest) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("无效的 digest %q", b.Digest))
		}
		if b.Size < 0 || b.Size > cas.MaxObjectSize {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("对象 %s 的大小无效：%d", b.Digest, b.Size))
		}
		size, err := s.cas.Size(ctx, b.Digest)
		if err != nil && !errors.Is(err, cas.ErrNotFound) {
			return nil, err
		}
		if err == nil {
			if b.Size > 0 && b.Size != size {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("对象 %s 声明大小 %d 与实际大小 %d 不符", b.Digest, b.Size, size))
			}
			hitSizes[b.Digest] = size
		}
	}
	refreshed := make(map[string]bool, len(hitSizes))
	if len(hitSizes) > 0 {
		// 按 digest 排序后单条批量刷新，避免并发互锁；只有刷新到 blobs 记录才算已存在（PLAN #10.4）。
		digests := slices.Sorted(maps.Keys(hitSizes))
		sizes := make([]int64, len(digests))
		for i, d := range digests {
			sizes[i] = hitSizes[d]
		}
		rows, err := s.db.Query(ctx, `WITH locked AS (
				SELECT b.digest, u.s
				FROM unnest($1::text[], $2::bigint[]) AS u(d, s)
				JOIN blobs b ON b.digest=u.d
				ORDER BY b.digest
				FOR UPDATE OF b
			)
			UPDATE blobs b SET size=l.s, last_ref_at=now()
			FROM locked l
			WHERE b.digest=l.digest
			RETURNING b.digest`, digests, sizes)
		if err != nil {
			return nil, err
		}
		updated, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		for _, d := range updated {
			refreshed[d] = true
		}
	}
	resp := &runnerv1.PrepareUploadResponse{ChunkSize: s.chunkSize(), SupportsZstd: true}
	for _, b := range req.Msg.Blobs {
		if refreshed[b.Digest] {
			continue
		}
		resp.Uploads = append(resp.Uploads, &runnerv1.UploadTarget{Digest: b.Digest, Url: s.keys.CASURL(auth.CASOpPut, b.Digest, casURLTTL)})
	}
	return connect.NewResponse(resp), nil
}

// PrepareDownload 返回 CAS 对象的下载地址（预签名 URL），仅允许当前 job 的上游输出 manifest 及其引用的文件对象。
func (s *Service) PrepareDownload(ctx context.Context, req *connect.Request[runnerv1.PrepareDownloadRequest]) (*connect.Response[runnerv1.PrepareDownloadResponse], error) {
	id, err := s.authorize(ctx, req)
	if err != nil {
		return nil, err
	}
	j, err := s.attemptJob(ctx, s.db, id, req.Msg.Ref, false)
	if err != nil {
		return nil, err
	}
	for _, d := range req.Msg.Digests {
		if !cas.ValidDigest(d) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("无效的 digest %q", d))
		}
	}
	allowed, err := s.allowedDownloadDigests(ctx, j)
	if err != nil {
		return nil, err
	}
	resp := &runnerv1.PrepareDownloadResponse{}
	for _, d := range req.Msg.Digests {
		if !allowed[d] {
			return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("对象 %s 不属于当前任务的输入", d))
		}
		has, err := s.cas.Has(ctx, d)
		if err != nil {
			return nil, err
		}
		if !has {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("对象 %s 不存在", d))
		}
		resp.Downloads = append(resp.Downloads, &runnerv1.UploadTarget{Digest: d, Url: s.keys.CASURL(auth.CASOpGet, d, casURLTTL)})
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) allowedDownloadDigests(ctx context.Context, j *cistore.Job) (map[string]bool, error) {
	allowed := make(map[string]bool)
	for _, f := range j.Spec.Fetch {
		var rm *string
		err := s.db.QueryRow(ctx, `SELECT result_manifest FROM jobs WHERE run_id=$1 AND rerun=$2 AND job_key=$3`,
			j.RunID, j.Rerun, f.JobKey).Scan(&rm)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && rm == nil) {
			continue
		}
		if err != nil {
			return nil, err
		}
		od, err := s.engine.OutputManifest(ctx, *rm, f.Output)
		if _, ok := errors.AsType[*engine.NoSuchOutputError](err); ok || errors.Is(err, cas.ErrNotFound) || errors.Is(err, cas.ErrInvalidObject) {
			continue
		}
		if err != nil {
			return nil, err
		}
		allowed[od] = true
		var om cas.OutputManifest
		if err := cas.ReadJSON(ctx, s.cas, od, &om); err != nil {
			if errors.Is(err, cas.ErrNotFound) || errors.Is(err, cas.ErrInvalidObject) {
				continue
			}
			return nil, err
		}
		for _, fe := range om.Files {
			if fe.Symlink == "" && cas.ValidDigest(fe.Digest) {
				allowed[fe.Digest] = true
			}
		}
	}
	return allowed, nil
}

// Complete 提交 attempt 的结果；(attempt_id, epoch) 不是当前值时返回 STALE_EPOCH，保证结果只提交一次。
func (s *Service) Complete(ctx context.Context, req *connect.Request[runnerv1.CompleteRequest]) (*connect.Response[runnerv1.CompleteResponse], error) {
	id, err := s.authorize(ctx, req)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	res := engine.AttemptResult{
		Outcome:         outcomeFromProto(m.Outcome),
		ErrClass:        m.ErrorClass,
		ExitCode:        int(m.ExitCode),
		Message:         m.Message,
		Manifest:        m.ResultManifestDigest,
		PrepareMS:       max(m.PrepareMs, 0),
		StepMS:          max(m.StepMs, 0),
		UploadMS:        max(m.UploadMs, 0),
		PeakMemoryBytes: max(m.PeakMemoryBytes, 0),
		OOMKilled:       m.OomKilled,
		CacheHits:       maps.Clone(m.CacheHits),
	}
	if res.Outcome == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("缺少 outcome"))
	}
	// 先确认 attempt 属于这台 Runner、epoch 是当前值、job 仍在运行：结果校验要读 CAS 中的 manifest，
	// 不属于自己的、已经被取代的 attempt 不该去读存储，也不该因为存储故障被当成本次的结果问题
	if _, err := s.attemptJob(ctx, s.db, id, m.Ref, false); err != nil {
		return nil, err
	}
	var verifiedBlobs []blobRef
	if res.Outcome == store.OutcomeSucceeded {
		refs, err := s.verifyResult(ctx, m.ResultManifestDigest)
		if err != nil {
			// 结果不完整：按 infra.upload 处理
			res.Outcome, res.ErrClass, res.Message = store.OutcomeInfraError, errClassUpload, err.Error()
		} else {
			verifiedBlobs = refs
		}
	}
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		runs, err := lockAttemptRuns(ctx, tx, m.Ref)
		if err != nil {
			return err
		}
		j, err := s.attemptJob(ctx, tx, id, m.Ref, true)
		if err != nil {
			return err
		}
		if res.Outcome == store.OutcomeSucceeded && len(verifiedBlobs) > 0 {
			digests := make([]string, len(verifiedBlobs))
			sizes := make([]int64, len(verifiedBlobs))
			for i, b := range verifiedBlobs {
				digests[i], sizes[i] = b.digest, b.size
			}
			if _, err := tx.Exec(ctx, `INSERT INTO blobs (digest, size, last_ref_at)
				SELECT d, s, now() FROM unnest($1::text[], $2::bigint[]) AS u(d, s)
				ON CONFLICT (digest) DO UPDATE SET size=EXCLUDED.size, last_ref_at=now()`,
				digests, sizes); err != nil {
				return fmt.Errorf("刷新产物引用时间：%w", err)
			}
		}
		if err := s.engine.FinishAttempt(ctx, tx, j, res, runs); err != nil {
			return err
		}
		isPreempted := res.ErrClass == errClassPreempted
		if _, err := tx.Exec(ctx, `UPDATE cloud_instances ci
			SET jobs_executed=ci.jobs_executed+1,
				termination_reason=CASE
					WHEN $2::boolean AND ci.state NOT IN ('terminated', 'failed') THEN 'preempted'
					ELSE ci.termination_reason
				END
			FROM ci_runners c
			WHERE c.runner_id=$1 AND c.ephemeral=true AND c.cloud_instance_id=ci.id`,
			id, isPreempted); err != nil {
			return err
		}
		if isPreempted {
			if _, err := tx.Exec(ctx, `UPDATE runners r SET drain=true
				FROM ci_runners c WHERE r.id=$1 AND c.runner_id=r.id AND c.ephemeral=true`, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.engine.AttemptEnded(ctx, m.Ref.AttemptId)
	s.hub.All()
	return connect.NewResponse(&runnerv1.CompleteResponse{}), nil
}

// Retire 接受弹性临时 Runner 的优雅退役请求：将 Runner 设为 drain，将关联云实例推进至 draining 并唤醒弹性伸缩控制器。
func (s *Service) Retire(ctx context.Context, req *connect.Request[runnerv1.RetireRequest]) (*connect.Response[runnerv1.RetireResponse], error) {
	id, err := s.authorize(ctx, req)
	if err != nil {
		return nil, err
	}
	reason := normalizeRetireReason(req.Msg.GetReason())
	if err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE runners SET drain=true, last_seen_at=now() WHERE id=$1`, id); err != nil {
			return err
		}
		var cloudInstanceID *int64
		err := tx.QueryRow(ctx, `SELECT cloud_instance_id FROM ci_runners WHERE runner_id=$1`, id).Scan(&cloudInstanceID)
		if errors.Is(err, pgx.ErrNoRows) || cloudInstanceID == nil {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE cloud_instances
			SET state='draining',
				termination_reason=CASE
					WHEN termination_reason='preempted' THEN termination_reason
					WHEN $2='preempted' OR termination_reason='' THEN $2
					ELSE termination_reason
				END
			WHERE id=$1 AND state IN ('creating', 'booting', 'online', 'draining')`,
			*cloudInstanceID, reason)
		return err
	}); err != nil {
		return nil, err
	}
	s.log.Info("临时 Runner 请求退役", "runner_id", id, "reason", reason)
	s.hub.All()
	return connect.NewResponse(&runnerv1.RetireResponse{Accepted: true}), nil
}

func normalizeRetireReason(raw string) string {
	switch r := strings.TrimSpace(strings.ToLower(raw)); r {
	case "idle", "first_idle", "preempted", "max_lifetime":
		return r
	default:
		return "idle"
	}
}

const maxManifestSymlinkHops = 40

type blobRef struct {
	digest string
	size   int64
}

// verifyResult 纯只读检查结果 manifest 的路径/符号链接边界与引用对象完整性和大小（PLAN #10.2），返回按 digest 排序去重后的对象列表。
func (s *Service) verifyResult(ctx context.Context, digest string) ([]blobRef, error) {
	if !cas.ValidDigest(digest) {
		return nil, fmt.Errorf("结果 manifest 的 digest 无效：%q", digest)
	}
	var rm cas.ResultManifest
	if err := cas.ReadJSON(ctx, s.cas, digest, &rm); err != nil {
		return nil, fmt.Errorf("读取结果 manifest：%w", err)
	}
	if rm.Schema != cas.ResultSchema {
		return nil, fmt.Errorf("结果 manifest 的 schema 不正确：%s", rm.Schema)
	}
	rmSize, err := s.cas.Size(ctx, digest)
	if err != nil {
		return nil, fmt.Errorf("读取结果 manifest：%w", err)
	}
	byDigest := map[string]int64{digest: rmSize}
	for name, od := range rm.Outputs {
		if !cas.ValidDigest(od) {
			return nil, fmt.Errorf("输出 %s 的 manifest digest 无效：%q", name, od)
		}
		var om cas.OutputManifest
		if err := cas.ReadJSON(ctx, s.cas, od, &om); err != nil {
			return nil, fmt.Errorf("输出 %s 的 manifest：%w", name, err)
		}
		if om.Schema != cas.OutputSchema {
			return nil, fmt.Errorf("输出 %s 的 manifest schema 不正确：%s", name, om.Schema)
		}
		if err := verifyOutputEntries(name, om.Files); err != nil {
			return nil, err
		}
		odSize, err := s.cas.Size(ctx, od)
		if err != nil {
			return nil, fmt.Errorf("输出 %s 的 manifest：%w", name, err)
		}
		byDigest[od] = odSize
		for _, f := range om.Files {
			if f.Symlink != "" {
				continue
			}
			actualSize, err := s.cas.Size(ctx, f.Digest)
			if errors.Is(err, cas.ErrNotFound) {
				return nil, fmt.Errorf("输出 %s 的文件 %s（%s）没有上传", name, f.Path, f.Digest)
			}
			if err != nil {
				return nil, err
			}
			if actualSize != f.Size {
				return nil, fmt.Errorf("输出 %s 的文件 %s 大小不符（声明 %d，实际 %d）", name, f.Path, f.Size, actualSize)
			}
			byDigest[f.Digest] = actualSize
		}
	}
	refs := make([]blobRef, 0, len(byDigest))
	for d, sz := range byDigest {
		refs = append(refs, blobRef{digest: d, size: sz})
	}
	slices.SortFunc(refs, func(a, b blobRef) int { return cmp.Compare(a.digest, b.digest) })
	return refs, nil
}

func verifyOutputEntries(output string, files []cas.FileEntry) error {
	seen := make(map[string]bool, len(files))
	symlinks := make(map[string]string)
	for _, f := range files {
		if !validManifestPath(f.Path) {
			return fmt.Errorf("输出 %s 的文件路径无效：%q", output, f.Path)
		}
		if seen[f.Path] {
			return fmt.Errorf("输出 %s 存在重复文件路径：%q", output, f.Path)
		}
		seen[f.Path] = true
		if f.Symlink != "" {
			if f.Digest != "" || f.Size != 0 {
				return fmt.Errorf("输出 %s 的符号链接 %q 不能携带 digest 或 size", output, f.Path)
			}
			symlinks[f.Path] = f.Symlink
			continue
		}
		if !cas.ValidDigest(f.Digest) {
			return fmt.Errorf("输出 %s 的文件 %q digest 无效：%q", output, f.Path, f.Digest)
		}
		if f.Size < 0 {
			return fmt.Errorf("输出 %s 的文件 %q 大小无效：%d", output, f.Path, f.Size)
		}
	}
	for _, f := range files {
		for dir := path.Dir(f.Path); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if seen[dir] {
				return fmt.Errorf("输出 %s 的路径 %q 与上层条目 %q 冲突", output, f.Path, dir)
			}
		}
	}
	for linkPath, target := range symlinks {
		if !manifestSymlinkWithinRoot(linkPath, target, symlinks) {
			return fmt.Errorf("输出 %s 的符号链接 %q 目标越界或循环：%q", output, linkPath, target)
		}
	}
	return nil
}

func validManifestPath(p string) bool {
	if p == "" || strings.ContainsAny(p, "\\\x00") || strings.HasPrefix(p, "/") {
		return false
	}
	if path.Clean(p) != p || p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return false
	}
	if hasDrivePrefix(p) {
		return false
	}
	return filepath.IsLocal(filepath.FromSlash(p))
}

func hasDrivePrefix(p string) bool {
	return len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z'))
}

func manifestSymlinkWithinRoot(linkPath, target string, symlinks map[string]string) bool {
	if target == "" || strings.ContainsAny(target, "\\\x00") || strings.HasPrefix(target, "/") || hasDrivePrefix(target) {
		return false
	}
	var cur []string
	if dir := path.Dir(linkPath); dir != "." {
		cur = strings.Split(dir, "/")
	}
	pending := splitPOSIXPath(target)
	hops := 0
	for len(pending) > 0 {
		comp := pending[0]
		pending = pending[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			if len(cur) == 0 {
				return false
			}
			cur = cur[:len(cur)-1]
			continue
		}
		cur = append(cur, comp)
		joined := strings.Join(cur, "/")
		if nextTarget, ok := symlinks[joined]; ok {
			hops++
			if hops > maxManifestSymlinkHops {
				return false
			}
			if nextTarget == "" || strings.ContainsAny(nextTarget, "\\\x00") || strings.HasPrefix(nextTarget, "/") || hasDrivePrefix(nextTarget) {
				return false
			}
			cur = cur[:len(cur)-1]
			pending = append(splitPOSIXPath(nextTarget), pending...)
		}
	}
	return true
}

func splitPOSIXPath(p string) []string {
	var out []string
	for part := range strings.SplitSeq(p, "/") {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// outcomeFromProto 把 Runner 上报的结果转换为 attempts.outcome 的取值；未知值返回空字符串。
func outcomeFromProto(o runnerv1.Outcome) store.Outcome {
	switch o {
	case runnerv1.Outcome_OUTCOME_SUCCEEDED:
		return store.OutcomeSucceeded
	case runnerv1.Outcome_OUTCOME_FAILED:
		return store.OutcomeFailed
	case runnerv1.Outcome_OUTCOME_INFRA_ERROR:
		return store.OutcomeInfraError
	case runnerv1.Outcome_OUTCOME_CANCELLED:
		return store.OutcomeCancelled
	case runnerv1.Outcome_OUTCOME_TIMED_OUT:
		return store.OutcomeTimedOut
	}
	return ""
}
