package autoscale

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// RecordMonthlyUsage 以 billed_reported=false 原子守卫将单个终态实例幂等累加至月度用量表。
// 返回 reported=true 表示本次完成入账，false 表示该实例此前已入账（无重复累加）。
func (s *Store) RecordMonthlyUsage(ctx context.Context, in UsageReportInput) (reported bool, err error) {
	if in.InstanceID <= 0 {
		return false, errors.New("结算月度用量需要有效的实例 ID")
	}
	if in.ProviderKind == "" || in.ProviderName == "" || in.TemplateName == "" {
		return false, errors.New("结算月度用量需要完整的云厂商、账号与模板名称")
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		var (
			spot         bool
			costSpec     InstanceCostSpec
			instJobs     int
			createdAt    time.Time
			bootedAt     *time.Time
			terminatedAt *time.Time
			instState    InstanceState
		)
		qerr := tx.QueryRow(ctx, `UPDATE cloud_instances
			SET billed_reported=true
			WHERE id=$1 AND billed_reported=false AND state IN (`+terminalInstanceStatesSQL+`)
			RETURNING spot, cpu, boot_disk_size_gb, hourly_cost_usd,
				os_license_per_vcpu_hourly_usd, disk_gb_monthly_usd, ephemeral_ip_hourly_usd, min_billing_seconds,
				jobs_executed, created_at, booted_at, terminated_at, state`, in.InstanceID).
			Scan(&spot, &costSpec.CPU, &costSpec.BootDiskSizeGB, &costSpec.HourlyCostUSD,
				&costSpec.OSLicensePerVCPUHourlyUSD, &costSpec.DiskGBMonthlyUSD, &costSpec.EphemeralIPHourlyUSD, &costSpec.MinBillingSeconds,
				&instJobs, &createdAt, &bootedAt, &terminatedAt, &instState)
		if errors.Is(qerr, pgx.ErrNoRows) {
			var curState InstanceState
			var already bool
			if err := tx.QueryRow(ctx, `SELECT state, billed_reported FROM cloud_instances WHERE id=$1`, in.InstanceID).
				Scan(&curState, &already); errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			} else if err != nil {
				return err
			}
			if already {
				reported = false
				return nil
			}
			return fmt.Errorf("云实例 %d 当前状态为 %s，尚未进入终态：%w", in.InstanceID, curState, ErrInvalidTransition)
		}
		if qerr != nil {
			return qerr
		}

		month := in.Month
		if month == "" {
			ts := createdAt
			if terminatedAt != nil {
				ts = *terminatedAt
			}
			month = ts.UTC().Format("2006-01")
		}
		runtimeSec := max(in.RuntimeSeconds, int64(0))
		if runtimeSec == 0 && terminatedAt != nil && (instState != InstanceFailed || bootedAt != nil) {
			runtimeSec = max(int64(terminatedAt.Sub(createdAt).Seconds()), int64(0))
		}
		execSec := max(in.ExecSeconds, int64(0))
		jobs := max(in.JobsExecuted, instJobs)

		var computeCost, licenseCost, diskCost, ipCost, totalCost float64
		hasBreakdown := in.ComputeCostUSD > 0 || in.LicenseCostUSD > 0 || in.DiskCostUSD > 0 || in.IPCostUSD > 0
		switch {
		case hasBreakdown:
			computeCost = max(in.ComputeCostUSD, 0)
			licenseCost = max(in.LicenseCostUSD, 0)
			diskCost = max(in.DiskCostUSD, 0)
			ipCost = max(in.IPCostUSD, 0)
			totalCost = in.EstimatedCostUSD
			if totalCost <= 0 {
				totalCost = computeCost + licenseCost + diskCost + ipCost
			}
		case in.EstimatedCostUSD > 0:
			computeCost = in.EstimatedCostUSD
			totalCost = in.EstimatedCostUSD
		default:
			bd := EstimateInstanceCost(costSpec, runtimeSec)
			computeCost = bd.ComputeUSD
			licenseCost = bd.LicenseUSD
			diskCost = bd.DiskUSD
			ipCost = bd.IPUSD
			totalCost = bd.TotalUSD
		}

		failures := 0
		if in.Failed || instState == InstanceFailed {
			failures = 1
		}
		preemptions := 0
		if in.Preempted {
			preemptions = 1
		}

		if _, qerr = tx.Exec(ctx, `INSERT INTO cloud_usage_monthly (
			month, provider_kind, provider_name, template_name, spot,
			launches, failures, preemptions, jobs_executed, runtime_seconds, exec_seconds,
			compute_cost_usd, license_cost_usd, disk_cost_usd, ip_cost_usd, estimated_cost_usd, updated_at
		) VALUES ($1,$2,$3,$4,$5,1,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,now())
		ON CONFLICT (month, provider_kind, provider_name, template_name, spot) DO UPDATE SET
			launches           = cloud_usage_monthly.launches + EXCLUDED.launches,
			failures           = cloud_usage_monthly.failures + EXCLUDED.failures,
			preemptions        = cloud_usage_monthly.preemptions + EXCLUDED.preemptions,
			jobs_executed      = cloud_usage_monthly.jobs_executed + EXCLUDED.jobs_executed,
			runtime_seconds    = cloud_usage_monthly.runtime_seconds + EXCLUDED.runtime_seconds,
			exec_seconds       = cloud_usage_monthly.exec_seconds + EXCLUDED.exec_seconds,
			compute_cost_usd   = cloud_usage_monthly.compute_cost_usd + EXCLUDED.compute_cost_usd,
			license_cost_usd   = cloud_usage_monthly.license_cost_usd + EXCLUDED.license_cost_usd,
			disk_cost_usd      = cloud_usage_monthly.disk_cost_usd + EXCLUDED.disk_cost_usd,
			ip_cost_usd        = cloud_usage_monthly.ip_cost_usd + EXCLUDED.ip_cost_usd,
			estimated_cost_usd = cloud_usage_monthly.estimated_cost_usd + EXCLUDED.estimated_cost_usd,
			updated_at         = now()`,
			month, in.ProviderKind, in.ProviderName, in.TemplateName, spot,
			failures, preemptions, jobs, runtimeSec, execSec,
			computeCost, licenseCost, diskCost, ipCost, totalCost); qerr != nil {
			return qerr
		}
		reported = true
		return nil
	})
	return reported, err
}

