package scheduler

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cicheck"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// Config 是 Reserver 的配置。
type Config struct {
	// LeaseTTL 是 Native Runner 租约的有效期。
	LeaseTTL time.Duration
}

// Deps 是 Reserver 的依赖。
type Deps struct {
	DB *store.DB
	// Engine 把无法准备的 job 置为失败。
	Engine *engine.Engine
	// Outbox 在领取时写入 Check Run 同步记录。
	Outbox *outbox.Writer
	Log    *slog.Logger
}

// Reserver 是原子领取入口。调用方在事务提交后负责唤醒（notify.Hub.All）。
type Reserver struct {
	cfg    Config
	db     *store.DB
	engine *engine.Engine
	outbox *outbox.Writer
	log    *slog.Logger
}

// New 返回 Reserver。
func New(cfg Config, d Deps) *Reserver {
	return &Reserver{cfg: cfg, db: d.DB, engine: d.Engine, outbox: d.Outbox, log: d.Log}
}

var (
	// ErrDrained 表示领取时 Native Runner 已被暂停接单。
	ErrDrained = errors.New("runner 已暂停接单")
	// ErrRevoked 表示领取时 Native Runner 已被吊销或删除。
	ErrRevoked = errors.New("runner 已被吊销或不存在")
)

// NativeReport 是 Native Runner 在这次领取中上报的状态（覆盖数据库中记录的）。
type NativeReport struct {
	Platforms, Executors []string
	Cap                  *store.RunnerCapacity
	LegacyFree           *store.Resources
	// Running 是 Runner 上报的正在执行的 job 数。
	Running int
}

// NativeTrigger 是 Native Runner 的一次领取（长轮询中的一页）。
type NativeTrigger struct {
	// Runner 是 Runner 的身份和数据库中记录的能力（ID、Name、Pool、Drain、Platforms、Executors）。
	Runner NativeRunner
	// Report 是这次上报的状态；nil 表示没有上报，用数据库中记录的。
	Report *NativeReport
	// RequestID 是领取的幂等键：同一个 request_id 已经领取过时返回那批 job。
	RequestID string
	MaxJobs   int
}

func (t *NativeTrigger) platforms() ([]string, []string) {
	if t.Report != nil {
		return t.Report.Platforms, t.Report.Executors
	}
	return t.Runner.Platforms, t.Runner.Executors
}

// Cursor 是分页考察候选 job 时上一页最后一个 job 在排队顺序中的位置（cistore.QueueKey，PLAN #14.2）。一页的候选全部因为
// 资源、配额等原因领不了时，从它之后继续考察下一页，后面能执行的 job 不会被前面的饿死。
type Cursor = cistore.QueueKey

// CandidateLimit 是一次领取（一个事务）最多考察的候选 job 数，即一页。
const CandidateLimit = 300

func candPageSQL(n int) string {
	return fmt.Sprintf(` AND ($%d::int IS NULL OR %s) ORDER BY %s LIMIT $%d FOR UPDATE SKIP LOCKED`,
		n, cistore.QueueAfterSQL(n), cistore.QueueOrderSQL, n+cistore.QueueKeyArgs)
}

func pageArgs(c *Cursor, limit int) []any {
	if c == nil {
		return append(make([]any, cistore.QueueKeyArgs), limit)
	}
	return append(c.Args(), limit)
}

func nextCursor(cands []*cistore.Job, limit int) *Cursor {
	if len(cands) < limit {
		return nil
	}
	k, ok := cands[len(cands)-1].QueueKey()
	if !ok {
		return nil
	}
	return &k
}

// candidateFilter 是候选 job 的预过滤（$1–$8 来自 filterArgs）：pool 和 executor/平台的配对、能力在 SQL 中过滤，避免领不了的
// job 占满候选窗口。它是核心判断 accepts.mismatch 的超集（I7）。state='pending' 写成字面量而不是参数：部分索引 jobs_pending
// 依赖字面量才能命中。
const candidateFilter = `state='pending' AND kind='normal' AND platform = ANY($1) AND executor_kind = ANY($2)
	AND coalesce(spec->>'pool', '') IN ('', $3)
	AND ((executor_kind='host' AND platform=$4) OR (executor_kind='oci' AND platform LIKE 'linux/%') OR executor_kind NOT IN ('host','oci'))
	AND (coalesce(spec->>'buildkit_image', '') = '' OR $5::boolean)
	AND (spec->'signing' IS NULL OR $6::boolean)
	AND (NOT effects OR $7::boolean)
	AND (spec->'msvc' IS NULL OR $8::boolean)`

