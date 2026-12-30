package autoscale

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// LoadReplayWorkload 只读加载指定时间窗口内的历史常规任务与当前云账号、模板、热盘、可用区健康度及常驻机快照。
func LoadReplayWorkload(ctx context.Context, conn store.Querier, since, until time.Time) (ReplayWorkload, error) {
	if until.IsZero() {
		until = time.Now().UTC()
	}
	if since.IsZero() {
		since = until.Add(-defaultReplayWindow)
	}
	if !since.Before(until) {
		return ReplayWorkload{}, fmt.Errorf("回放起始时间 (%s) 必须早于结束时间 (%s)", since.Format(time.RFC3339), until.Format(time.RFC3339))
	}

	providers, err := loadReplayProviders(ctx, conn)
	if err != nil {
		return ReplayWorkload{}, err
	}
	templates, err := loadReplayTemplates(ctx, conn, until)
	if err != nil {
		return ReplayWorkload{}, err
	}
	permanents, err := loadReplayPermanentRunners(ctx, conn)
	if err != nil {
		return ReplayWorkload{}, err
	}
	warmDisks, err := loadReplayWarmCacheDisks(ctx, conn, until)
	if err != nil {
		return ReplayWorkload{}, err
	}
	jobs, repoIDs, err := loadReplayJobs(ctx, conn, since, until)
	if err != nil {
		return ReplayWorkload{}, err
	}
	repoMax, err := loadReplayRepoConcurrency(ctx, conn, repoIDs)
	if err != nil {
		return ReplayWorkload{}, err
	}
	return ReplayWorkload{
		WindowStart:        since,
		WindowEnd:          until,
		Providers:          providers,
		Templates:          templates,
		PermanentRunners:   permanents,
		WarmCacheDisks:     warmDisks,
		Jobs:               jobs,
		RepoMaxConcurrency: repoMax,
	}, nil
}