// RecordCacheDiskMonthlyUsage 以 billed_reported=false 原子守卫将单个终态缓存数据盘的存盘费幂等累加至月度用量表。
// 返回 reported=true 表示本次完成结算标记，false 表示该盘此前已结算（无重复累加）。
func (s *Store) RecordCacheDiskMonthlyUsage(ctx context.Context, in CacheDiskUsageReportInput) (reported bool, err error) {
	if in.DiskID <= 0 {
		return false, errors.New("结算缓存数据盘费用需要有效的缓存盘 ID")
	}
	if in.ProviderKind == "" || in.ProviderName == "" || in.TemplateName == "" {
		return false, errors.New("结算缓存数据盘费用需要完整的云厂商、账号与模板名称")
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		var (
			providerRef      string
			sizeGB           int
			diskGBMonthlyUSD float64
			createdAt        time.Time
			deletedAt        *time.Time
		)
		qerr := tx.QueryRow(ctx, `UPDATE cloud_cache_disks
			SET billed_reported=true
			WHERE id=$1 AND billed_reported=false AND state IN ('deleted','failed')
			RETURNING provider_ref, size_gb, disk_gb_monthly_usd, created_at, deleted_at`, in.DiskID).
			Scan(&providerRef, &sizeGB, &diskGBMonthlyUSD, &createdAt, &deletedAt)
		if errors.Is(qerr, pgx.ErrNoRows) {
			var curState CacheDiskState
			var already bool
			if err := tx.QueryRow(ctx, `SELECT state, billed_reported FROM cloud_cache_disks WHERE id=$1`, in.DiskID).
				Scan(&curState, &already); errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			} else if err != nil {
				return err
			}
			if already {
				reported = false
				return nil
			}
			return fmt.Errorf("缓存数据盘 %d 当前状态为 %s，尚未进入终态：%w", in.DiskID, curState, ErrInvalidTransition)
		}
		if qerr != nil {
			return qerr
		}

		if providerRef != "" && deletedAt != nil {
			diskSec := max(int64(deletedAt.Sub(createdAt).Seconds()), int64(0))
			diskCost := EstimateCacheDiskCost(sizeGB, diskGBMonthlyUSD, diskSec)
			if diskCost > 0 {
				month := in.Month
				if month == "" {
					month = deletedAt.UTC().Format("2006-01")
				}
				if _, qerr = tx.Exec(ctx, `INSERT INTO cloud_usage_monthly (
					month, provider_kind, provider_name, template_name, spot,
					launches, failures, preemptions, jobs_executed, runtime_seconds, exec_seconds,
					compute_cost_usd, license_cost_usd, disk_cost_usd, ip_cost_usd, estimated_cost_usd, updated_at
				) VALUES ($1,$2,$3,$4,$5,0,0,0,0,0,0,0,0,$6,0,$6,now())
				ON CONFLICT (month, provider_kind, provider_name, template_name, spot) DO UPDATE SET
					disk_cost_usd      = cloud_usage_monthly.disk_cost_usd + EXCLUDED.disk_cost_usd,
					estimated_cost_usd = cloud_usage_monthly.estimated_cost_usd + EXCLUDED.estimated_cost_usd,
					updated_at         = now()`,
					month, in.ProviderKind, in.ProviderName, in.TemplateName, in.Spot, diskCost); qerr != nil {
					return qerr
				}
			}
		}
		reported = true
		return nil
	})
	return reported, err
}