// exclusiveFilter 与 RequirementsOf 的 Exclusive 判定保持一致。
const exclusiveFilter = `j.executor_kind='host' AND (jsonb_array_length(coalesce(j.spec->'secrets','[]'))>0 OR j.spec->'signing' IS NOT NULL)`

func candidates(ctx context.Context, tx pgx.Tx, acc *accepts, after *Cursor) ([]*cistore.Job, error) {
	args := acc.filterArgs()
	return cistore.QueryJobs(ctx, tx, candidateFilter+candPageSQL(len(args)+1), append(args, pageArgs(after, CandidateLimit)...)...)
}

func (a *accepts) filterArgs() []any {
	return []any{
		a.platforms, a.executors, a.pool, a.native,
		a.caps[workflow.CapBuildkit], a.caps[workflow.CapSigning], a.caps[CapEffects],
		a.caps[workflow.CapMSVC],
	}
}

// Claim 是一个领取到的 job。
type Claim[T any] struct {
	Job       *cistore.Job
	AttemptID int64
	Epoch     int64
	// Prepared 是 Prepare 回调的结果（下发给 Runner 的 JobSpec）。
	Prepared T
}

// Prepare 是触发方在领取之前准备一个选中的 job（生成 JobSpec）。attemptID、epoch 在领取之前为 0，重放已经领取的 job
// 时为它的 attempt。job 本身有问题时返回 *PrepareError：只把这个 job 置为失败，不回滚整次领取（I10）。
type Prepare[T any] func(ctx context.Context, q store.Querier, j *cistore.Job, attemptID, epoch int64) (T, error)

// PrepareError 表示 job 本身的问题导致无法准备（重试也不会好），与数据库等暂时性错误区分。Error() 写进 job 的原因。
type PrepareError struct{ Err error }

func (e *PrepareError) Error() string { return e.Err.Error() }
func (e *PrepareError) Unwrap() error { return e.Err }

// Result 是一次领取（考察一页候选）的结果。
type Result[T any] struct {
	Claims []Claim[T]
	// Replayed 表示 Claims 是同一个 request_id 之前已经领取的那批 job。
	Replayed bool
	// Failed 是这一页中因为 job 本身的问题（*PrepareError）被置为失败的候选数：队列因此变了，调用方要唤醒其他等待的
	// Runner 并重新考察。
	Failed int
	// RetryAt 是为了让更合适的 Runner 领取而跳过的 job 中最早可以不再跳过的时间（零值表示没有）。
	RetryAt time.Time
	// Next 不为 nil 表示这一页满了却没有选中 job：从这里继续考察下一页。
	Next *Cursor
}

// Reserve 在一个事务中考察从 after 开始的一页候选（after 为 nil 时从队首开始），为 Native Runner 选出并领取 job。
// Runner 已被暂停接单、吊销或归档时返回 ErrDrained、ErrRevoked。
func Reserve[T any](ctx context.Context, r *Reserver, t *NativeTrigger, after *Cursor, prepare Prepare[T]) (res Result[T], err error) {
	if p, e := t.platforms(); len(p) == 0 || len(e) == 0 {
		return res, nil
	}
	err = r.db.Tx(ctx, func(tx pgx.Tx) error {
		res = Result[T]{}
		return reserveTx(ctx, r, tx, t, after, prepare, &res)
	})
	return res, err
}

