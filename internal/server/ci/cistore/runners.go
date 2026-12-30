package cistore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// CIRunner 是一台 CI Runner：共用的身份和 ci_runners 中的平台、容量、缓存清单。
type CIRunner struct {
	store.Runner
	Pool                 string
	Platforms, Executors []string
	HostFingerprint      map[string]string
	// Capacity 是上报的规格与容量（PLAN #8.6）；旧版 Runner 没有上报时为 nil。
	Capacity *store.RunnerCapacity
	// CacheReport 是最近一次上报的缓存清单（kiln.runner.v1.CacheReport 的 protojson），仅在 CacheReportFull 时加载。
	CacheReport []byte
	// CacheBytes 是最近一次上报的缓存总字节数；在 CacheReportBytes 模式下由 SQL 汇总填充。
	CacheBytes      int64
	CacheReportedAt *time.Time
	Ephemeral       bool
	Spot            bool
	CloudInstanceID *int64
	ArchivedAt      *time.Time
}

// CacheReportMode 控制 QueryCIRunners 如何处理 ci_runners.cache_report。
type CacheReportMode int

const (
	// CacheReportNone 不读取 cache_report（适用于总览等不展示缓存信息的路径）。
	CacheReportNone CacheReportMode = iota
	// CacheReportBytes 在 SQL 中汇总 cache_report->'entries' 的字节总和填入 CIRunner.CacheBytes，不传原始 JSONB。
	CacheReportBytes
	// CacheReportFull 加载原始 cache_report JSONB 字节（缓存详情与清理预览用）。
	CacheReportFull
)

// CIRunnerQuery 是 QueryCIRunners 的筛选条件与缓存清单投影选项。
type CIRunnerQuery struct {
	ID   int64
	Name string
	// Pool 非空时在 SQL 中按 ci_runners.pool 精确筛选。
	Pool  string
	Cache CacheReportMode
}

// cacheReportBytesSQL 在 PostgreSQL 中汇总 CacheReport.entries[*].sizeBytes（兼容 size_bytes），避免把大 JSONB 传到 Go 侧反序列化。
const cacheReportBytesSQL = `CASE WHEN jsonb_typeof(c.cache_report->'entries') = 'array' THEN
	coalesce((SELECT sum(CASE WHEN coalesce(e->>'sizeBytes', e->>'size_bytes') ~ '^-?[0-9]{1,18}$'
		THEN (coalesce(e->>'sizeBytes', e->>'size_bytes'))::bigint ELSE 0 END)::bigint
		FROM jsonb_array_elements(c.cache_report->'entries') AS e), 0::bigint)
	ELSE 0::bigint END`

// ListCIRunners 返回满足条件的 CI Runner（含完整 CacheReport），按名称排序（f.Kind 被忽略）。默认列表隐藏已归档的临时 Runner。
func ListCIRunners(ctx context.Context, q store.Querier, f store.RunnerFilter) ([]*CIRunner, error) {
	return QueryCIRunners(ctx, q, CIRunnerQuery{ID: f.ID, Name: f.Name, Cache: CacheReportFull})
}

// QueryCIRunners 按条件与缓存投影选项返回 CI Runner，按名称排序（f.Kind 被忽略）。
// 未指定 ID/Name 时默认隐藏已归档的临时 Runner；Pool 非空时下推到 SQL 过滤。
func QueryCIRunners(ctx context.Context, q store.Querier, f CIRunnerQuery) ([]*CIRunner, error) {
	conds := []string{"r.kind='ci'"}
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if f.ID != 0 {
		conds = append(conds, "r.id="+arg(f.ID))
	}
	if f.Name != "" {
		conds = append(conds, "r.name="+arg(f.Name))
	}
	if f.ID == 0 && f.Name == "" {
		conds = append(conds, "c.archived_at IS NULL")
	}
	if f.Pool != "" {
		conds = append(conds, "c.pool="+arg(f.Pool))
	}
	cacheSelect := ""
	switch f.Cache {
	case CacheReportBytes:
		cacheSelect = `, ` + cacheReportBytesSQL
	case CacheReportFull:
		cacheSelect = `, c.cache_report`
	case CacheReportNone:
	}
	query := `SELECT ` + store.RunnerCols + `, c.pool, c.platforms, c.executors, c.capabilities->'host_fingerprint',
		c.capacity, c.cache_reported_at, c.ephemeral, c.spot, c.cloud_instance_id, c.archived_at` + cacheSelect + `
		FROM runners r JOIN ci_runners c ON c.runner_id=r.id
		WHERE ` + strings.Join(conds, " AND ") + `
		ORDER BY r.name`
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*CIRunner, error) {
		var r CIRunner
		var capRaw []byte
		dest := append(r.ScanDest(), &r.Pool, &r.Platforms, &r.Executors, &r.HostFingerprint, &capRaw,
			&r.CacheReportedAt, &r.Ephemeral, &r.Spot, &r.CloudInstanceID, &r.ArchivedAt)
		switch f.Cache {
		case CacheReportBytes:
			dest = append(dest, &r.CacheBytes)
		case CacheReportFull:
			dest = append(dest, &r.CacheReport)
		case CacheReportNone:
		}
		err := row.Scan(dest...)
		if err == nil && len(capRaw) > 0 {
			var c store.RunnerCapacity
			if json.Unmarshal(capRaw, &c) == nil {
				r.Capacity = &c
			}
		}
		return &r, err
	})
}