func (s *Store) settleUnbilledResourcesOn(ctx context.Context, tx pgx.Tx, byProvider bool, targetID int64) error {
	instSQL := `SELECT ci.id, ci.state, ci.termination_reason, ci.jobs_executed,
		coalesce((SELECT sum(greatest(extract(epoch FROM (coalesce(a.finished_at, now()) - a.started_at)), 0))::bigint
			FROM attempts a WHERE a.runner_id = ci.runner_id), 0),
		p.kind, p.name, t.name
		FROM cloud_instances ci
		JOIN cloud_providers p ON p.id = ci.provider_id
		JOIN cloud_templates t ON t.id = ci.template_id
		WHERE ci.template_id=$1 AND ci.state IN (` + terminalInstanceStatesSQL + `) AND ci.billed_reported=false
		ORDER BY ci.id`
	diskSQL := `SELECT d.id, p.kind, p.name, t.name, t.spot
		FROM cloud_cache_disks d
		JOIN cloud_providers p ON p.id = d.provider_id
		JOIN cloud_templates t ON t.id = d.template_id
		WHERE d.template_id=$1 AND d.state IN ('deleted','failed') AND d.billed_reported=false
		ORDER BY d.id`
	if byProvider {
		instSQL = `SELECT ci.id, ci.state, ci.termination_reason, ci.jobs_executed,
			coalesce((SELECT sum(greatest(extract(epoch FROM (coalesce(a.finished_at, now()) - a.started_at)), 0))::bigint
				FROM attempts a WHERE a.runner_id = ci.runner_id), 0),
			p.kind, p.name, t.name
			FROM cloud_instances ci
			JOIN cloud_providers p ON p.id = ci.provider_id
			JOIN cloud_templates t ON t.id = ci.template_id
			WHERE ci.provider_id=$1 AND ci.state IN (` + terminalInstanceStatesSQL + `) AND ci.billed_reported=false
			ORDER BY ci.id`
		diskSQL = `SELECT d.id, p.kind, p.name, t.name, t.spot
			FROM cloud_cache_disks d
			JOIN cloud_providers p ON p.id = d.provider_id
			JOIN cloud_templates t ON t.id = d.template_id
			WHERE d.provider_id=$1 AND d.state IN ('deleted','failed') AND d.billed_reported=false
			ORDER BY d.id`
	}

	rows, err := tx.Query(ctx, instSQL, targetID)
	if err != nil {
		return err
	}
	var instReports []UsageReportInput
	for rows.Next() {
		var (
			id         int64
			state      InstanceState
			termReason string
			jobsExec   int
			execSec    int64
			provKind   string
			provName   string
			tplName    string
		)
		if err := rows.Scan(&id, &state, &termReason, &jobsExec, &execSec, &provKind, &provName, &tplName); err != nil {
			rows.Close()
			return err
		}
		instReports = append(instReports, UsageReportInput{
			InstanceID:   id,
			ProviderKind: provKind,
			ProviderName: provName,
			TemplateName: tplName,
			Failed:       state == InstanceFailed || termReason == reasonBootTimeout,
			Preempted:    termReason == reasonPreempted,
			JobsExecuted: jobsExec,
			ExecSeconds:  execSec,
		})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	drows, err := tx.Query(ctx, diskSQL, targetID)
	if err != nil {
		return err
	}
	var diskReports []CacheDiskUsageReportInput
	for drows.Next() {
		var r CacheDiskUsageReportInput
		if err := drows.Scan(&r.DiskID, &r.ProviderKind, &r.ProviderName, &r.TemplateName, &r.Spot); err != nil {
			drows.Close()
			return err
		}
		diskReports = append(diskReports, r)
	}
	drows.Close()
	if err := drows.Err(); err != nil {
		return err
	}

	txStore := s.WithTx(tx)
	for _, r := range instReports {
		if _, err := txStore.RecordMonthlyUsage(ctx, r); err != nil {
			return err
		}
	}
	for _, r := range diskReports {
		if _, err := txStore.RecordCacheDiskMonthlyUsage(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

const (
	listMonthlyUsageRecentSQL = `WITH RECURSIVE recent_months AS (
			(SELECT month FROM cloud_usage_monthly ORDER BY month DESC LIMIT 1)
			UNION ALL
			SELECT next_m.month
			FROM recent_months r
			CROSS JOIN LATERAL (
				SELECT u.month
				FROM cloud_usage_monthly u
				WHERE u.month < r.month
				ORDER BY u.month DESC
				LIMIT 1
			) next_m
		),
		bounded_months AS (
			SELECT month FROM recent_months LIMIT $1
		)
		SELECT u.month, u.provider_kind, u.provider_name, u.template_name, u.spot,
			u.launches, u.failures, u.preemptions, u.jobs_executed, u.runtime_seconds, u.exec_seconds,
			u.compute_cost_usd, u.license_cost_usd, u.disk_cost_usd, u.ip_cost_usd, u.estimated_cost_usd, u.updated_at
		FROM bounded_months m
		JOIN cloud_usage_monthly u ON u.month = m.month
		ORDER BY u.month DESC, u.provider_kind, u.provider_name, u.template_name, u.spot`

	purgeExpiredInstancesSQL = `WITH batch AS (
			SELECT id FROM cloud_instances
			WHERE state IN (` + terminalInstanceStatesSQL + `)
			  AND billed_reported=true
			  AND terminated_at < $1
			ORDER BY terminated_at
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		DELETE FROM cloud_instances ci
		USING batch b
		WHERE ci.id = b.id`

	purgeDeletedCacheDisksSQL = `WITH batch AS (
			SELECT id FROM cloud_cache_disks
			WHERE state IN ('deleted','failed')
			  AND billed_reported=true
			  AND deleted_at < $1
			ORDER BY deleted_at
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		DELETE FROM cloud_cache_disks d
		USING batch b
		WHERE d.id = b.id`
)

// ListMonthlyUsage 查询月度用量汇总；month 为空时返回最近 24 个有记录的月份（按月份倒序），指定 month 时返回该月全部明细。
func (s *Store) ListMonthlyUsage(ctx context.Context, month string) ([]MonthlyUsage, error) {
	return s.listMonthlyUsage(ctx, month, defaultMonthlyUsageMonths)
}

func (s *Store) listMonthlyUsage(ctx context.Context, month string, maxMonths int) ([]MonthlyUsage, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if month != "" {
		rows, err = s.runner().Query(ctx, `SELECT month, provider_kind, provider_name, template_name, spot,
			launches, failures, preemptions, jobs_executed, runtime_seconds, exec_seconds,
			compute_cost_usd, license_cost_usd, disk_cost_usd, ip_cost_usd, estimated_cost_usd, updated_at
			FROM cloud_usage_monthly
			WHERE month=$1
			ORDER BY provider_kind, provider_name, template_name, spot`, month)
	} else {
		if maxMonths <= 0 {
			maxMonths = defaultMonthlyUsageMonths
		}
		rows, err = s.runner().Query(ctx, listMonthlyUsageRecentSQL, maxMonths)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []MonthlyUsage
	for rows.Next() {
		var u MonthlyUsage
		if err := rows.Scan(&u.Month, &u.ProviderKind, &u.ProviderName, &u.TemplateName, &u.Spot,
			&u.Launches, &u.Failures, &u.Preemptions, &u.JobsExecuted, &u.RuntimeSeconds, &u.ExecSeconds,
			&u.ComputeCostUSD, &u.LicenseCostUSD, &u.DiskCostUSD, &u.IPCostUSD,
			&u.EstimatedCostUSD, &u.UpdatedAt); err != nil {
			return nil, err
		}
		list = append(list, u)
	}
	return list, rows.Err()
}

// Purge 实现 retention.Purger：按有界批次删除超过保留期且已完成月度结算的终态云实例、标记超期闲置缓存盘待删并清理过期终态盘记录，以及已归档、已吊销且无在途任务的临时 Runner。
func (s *Store) Purge(ctx context.Context, cutoff time.Time) (map[string]int64, error) {
	return s.purgeBatched(ctx, cutoff, defaultPurgeBatchSize)
}

func (s *Store) purgeBatched(ctx context.Context, cutoff time.Time, batchSize int) (map[string]int64, error) {
	if batchSize <= 0 {
		batchSize = defaultPurgeBatchSize
	}
	deleted := map[string]int64{}
	var errs []error

	if n, err := s.purgeExpiredInstances(ctx, cutoff, batchSize); n > 0 || err != nil {
		if n > 0 {
			deleted["cloud_instances"] = n
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("清理过期云实例：%w", err))
		}
	}

	if n, err := s.expireIdleCacheDisks(ctx, cutoff, batchSize); n > 0 || err != nil {
		if n > 0 {
			deleted["cloud_cache_disks_expired"] = n
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("标记过期缓存数据盘：%w", err))
		}
	}

	if n, err := s.purgeDeletedCacheDisks(ctx, cutoff, batchSize); n > 0 || err != nil {
		if n > 0 {
			deleted["cloud_cache_disks"] = n
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("清理过期缓存数据盘记录：%w", err))
		}
	}

	if n, err := s.purgeEphemeralRunners(ctx, cutoff, batchSize); n > 0 || err != nil {
		if n > 0 {
			deleted["ephemeral_runners"] = n
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("清理归档临时 Runner：%w", err))
		}
	}

	return deleted, errors.Join(errs...)
}

func (s *Store) purgeExpiredInstances(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	var total int64
	for {
		tag, err := s.runner().Exec(ctx, purgeExpiredInstancesSQL, cutoff, batchSize)
		if err != nil {
			return total, err
		}
		n := tag.RowsAffected()
		total += n
		if n < int64(batchSize) {
			return total, nil
		}
	}
}

func (s *Store) expireIdleCacheDisks(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	var total int64
	for {
		tag, err := s.runner().Exec(ctx, `WITH batch AS (
				SELECT id FROM cloud_cache_disks
				WHERE state='idle' AND last_used_at < $1
				ORDER BY last_used_at
				LIMIT $3
				FOR UPDATE SKIP LOCKED
			)
			UPDATE cloud_cache_disks d
			SET state='deleting', cooldown_until=NULL, deletion_reason=$2
			FROM batch b
			WHERE d.id = b.id`, cutoff, DiskDeletionIdleExpired, batchSize)
		if err != nil {
			return total, err
		}
		n := tag.RowsAffected()
		total += n
		if n < int64(batchSize) {
			return total, nil
		}
	}
}

func (s *Store) purgeDeletedCacheDisks(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	var total int64
	for {
		tag, err := s.runner().Exec(ctx, purgeDeletedCacheDisksSQL, cutoff, batchSize)
		if err != nil {
			return total, err
		}
		n := tag.RowsAffected()
		total += n
		if n < int64(batchSize) {
			return total, nil
		}
	}
}

func (s *Store) purgeEphemeralRunners(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	var total int64
	for {
		var (
			selectedCount int
			batchDeleted  int64
		)
		err := s.tx(ctx, func(tx pgx.Tx) error {
			ids, qerr := store.QueryIDs(ctx, tx, `SELECT r.id
				FROM runners r
				JOIN ci_runners c ON c.runner_id=r.id
				WHERE c.ephemeral=true
					AND c.archived_at < $1
					AND r.state=$2
					AND NOT EXISTS (
						SELECT 1 FROM jobs j
						JOIN attempts a ON a.id=j.current_attempt_id
						WHERE j.state='running' AND a.runner_id=r.id
					)
				ORDER BY r.id
				LIMIT $3
				FOR UPDATE OF r SKIP LOCKED`, cutoff, store.RunnerRevoked, batchSize)
			if qerr != nil || len(ids) == 0 {
				return qerr
			}
			selectedCount = len(ids)
			// 删除 Runner 前回填 attempts.runner_name 及机型规格，满足 attempts_runner_known 约束并保留历史执行画像。
			if _, qerr = tx.Exec(ctx, `UPDATE attempts a SET
				runner_name = coalesce(a.runner_name, r.name),
				runner_cpu = coalesce(a.runner_cpu, nullif(ci.cpu, 0), (c.capacity->'nominal'->>'cpu')::double precision, (c.capacity->'machine'->>'cpu')::double precision),
				machine_type = coalesce(a.machine_type, nullif(btrim(t.provider_config->>'machine_type'), ''), nullif(btrim(t.name), ''))
				FROM runners r
				LEFT JOIN ci_runners c ON c.runner_id=r.id
				LEFT JOIN cloud_instances ci ON ci.id=c.cloud_instance_id
				LEFT JOIN cloud_templates t ON t.id=ci.template_id
				WHERE a.runner_id=r.id AND a.runner_id=ANY($1)
				  AND (a.runner_name IS NULL OR a.runner_cpu IS NULL OR a.machine_type IS NULL)`, ids); qerr != nil {
				return qerr
			}
			if _, qerr = tx.Exec(ctx, `DELETE FROM auth_nonces WHERE runner_id=ANY($1)`, ids); qerr != nil {
				return qerr
			}
			if _, qerr = tx.Exec(ctx, `UPDATE enrollment_tokens SET runner_id=NULL WHERE runner_id=ANY($1)`, ids); qerr != nil {
				return qerr
			}
			rtag, qerr := tx.Exec(ctx, `DELETE FROM runners WHERE id=ANY($1)`, ids)
			if qerr != nil {
				return qerr
			}
			batchDeleted = rtag.RowsAffected()
			return nil
		})
		if err != nil {
			return total, err
		}
		total += batchDeleted
		if selectedCount < batchSize || batchDeleted == 0 {
			return total, nil
		}
	}
}

func validateZoneHealthKey(providerID, templateID int64, zone string) (string, error) {
	if providerID <= 0 || templateID <= 0 {
		return "", errors.New("记录可用区健康度需要有效的云账号与模板 ID")
	}
	zone = strings.TrimSpace(zone)
	if zone == "" {
		return "", errors.New("记录可用区健康度需要非空可用区名称")
	}
	return zone, nil
}

// RecordZoneStockout 记录一次可用区缺货或配额不足；超过 24 小时窗口时自动重置旧计数再加 1。
func (s *Store) RecordZoneStockout(ctx context.Context, providerID, templateID int64, zone string, at time.Time) error {
	zone, err := validateZoneHealthKey(providerID, templateID, zone)
	if err != nil {
		return err
	}
	if at.IsZero() {
		at = time.Now()
	}
	cutoff := at.Add(-zoneHealthWindow)
	_, err = s.runner().Exec(ctx, `INSERT INTO cloud_zone_health (
		provider_id, template_id, zone, stockout_count, last_stockout_at, updated_at
	) VALUES ($1,$2,$3,1,$4,$4)
	ON CONFLICT (provider_id, template_id, zone) DO UPDATE SET
		stockout_count = CASE
			WHEN cloud_zone_health.last_stockout_at IS NULL OR cloud_zone_health.last_stockout_at < $5 THEN 1
			ELSE cloud_zone_health.stockout_count + 1
		END,
		last_stockout_at = GREATEST(coalesce(cloud_zone_health.last_stockout_at, $4), $4),
		updated_at = GREATEST(cloud_zone_health.updated_at, $4)`,
		providerID, templateID, zone, at, cutoff)
	return err
}

// RecordZonePreempt 记录一次可用区 Spot 抢占；超过 24 小时窗口时自动重置旧计数再加 1。
func (s *Store) RecordZonePreempt(ctx context.Context, providerID, templateID int64, zone string, at time.Time) error {
	zone, err := validateZoneHealthKey(providerID, templateID, zone)
	if err != nil {
		return err
	}
	if at.IsZero() {
		at = time.Now()
	}
	cutoff := at.Add(-zoneHealthWindow)
	_, err = s.runner().Exec(ctx, `INSERT INTO cloud_zone_health (
		provider_id, template_id, zone, preempt_count, last_preempt_at, updated_at
	) VALUES ($1,$2,$3,1,$4,$4)
	ON CONFLICT (provider_id, template_id, zone) DO UPDATE SET
		preempt_count = CASE
			WHEN cloud_zone_health.last_preempt_at IS NULL OR cloud_zone_health.last_preempt_at < $5 THEN 1
			ELSE cloud_zone_health.preempt_count + 1
		END,
		last_preempt_at = GREATEST(coalesce(cloud_zone_health.last_preempt_at, $4), $4),
		updated_at = GREATEST(cloud_zone_health.updated_at, $4)`,
		providerID, templateID, zone, at, cutoff)
	return err
}

// RecordZoneSuccess 记录一次可用区建机成功；超过 24 小时窗口时自动重置旧计数再加 1。
func (s *Store) RecordZoneSuccess(ctx context.Context, providerID, templateID int64, zone string, at time.Time) error {
	zone, err := validateZoneHealthKey(providerID, templateID, zone)
	if err != nil {
		return err
	}
	if at.IsZero() {
		at = time.Now()
	}
	cutoff := at.Add(-zoneHealthWindow)
	_, err = s.runner().Exec(ctx, `INSERT INTO cloud_zone_health (
		provider_id, template_id, zone, success_count, last_success_at, updated_at
	) VALUES ($1,$2,$3,1,$4,$4)
	ON CONFLICT (provider_id, template_id, zone) DO UPDATE SET
		success_count = CASE
			WHEN cloud_zone_health.last_success_at IS NULL OR cloud_zone_health.last_success_at < $5 THEN 1
			ELSE cloud_zone_health.success_count + 1
		END,
		last_success_at = GREATEST(coalesce(cloud_zone_health.last_success_at, $4), $4),
		updated_at = GREATEST(cloud_zone_health.updated_at, $4)`,
		providerID, templateID, zone, at, cutoff)
	return err
}

// ListZoneHealth 列出指定云账号与模板下的可用区健康度统计。
func (s *Store) ListZoneHealth(ctx context.Context, providerID, templateID int64) ([]ZoneHealth, error) {
	rows, err := s.runner().Query(ctx, `SELECT provider_id, template_id, zone,
		stockout_count, preempt_count, success_count, last_stockout_at, last_preempt_at, last_success_at, updated_at
		FROM cloud_zone_health
		WHERE provider_id=$1 AND template_id=$2
		ORDER BY zone`, providerID, templateID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectZoneHealth(rows)
}

// ListZoneHealthByTemplates 批量读取指定模板集合的可用区健康度统计。
func (s *Store) ListZoneHealthByTemplates(ctx context.Context, templateIDs []int64) ([]ZoneHealth, error) {
	return queryZoneHealthByTemplates(ctx, s.runner(), templateIDs)
}

func queryZoneHealthByTemplates(ctx context.Context, q store.Querier, templateIDs []int64) ([]ZoneHealth, error) {
	if len(templateIDs) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT provider_id, template_id, zone,
		stockout_count, preempt_count, success_count, last_stockout_at, last_preempt_at, last_success_at, updated_at
		FROM cloud_zone_health
		WHERE template_id=ANY($1)
		ORDER BY template_id, zone`, templateIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectZoneHealth(rows)
}

func collectZoneHealth(rows pgx.Rows) ([]ZoneHealth, error) {
	var list []ZoneHealth
	for rows.Next() {
		var h ZoneHealth
		if err := rows.Scan(&h.ProviderID, &h.TemplateID, &h.Zone,
			&h.StockoutCount, &h.PreemptCount, &h.SuccessCount,
			&h.LastStockoutAt, &h.LastPreemptAt, &h.LastSuccessAt, &h.UpdatedAt); err != nil {
			return nil, err
		}
		list = append(list, h)
	}
	return list, rows.Err()
}