func reserveTx[T any](ctx context.Context, r *Reserver, tx pgx.Tx, t *NativeTrigger, after *Cursor, prepare Prepare[T], res *Result[T]) error {
	replay, ephemeral, spot, err := r.lockNative(ctx, tx, t)
	if err != nil {
		return err
	}
	if len(replay) > 0 {
		for _, c := range replay {
			p, err := prepare(ctx, tx, c.Job, c.AttemptID, c.Epoch)
			if err != nil {
				return err
			}
			res.Claims = append(res.Claims, Claim[T]{Job: c.Job, AttemptID: c.AttemptID, Epoch: c.Epoch, Prepared: p})
		}
		res.Replayed = true
		return nil
	}
	// 预过滤用这次上报的平台和 executor，以及数据库中的 ephemeral/spot 标记（快照中的 self 也用它们）
	n := t.Runner
	n.Ephemeral, n.Spot = ephemeral, spot
	n.Platforms, n.Executors = t.platforms()
	cands, err := candidates(ctx, tx, n.accepts(), after)
	if err != nil || len(cands) == 0 {
		return err
	}
	if err := lockRepoQuotas(ctx, tx, cands); err != nil {
		return err
	}
	quotas, err := loadQuotas(ctx, tx, cands)
	if err != nil {
		return err
	}
	natives, err := loadNatives(ctx, tx, t)
	if err != nil {
		return err
	}
	snap := &Snapshot{Natives: natives}
	self := snap.Natives[t.Runner.ID]
	reported := 0
	if t.Report != nil {
		reported = t.Report.Running
	}
	sel := NewSelector(snap, self, time.Now(), t.MaxJobs, reported, quotas)
	if sel.Blocked() {
		return nil
	}
	stopped := false
	for _, j := range cands {
		if sel.Full() {
			stopped = true
			break
		}
		stop, err := sel.Consider(j)
		if err != nil {
			return err
		}
		if stop {
			stopped = true
			break
		}
	}
	if err := setSkipReasons(ctx, tx, sel.Skip); err != nil {
		return err
	}
	for _, j := range sel.Chosen {
		p, err := prepare(ctx, tx, j, 0, 0)
		if bad, ok := errors.AsType[*PrepareError](err); ok {
			r.log.Warn("无法准备 job，置为失败", "job", j.ID, "err", bad)
			if err := r.engine.SetTerminal(ctx, tx, j, store.JobFailed, bad.Error()); err != nil {
				return err
			}
			res.Failed++
			continue
		}
		if err != nil {
			return err
		}
		aid, epoch, err := r.claim(ctx, tx, t, j)
		if err != nil {
			return err
		}
		res.Claims = append(res.Claims, Claim[T]{Job: j, AttemptID: aid, Epoch: epoch, Prepared: p})
	}
	res.RetryAt = sel.RetryAt
	if len(sel.Chosen) == 0 && !stopped {
		res.Next = nextCursor(cands, CandidateLimit)
	}
	return nil
}

// applyTo 把这次上报的状态（与 runnerapi 的 touchRunner 写入的相同）用到快照中触发领取的 Runner 上。必须在统计账本之前：
// 账本是否累计资源取决于有没有容量（Cap），数据库中的容量可能已被清空（例如同名重新注册），而这次上报了容量。
func (t *NativeTrigger) applyTo(natives map[int64]*NativeRunner) {
	me, ok := natives[t.Runner.ID]
	if !ok {
		me = &NativeRunner{ID: t.Runner.ID, Ephemeral: t.Runner.Ephemeral, Spot: t.Runner.Spot, Used: map[string]store.Resources{}}
		natives[t.Runner.ID] = me
	}
	me.Name, me.Pool, me.Drain, me.Online = t.Runner.Name, t.Runner.Pool, t.Runner.Drain, true
	if rep := t.Report; rep != nil {
		me.Platforms, me.Executors = rep.Platforms, rep.Executors
		me.Cap, me.LegacyFree = rep.Cap, rep.LegacyFree
	}
}

func (r *Reserver) lockNative(ctx context.Context, tx pgx.Tx, t *NativeTrigger) ([]Claim[struct{}], bool, bool, error) {
	var state string
	var drain, ephemeral, spot, archived bool
	if err := tx.QueryRow(ctx, `SELECT r.state, r.drain, coalesce(c.ephemeral, false), coalesce(c.spot, false), c.archived_at IS NOT NULL
		FROM runners r LEFT JOIN ci_runners c ON c.runner_id=r.id WHERE r.id=$1 FOR UPDATE OF r`, t.Runner.ID).
		Scan(&state, &drain, &ephemeral, &spot, &archived); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, false, false, ErrRevoked
		}
		return nil, false, false, err
	}
	switch {
	case state != store.RunnerActive || archived:
		return nil, false, false, ErrRevoked
	case drain:
		return nil, false, false, ErrDrained
	}
	if t.RequestID == "" {
		return nil, ephemeral, spot, nil
	}
	claims, err := Replayed(ctx, tx, t.Runner.ID, t.RequestID)
	return claims, ephemeral, spot, err
}