// CIRunnerBrief 是不读取大 JSONB 列的 CI Runner 轻量摘要，用于全量状态统计与 pool 下拉列表。
type CIRunnerBrief struct {
	store.Runner
	Pool        string
	RunningJobs int
}

// ListCIRunnerBriefs 返回全部未归档 CI Runner 的轻量状态、pool 与正在执行的 job 数量。
func ListCIRunnerBriefs(ctx context.Context, q store.Querier) ([]CIRunnerBrief, error) {
	rows, err := q.Query(ctx, `SELECT `+store.RunnerCols+`, c.pool, coalesce(rj.n, 0)::int
		FROM runners r JOIN ci_runners c ON c.runner_id=r.id
		LEFT JOIN (
			SELECT a.runner_id, count(*) AS n
			FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id
			WHERE j.state='running' AND j.run_id IS NOT NULL
			GROUP BY a.runner_id
		) rj ON rj.runner_id=r.id
		WHERE r.kind='ci' AND c.archived_at IS NULL
		ORDER BY r.name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (CIRunnerBrief, error) {
		var b CIRunnerBrief
		err := row.Scan(append(b.ScanDest(), &b.Pool, &b.RunningJobs)...)
		return b, err
	})
}

// RunnerAllocations 返回 Runner（runnerIDs）上正在执行的 job 声明的资源之和（调度的账本，PLAN #14.1）。
func RunnerAllocations(ctx context.Context, q store.Querier, runnerIDs []int64) (map[int64]store.Resources, error) {
	out := map[int64]store.Resources{}
	if len(runnerIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT a.runner_id, coalesce(sum((j.spec->>'cpu')::float8), 0), coalesce(sum((j.spec->>'memory_bytes')::bigint), 0)
		FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id WHERE j.state='running' AND a.runner_id = ANY($1) GROUP BY 1`, runnerIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var r store.Resources
		if err := rows.Scan(&id, &r.CPU, &r.Memory); err != nil {
			return nil, err
		}
		out[id] = r
	}
	return out, rows.Err()
}

// RunningJob 是一台 Runner 正在执行的一个 job。
type RunningJob struct {
	RunnerID int64
	JobID    int64
	Name     string
	RunID    int64
	// Workflow 是 workflow 的名称（没有时为文件名）。
	Workflow string
	Repo     string
	Started  time.Time
}

// RunningJobs 返回 Runner（runnerIDs）正在执行的 job：job 正在执行，当前尝试属于这台 Runner。按开始时间排序。
func RunningJobs(ctx context.Context, q store.Querier, runnerIDs []int64) ([]RunningJob, error) {
	if len(runnerIDs) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT a.runner_id, j.id, j.display_name, j.run_id,
		CASE WHEN ru.workflow_name <> '' THEN ru.workflow_name ELSE ru.workflow END, rp.owner || '/' || rp.name, coalesce(j.started_at, a.started_at)
		FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id JOIN runs ru ON ru.id=j.run_id JOIN repos rp ON rp.id=ru.repo_id
		WHERE j.state='running' AND a.runner_id = ANY($1) ORDER BY 7, j.id`, runnerIDs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[RunningJob])
}

// RunningJobsAndAllocations 在单次查询中返回 Runner（runnerIDs）正在执行的 job（按开始时间排序）
// 与各 Runner 上运行中 job 声明的资源之和（与分别调用 RunningJobs 与 RunnerAllocations 的结果等价）。
func RunningJobsAndAllocations(ctx context.Context, q store.Querier, runnerIDs []int64) ([]RunningJob, map[int64]store.Resources, error) {
	alloc := map[int64]store.Resources{}
	if len(runnerIDs) == 0 {
		return nil, alloc, nil
	}
	rows, err := q.Query(ctx, `SELECT a.runner_id, j.id, j.display_name, coalesce(j.run_id, 0),
		CASE WHEN coalesce(ru.workflow_name, '') <> '' THEN ru.workflow_name ELSE coalesce(ru.workflow, '') END,
		coalesce(rp.owner || '/' || rp.name, ''),
		coalesce(j.started_at, a.started_at),
		coalesce((j.spec->>'cpu')::float8, 0),
		coalesce((j.spec->>'memory_bytes')::bigint, 0)
		FROM jobs j
		JOIN attempts a ON a.id=j.current_attempt_id
		LEFT JOIN runs ru ON ru.id=j.run_id
		LEFT JOIN repos rp ON rp.id=ru.repo_id
		WHERE j.state='running' AND a.runner_id = ANY($1)
		ORDER BY 7, j.id`, runnerIDs)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var jobs []RunningJob
	for rows.Next() {
		var j RunningJob
		var cpu float64
		var mem int64
		if err := rows.Scan(&j.RunnerID, &j.JobID, &j.Name, &j.RunID, &j.Workflow, &j.Repo, &j.Started, &cpu, &mem); err != nil {
			return nil, nil, err
		}
		r := alloc[j.RunnerID]
		r.CPU += cpu
		r.Memory += mem
		alloc[j.RunnerID] = r
		if j.RunID != 0 {
			jobs = append(jobs, j)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return jobs, alloc, nil
}