func loadReplayProviders(ctx context.Context, conn store.Querier) ([]ProviderSnapshot, error) {
	rows, err := conn.Query(ctx, `SELECT id, name, kind, enabled, max_instances FROM cloud_providers ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("加载回放云账号快照：%w", err)
	}
	defer rows.Close()
	var list []ProviderSnapshot
	for rows.Next() {
		var p ProviderSnapshot
		if err := rows.Scan(&p.ID, &p.Name, &p.Kind, &p.Enabled, &p.MaxInstances); err != nil {
			return nil, err
		}
		list = append(list, p)
	}
	return list, rows.Err()
}

func loadReplayTemplates(ctx context.Context, conn store.Querier, now time.Time) ([]TemplateSnapshot, error) {
	rows, err := conn.Query(ctx, `SELECT id, provider_id, name, pool, scale_mode, platforms, executors,
		cpu, memory_bytes, max_jobs, nominal_capacity, spot, hourly_cost_usd,
		os_license_per_vcpu_hourly_usd, disk_gb_monthly_usd, ephemeral_ip_hourly_usd,
		min_billing_seconds, priority, max_instances, queue_grace_seconds,
		fast_idle_timeout_seconds, cache_disk_enabled, cache_disk_size_gb, provider_config
		FROM cloud_templates ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("加载回放模板快照：%w", err)
	}
	var (
		list   []TemplateSnapshot
		tplIDs []int64
	)
	for rows.Next() {
		var (
			t           TemplateSnapshot
			graceSec    int
			fastIdleSec int
			providerCfg json.RawMessage
		)
		if err := rows.Scan(
			&t.ID, &t.ProviderID, &t.Name, &t.Pool, &t.ScaleMode, &t.Platforms, &t.Executors,
			&t.CPU, &t.MemoryBytes, &t.MaxJobs, &t.NominalCapacity, &t.Spot, &t.HourlyCostUSD,
			&t.OSLicensePerVCPUHourlyUSD, &t.DiskGBMonthlyUSD, &t.EphemeralIPHourlyUSD,
			&t.MinBillingSeconds, &t.Priority, &t.MaxInstances, &graceSec,
			&fastIdleSec, &t.CacheDiskEnabled, &t.CacheDiskSizeGB, &providerCfg,
		); err != nil {
			rows.Close()
			return nil, err
		}
		cacheCfg := cloud.ParseTemplateCacheConfig(nil, providerCfg)
		t.BootDiskSizeGB = parseTemplateBootDiskSizeGB(providerCfg)
		t.MachineSpec = parseTemplateMachineSpec(providerCfg, t.Name)
		t.CacheDiskType = cacheCfg.DiskType
		t.ArchKey = templateArchKey(t.Platforms)
		t.Zones = cacheCfg.Zones
		t.QueueGrace = time.Duration(graceSec) * time.Second
		t.FastIdleTimeout = time.Duration(max(fastIdleSec, 0)) * time.Second
		list = append(list, t)
		tplIDs = append(tplIDs, t.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	bootMedians, err := queryTemplateBootMedians(ctx, conn, tplIDs)
	if err != nil {
		return nil, fmt.Errorf("加载回放模板启动耗时：%w", err)
	}
	zoneHealth, err := queryZoneHealthByTemplates(ctx, conn, tplIDs)
	if err != nil {
		return nil, fmt.Errorf("加载回放模板可用区健康度：%w", err)
	}
	spotRates := computeTemplateSpotPreemptRates(list, zoneHealth, now)
	for i := range list {
		if b := bootMedians[list[i].ID]; b > 0 {
			list[i].EstimatedBoot = b
		} else {
			list[i].EstimatedBoot = defaultEstimatedBoot
		}
		list[i].SpotPreemptRate = spotRates[list[i].ID]
	}
	return list, nil
}

func loadReplayWarmCacheDisks(ctx context.Context, conn store.Querier, now time.Time) ([]WarmCacheDiskSnapshot, error) {
	rows, err := conn.Query(ctx, `SELECT provider_id, coalesce(arch_key, ''), disk_type, size_gb, zone, coalesce(last_repo_id, 0)
		FROM cloud_cache_disks
		WHERE state='idle' AND (cooldown_until IS NULL OR cooldown_until <= $1)
		ORDER BY last_used_at DESC, id DESC`, now)
	if err != nil {
		return nil, fmt.Errorf("加载回放可用热盘快照：%w", err)
	}
	defer rows.Close()
	var out []WarmCacheDiskSnapshot
	for rows.Next() {
		var d WarmCacheDiskSnapshot
		if err := rows.Scan(&d.ProviderID, &d.ArchKey, &d.DiskType, &d.SizeGB, &d.Zone, &d.LastRepoID); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func loadReplayPermanentRunners(ctx context.Context, conn store.Querier) ([]RunnerSnapshot, error) {
	rows, err := conn.Query(ctx, `SELECT r.id, r.name, c.pool, r.drain, c.platforms, c.executors, c.capacity, c.capabilities
		FROM runners r
		JOIN ci_runners c ON c.runner_id=r.id
		WHERE r.state='active' AND c.archived_at IS NULL AND c.ephemeral=false
		ORDER BY r.id`)
	if err != nil {
		return nil, fmt.Errorf("加载回放常驻机快照：%w", err)
	}
	defer rows.Close()
	var list []RunnerSnapshot
	for rows.Next() {
		var (
			snap    RunnerSnapshot
			capRaw  []byte
			capsRaw []byte
		)
		if err := rows.Scan(&snap.ID, &snap.Name, &snap.Pool, &snap.Drain, &snap.Platforms, &snap.Executors, &capRaw, &capsRaw); err != nil {
			return nil, err
		}
		snap.Online = true
		snap.Ephemeral = false
		snap.Used = map[string]store.Resources{}
		if len(capRaw) > 0 {
			var rc store.RunnerCapacity
			if json.Unmarshal(capRaw, &rc) == nil {
				snap.Cap = &rc
			}
		}
		if snap.Cap == nil {
			snap.LegacyFree = scheduler.LegacyFree(capsRaw)
		}
		list = append(list, snap)
	}
	return list, rows.Err()
}

const (
	defaultReplayMaxJobs = 10000

	loadReplayJobsSQL = `SELECT j.id, r.repo_id, r.id, r.workflow, j.rerun, j.job_name,
		j.platform, j.executor_kind, j.spec, j.effects, j.priority,
		coalesce(j.queued_at, j.created_at) AS queued_at,
		greatest(extract(epoch FROM (a.finished_at - a.started_at)), 0) AS dur_sec,
		coalesce(a.machine_spec, '')
		FROM jobs j
		JOIN runs r ON r.id=j.run_id
		JOIN LATERAL (
			SELECT att.started_at, att.finished_at,
				coalesce(nullif(btrim(att.machine_type), ''), nullif(btrim(t.provider_config->>'machine_type'), ''), nullif(btrim(t.name), '')) AS machine_spec
			FROM attempts att
			LEFT JOIN ci_runners c ON c.runner_id=att.runner_id
			LEFT JOIN cloud_instances ci ON ci.id=c.cloud_instance_id
			LEFT JOIN cloud_templates t ON t.id=ci.template_id
			WHERE att.job_id=j.id AND att.finished_at IS NOT NULL
			ORDER BY (att.outcome='succeeded') DESC, att.epoch DESC, att.id DESC
			LIMIT 1
		) a ON true
		WHERE j.kind='normal'
		  AND coalesce(j.queued_at, j.created_at) >= $1
		  AND coalesce(j.queued_at, j.created_at) < $2
		ORDER BY coalesce(j.queued_at, j.created_at) DESC, j.id DESC
		LIMIT $3`
)

func loadReplayJobs(ctx context.Context, conn store.Querier, since, until time.Time) ([]ReplayJob, []int64, error) {
	return loadReplayJobsLimit(ctx, conn, since, until, defaultReplayMaxJobs)
}

func loadReplayJobsLimit(ctx context.Context, conn store.Querier, since, until time.Time, limit int) ([]ReplayJob, []int64, error) {
	if limit <= 0 {
		limit = defaultReplayMaxJobs
	}
	rows, err := conn.Query(ctx, loadReplayJobsSQL, since, until, limit)
	if err != nil {
		return nil, nil, fmt.Errorf("加载回放历史任务：%w", err)
	}
	defer rows.Close()

	var (
		jobs    []ReplayJob
		repoIDs []int64
		seen    = map[int64]struct{}{}
	)
	for rows.Next() {
		var (
			rj       ReplayJob
			rerun    int
			platform string
			execKind workflow.ExecutorKind
			specRaw  []byte
			effects  bool
			durSec   float64
		)
		if err := rows.Scan(
			&rj.ID, &rj.RepoID, &rj.RunID, &rj.Workflow, &rerun, &rj.JobName,
			&platform, &execKind, &specRaw, &effects, &rj.Priority, &rj.QueuedAt, &durSec, &rj.MachineSpec,
		); err != nil {
			return nil, nil, err
		}
		var spec workflow.Spec
		if err := json.Unmarshal(specRaw, &spec); err != nil {
			return nil, nil, fmt.Errorf("解析历史任务 %d 的 spec：%w", rj.ID, err)
		}
		rj.Req = scheduler.RequirementsOf(&cistore.Job{
			Platform: platform,
			Executor: execKind,
			Spec:     spec,
			Effects:  effects,
		})
		if spec.MaxParallel > 0 {
			rj.MatrixGroup = matrixGroupKey(rerun, rj.JobName)
			rj.MatrixMaxParallel = spec.MaxParallel
		}
		rj.Duration = time.Duration(durSec * float64(time.Second))
		jobs = append(jobs, rj)
		if _, ok := seen[rj.RepoID]; !ok {
			seen[rj.RepoID] = struct{}{}
			repoIDs = append(repoIDs, rj.RepoID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return sortReplayJobs(jobs), repoIDs, nil
}

func loadReplayRepoConcurrency(ctx context.Context, conn store.Querier, repoIDs []int64) (map[int64]int, error) {
	out := make(map[int64]int, len(repoIDs))
	if len(repoIDs) == 0 {
		return out, nil
	}
	rows, err := conn.Query(ctx, `SELECT id, max_concurrency FROM repos WHERE id=ANY($1)`, repoIDs)
	if err != nil {
		return nil, fmt.Errorf("加载回放仓库并发上限：%w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var rid int64
		var mc int
		if err := rows.Scan(&rid, &mc); err != nil {
			return nil, err
		}
		out[rid] = mc
	}
	return out, rows.Err()
}