// Replayed 返回 Runner 用 requestID 已经领取、还在执行的那批 job（没有时为空）。
func Replayed(ctx context.Context, q store.Querier, runnerID int64, requestID string) ([]Claim[struct{}], error) {
	type claimed struct{ AttemptID, Epoch, JobID int64 }
	rows, err := q.Query(ctx, `SELECT a.id, a.epoch, a.job_id FROM attempts a JOIN jobs j ON j.id=a.job_id
		WHERE a.runner_id=$1 AND a.acquire_request_id=$2 AND j.state='running' AND j.epoch=a.epoch ORDER BY a.id`, runnerID, requestID)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[claimed])
	if err != nil {
		return nil, err
	}
	out := make([]Claim[struct{}], 0, len(list))
	for _, c := range list {
		j, err := cistore.GetJob(ctx, q, c.JobID, false)
		if err != nil {
			return nil, err
		}
		out = append(out, Claim[struct{}]{Job: j, AttemptID: c.AttemptID, Epoch: c.Epoch})
	}
	return out, nil
}

func setSkipReasons(ctx context.Context, tx pgx.Tx, skip map[int64]string) error {
	if len(skip) == 0 {
		return nil
	}
	ids := slices.SortedFunc(maps.Keys(skip), cmp.Compare[int64])
	whys := make([]string, len(ids))
	for i, id := range ids {
		whys[i] = skip[id]
	}
	_, err := tx.Exec(ctx, `UPDATE jobs j SET last_skip_reason=u.why
		FROM unnest($1::bigint[], $2::text[]) AS u(id, why)
		WHERE j.id=u.id AND j.last_skip_reason IS DISTINCT FROM u.why`, ids, whys)
	return err
}

func lockRepoQuotas(ctx context.Context, tx pgx.Tx, cands []*cistore.Job) error {
	runIDs := make([]int64, 0, len(cands))
	var parallelRuns []int64
	for _, j := range cands {
		runIDs = append(runIDs, j.RunID)
		if j.Spec.MaxParallel > 0 {
			parallelRuns = append(parallelRuns, j.RunID)
		}
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT r.repo_id FROM runs r JOIN repos p ON p.id=r.repo_id
		WHERE r.id = ANY($1) AND (p.max_concurrency > 0 OR r.id = ANY($2)) ORDER BY r.repo_id`, runIDs, parallelRuns)
	if err != nil {
		return err
	}
	repos, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range repos {
		if err := store.LockXact(ctx, tx, RepoQuotaLockKey(id)); err != nil {
			return err
		}
	}
	return nil
}

// RepoQuotaLockKey 是仓库配额 advisory lock 的键（与并发组的键 cistore.LockConcurrencyGroup 不会重复）。
func RepoQuotaLockKey(repoID int64) string { return fmt.Sprintf("kiln:repo-quota:%d", repoID) }

type quotaSnapshot struct {
	repoOf   map[int64]int64
	max      map[int64]int
	running  map[int64]int
	siblings map[siblingKey]int
}

type siblingKey struct {
	runID   int64
	rerun   int
	jobName string
}

func (q *quotaSnapshot) Counts(j *cistore.Job) (QuotaCounts, error) {
	repoID := q.repoOf[j.RunID]
	c := QuotaCounts{RepoID: repoID, RepoRunning: q.running[repoID], RepoMax: q.max[repoID]}
	if j.Spec.MaxParallel > 0 {
		c.Siblings = q.siblings[siblingKey{runID: j.RunID, rerun: j.Rerun, jobName: j.JobName}]
	}
	return c, nil
}

func loadQuotas(ctx context.Context, tx pgx.Tx, cands []*cistore.Job) (*quotaSnapshot, error) {
	q := &quotaSnapshot{
		repoOf:   make(map[int64]int64, len(cands)),
		max:      map[int64]int{},
		running:  map[int64]int{},
		siblings: map[siblingKey]int{},
	}
	runIDs := make([]int64, 0, len(cands))
	seen := make(map[int64]struct{}, len(cands))
	var parallelRuns []int64
	var parallelSeen map[int64]struct{}
	for _, j := range cands {
		if _, ok := seen[j.RunID]; !ok {
			seen[j.RunID] = struct{}{}
			runIDs = append(runIDs, j.RunID)
		}
		if j.Spec.MaxParallel > 0 {
			if parallelSeen == nil {
				parallelSeen = map[int64]struct{}{}
			}
			if _, ok := parallelSeen[j.RunID]; !ok {
				parallelSeen[j.RunID] = struct{}{}
				parallelRuns = append(parallelRuns, j.RunID)
			}
		}
	}
	rows, err := tx.Query(ctx, `SELECT id, repo_id FROM runs WHERE id = ANY($1)`, runIDs)
	if err != nil {
		return nil, err
	}
	var runID, repoID int64
	if _, err := pgx.ForEachRow(rows, []any{&runID, &repoID}, func() error {
		q.repoOf[runID] = repoID
		return nil
	}); err != nil {
		return nil, err
	}
	repos := make([]int64, 0, len(q.repoOf))
	repoSeen := make(map[int64]struct{}, len(q.repoOf))
	for _, id := range q.repoOf {
		if _, ok := repoSeen[id]; !ok {
			repoSeen[id] = struct{}{}
			repos = append(repos, id)
		}
	}
	rows, err = tx.Query(ctx, `SELECT id, max_concurrency FROM repos WHERE id = ANY($1)`, repos)
	if err != nil {
		return nil, err
	}
	var maxConc int
	if _, err := pgx.ForEachRow(rows, []any{&repoID, &maxConc}, func() error {
		q.max[repoID] = maxConc
		return nil
	}); err != nil {
		return nil, err
	}
	rows, err = tx.Query(ctx, `SELECT r.repo_id, count(*) FROM jobs j JOIN runs r ON r.id=j.run_id
		WHERE j.state='running' AND r.repo_id = ANY($1) GROUP BY 1`, repos)
	if err != nil {
		return nil, err
	}
	var n int
	if _, err := pgx.ForEachRow(rows, []any{&repoID, &n}, func() error {
		q.running[repoID] = n
		return nil
	}); err != nil {
		return nil, err
	}
	if len(parallelRuns) > 0 {
		rows, err = tx.Query(ctx, `SELECT run_id, rerun, job_name, count(*) FROM jobs
			WHERE state='running' AND run_id = ANY($1) GROUP BY 1, 2, 3`, parallelRuns)
		if err != nil {
			return nil, err
		}
		var k siblingKey
		if _, err := pgx.ForEachRow(rows, []any{&k.runID, &k.rerun, &k.jobName, &n}, func() error {
			q.siblings[k] = n
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return q, nil
}

func loadNatives(ctx context.Context, tx pgx.Tx, self *NativeTrigger) (map[int64]*NativeRunner, error) {
	rows, err := tx.Query(ctx, `SELECT r.id, r.name, c.pool, r.drain, c.ephemeral, c.spot, c.platforms, c.executors, c.capacity, c.capabilities,
		coalesce(r.last_seen_at > now() - make_interval(secs => $1), false)
		FROM runners r JOIN ci_runners c ON c.runner_id=r.id WHERE r.state='active' AND c.archived_at IS NULL`, store.RunnerOnlineWindow.Seconds())
	if err != nil {
		return nil, err
	}
	fl := map[int64]*NativeRunner{}
	for rows.Next() {
		f := &NativeRunner{Used: map[string]store.Resources{}}
		var capRaw, capsRaw []byte
		if err := rows.Scan(&f.ID, &f.Name, &f.Pool, &f.Drain, &f.Ephemeral, &f.Spot, &f.Platforms, &f.Executors, &capRaw, &capsRaw, &f.Online); err != nil {
			rows.Close()
			return nil, err
		}
		if len(capRaw) > 0 {
			var c store.RunnerCapacity
			if json.Unmarshal(capRaw, &c) == nil {
				f.Cap = &c
			}
		}
		if f.Cap == nil {
			f.LegacyFree = LegacyFree(capsRaw)
		}
		fl[f.ID] = f
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if self != nil {
		self.applyTo(fl)
	}
	lrows, err := tx.Query(ctx, `SELECT a.runner_id, j.executor_kind, count(*),
		count(*) FILTER (WHERE `+exclusiveFilter+`),
		coalesce(sum((j.spec->>'cpu')::float8), 0), coalesce(sum((j.spec->>'memory_bytes')::bigint), 0)
		FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id WHERE j.state='running' AND a.runner_id IS NOT NULL GROUP BY 1, 2`)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var id int64
		var executor string
		var n, excl int
		var used store.Resources
		if err := lrows.Scan(&id, &executor, &n, &excl, &used.CPU, &used.Memory); err != nil {
			return nil, err
		}
		f, ok := fl[id]
		if !ok {
			continue
		}
		f.Running += n
		f.Exclusive += excl
		if f.Cap != nil {
			f.Used[executor] = f.Used[executor].Add(used)
		}
	}
	return fl, lrows.Err()
}

// LegacyFree 解析旧版 Runner 上报、记录在 ci_runners.capabilities 中的空闲资源；没有上报时返回 nil。
func LegacyFree(raw []byte) *store.Resources {
	var caps struct {
		CPU    *float64 `json:"free_cpu"`
		Memory int64    `json:"free_memory"`
	}
	if json.Unmarshal(raw, &caps) != nil || caps.CPU == nil || *caps.CPU <= 0 {
		return nil
	}
	return &store.Resources{CPU: *caps.CPU, Memory: caps.Memory}
}

func (r *Reserver) claim(ctx context.Context, tx pgx.Tx, t *NativeTrigger, j *cistore.Job) (attemptID, epoch int64, err error) {
	reason := "在 Runner " + t.Runner.Name + " 上执行"
	var startedAt *time.Time
	if err := tx.QueryRow(ctx, `UPDATE jobs SET state='running', epoch=epoch+1, attempt_count=attempt_count+1,
		lease_expires_at=now()+make_interval(secs => $2), started_at=now(), started_step=false, last_skip_reason=NULL,
		reason=$3 WHERE id=$1 RETURNING epoch, started_at`, j.ID, r.cfg.LeaseTTL.Seconds(), reason).Scan(&epoch, &startedAt); err != nil {
		return 0, 0, err
	}
	reportedCPU := 0.0
	if t.Report != nil && t.Report.Cap != nil {
		if t.Report.Cap.Nominal != nil && t.Report.Cap.Nominal.CPU > 0 {
			reportedCPU = t.Report.Cap.Nominal.CPU
		} else if t.Report.Cap.Machine.CPU > 0 {
			reportedCPU = t.Report.Cap.Machine.CPU
		}
	}
	var aid int64
	if err := tx.QueryRow(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, runner_cpu, machine_type)
		SELECT $1, $2, $3, $4,
			coalesce(
				nullif($5::double precision, 0),
				nullif(ci.cpu, 0),
				(c.capacity->'nominal'->>'cpu')::double precision,
				(c.capacity->'machine'->>'cpu')::double precision
			),
			coalesce(
				nullif(btrim(t.provider_config->>'machine_type'), ''),
				nullif(btrim(t.name), '')
			)
		FROM runners r
		LEFT JOIN ci_runners c ON c.runner_id=r.id
		LEFT JOIN cloud_instances ci ON ci.id=c.cloud_instance_id
		LEFT JOIN cloud_templates t ON t.id=ci.template_id
		WHERE r.id=$3
		RETURNING id`, j.ID, epoch, t.Runner.ID, t.RequestID, reportedCPU).Scan(&aid); err != nil {
		return 0, 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE jobs SET current_attempt_id=$2 WHERE id=$1`, j.ID, aid); err != nil {
		return 0, 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE run_reruns SET started_at=coalesce(started_at, now()) WHERE run_id=$1 AND rerun=$2`, j.RunID, j.Rerun); err != nil {
		return 0, 0, err
	}
	j.State, j.Epoch, j.CurrentAttemptID, j.StartedAt, j.Reason = store.JobRunning, epoch, &aid, startedAt, &reason
	j.AttemptCount++
	return aid, epoch, cicheck.EnqueueJob(ctx, r.outbox, tx, j)
}
