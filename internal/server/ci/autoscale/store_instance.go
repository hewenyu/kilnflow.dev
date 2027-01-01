package autoscale

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const instanceCols = `id, provider_id, template_id, name, zone, provider_ref, request_id,
	runner_id, state, spot, cpu, boot_disk_size_gb, hourly_cost_usd,
	os_license_per_vcpu_hourly_usd, disk_gb_monthly_usd, ephemeral_ip_hourly_usd, min_billing_seconds,
	trigger_reason, termination_reason,
	jobs_executed, billed_reported, created_at, booted_at, terminated_at, zone_fallback_note, last_error`

const instanceSelectCols = `ci.id, ci.provider_id, ci.template_id, ci.name, ci.zone, ci.provider_ref, ci.request_id,
	ci.runner_id, ci.state, ci.spot, ci.cpu, ci.boot_disk_size_gb, ci.hourly_cost_usd,
	ci.os_license_per_vcpu_hourly_usd, ci.disk_gb_monthly_usd, ci.ephemeral_ip_hourly_usd, ci.min_billing_seconds,
	ci.trigger_reason, ci.termination_reason,
	ci.jobs_executed, ci.billed_reported, ci.created_at, ci.booted_at, ci.terminated_at, ci.zone_fallback_note, ci.last_error,
	d.id, coalesce(d.name, '')`

const instanceFromSQL = `FROM cloud_instances ci LEFT JOIN cloud_cache_disks d ON d.attached_instance_id = ci.id`

func scanInstance(row pgx.Row) (*CloudInstance, error) {
	var inst CloudInstance
	err := row.Scan(&inst.ID, &inst.ProviderID, &inst.TemplateID, &inst.Name, &inst.Zone, &inst.ProviderRef,
		&inst.RequestID, &inst.RunnerID, &inst.State, &inst.Spot, &inst.CPU, &inst.BootDiskSizeGB, &inst.HourlyCostUSD,
		&inst.OSLicensePerVCPUHourlyUSD, &inst.DiskGBMonthlyUSD, &inst.EphemeralIPHourlyUSD, &inst.MinBillingSeconds,
		&inst.TriggerReason, &inst.TerminationReason, &inst.JobsExecuted, &inst.BilledReported,
		&inst.CreatedAt, &inst.BootedAt, &inst.TerminatedAt, &inst.ZoneFallbackNote, &inst.LastError)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &inst, nil
}

func scanInstanceWithDisk(row pgx.Row) (*CloudInstance, error) {
	var inst CloudInstance
	err := row.Scan(&inst.ID, &inst.ProviderID, &inst.TemplateID, &inst.Name, &inst.Zone, &inst.ProviderRef,
		&inst.RequestID, &inst.RunnerID, &inst.State, &inst.Spot, &inst.CPU, &inst.BootDiskSizeGB, &inst.HourlyCostUSD,
		&inst.OSLicensePerVCPUHourlyUSD, &inst.DiskGBMonthlyUSD, &inst.EphemeralIPHourlyUSD, &inst.MinBillingSeconds,
		&inst.TriggerReason, &inst.TerminationReason, &inst.JobsExecuted, &inst.BilledReported,
		&inst.CreatedAt, &inst.BootedAt, &inst.TerminatedAt, &inst.ZoneFallbackNote, &inst.LastError,
		&inst.CacheDiskID, &inst.CacheDiskName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &inst, nil
}

// CreateInstanceIntent 在同一事务中写入 creating 状态的云实例意图和绑定实例名称的一次性注册令牌。
func (s *Store) CreateInstanceIntent(ctx context.Context, in CreateInstanceIntentInput) (inst *CloudInstance, enrollToken string, expiresAt time.Time, err error) {
	if in.ProviderID <= 0 || in.TemplateID <= 0 {
		return nil, "", time.Time{}, errors.New("创建实例意图需要有效的云账号与模板 ID")
	}
	if in.Name == "" {
		return nil, "", time.Time{}, errors.New("实例名称不能为空")
	}
	if in.CPU < 0 || in.BootDiskSizeGB < 0 || in.HourlyCostUSD < 0 ||
		in.OSLicensePerVCPUHourlyUSD < 0 || in.DiskGBMonthlyUSD < 0 ||
		in.EphemeralIPHourlyUSD < 0 || in.MinBillingSeconds < 0 {
		return nil, "", time.Time{}, errors.New("实例规格与计费单价快照不能为负数")
	}
	pool := in.Pool
	if pool == "" {
		pool = store.DefaultPool
	}
	ttl := in.EnrollTokenTTL
	if ttl <= 0 {
		ttl = defaultEnrollTokenTTL
	}
	tok := "kiln-enroll-" + randtoken.New(24)
	exp := time.Now().Add(ttl)

	err = s.tx(ctx, func(tx pgx.Tx) error {
		var (
			provEnabled bool
			provRev     int64
		)
		if qerr := tx.QueryRow(ctx, `SELECT enabled, config_revision FROM cloud_providers WHERE id=$1 FOR SHARE`, in.ProviderID).
			Scan(&provEnabled, &provRev); errors.Is(qerr, pgx.ErrNoRows) {
			return ErrNotFound
		} else if qerr != nil {
			return qerr
		}
		if !provEnabled || (in.ExpectedProviderRevision > 0 && provRev != in.ExpectedProviderRevision) {
			return ErrConfigChanged
		}

		var (
			tplProviderID int64
			tplScaleMode  ScaleMode
			tplRev        int64
		)
		if qerr := tx.QueryRow(ctx, `SELECT provider_id, scale_mode, config_revision FROM cloud_templates WHERE id=$1 FOR SHARE`, in.TemplateID).
			Scan(&tplProviderID, &tplScaleMode, &tplRev); errors.Is(qerr, pgx.ErrNoRows) {
			return ErrNotFound
		} else if qerr != nil {
			return qerr
		}
		if tplProviderID != in.ProviderID || tplScaleMode == ScaleModeOff || (in.ExpectedTemplateRevision > 0 && tplRev != in.ExpectedTemplateRevision) {
			return ErrConfigChanged
		}

		created, qerr := scanInstance(tx.QueryRow(ctx, `INSERT INTO cloud_instances (
			provider_id, template_id, name, request_id, state, spot,
			cpu, boot_disk_size_gb, hourly_cost_usd, os_license_per_vcpu_hourly_usd,
			disk_gb_monthly_usd, ephemeral_ip_hourly_usd, min_billing_seconds, trigger_reason
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) RETURNING `+instanceCols,
			in.ProviderID, in.TemplateID, in.Name, in.RequestID, InstanceCreating, in.Spot,
			in.CPU, in.BootDiskSizeGB, in.HourlyCostUSD, in.OSLicensePerVCPUHourlyUSD,
			in.DiskGBMonthlyUSD, in.EphemeralIPHourlyUSD, in.MinBillingSeconds, in.TriggerReason))
		if qerr != nil {
			return qerr
		}
		if _, qerr = tx.Exec(ctx, `INSERT INTO enrollment_tokens (
			token_hash, pool, kind, expires_at, ephemeral, spot, bound_name, cloud_instance_id
		) VALUES ($1,$2,$3,$4,true,$5,$6,$7)`,
			auth.HashEnrollToken(tok), pool, store.RunnerKindCI, exp, in.Spot, in.Name, created.ID); qerr != nil {
			return fmt.Errorf("写入弹性注册令牌：%w", qerr)
		}
		inst = created
		return nil
	})
	if err != nil {
		return nil, "", time.Time{}, err
	}
	return inst, tok, exp, nil
}

// GetInstance 按 ID 读取云实例。
func (s *Store) GetInstance(ctx context.Context, id int64) (*CloudInstance, error) {
	return scanInstanceWithDisk(s.runner().QueryRow(ctx, `SELECT `+instanceSelectCols+` `+instanceFromSQL+` WHERE ci.id=$1`, id))
}

// GetInstanceByName 按名称读取云实例。
func (s *Store) GetInstanceByName(ctx context.Context, name string) (*CloudInstance, error) {
	return scanInstanceWithDisk(s.runner().QueryRow(ctx, `SELECT `+instanceSelectCols+` `+instanceFromSQL+` WHERE ci.name=$1`, name))
}

// ListActiveInstances 返回所有尚未进入终态的活跃云实例。
func (s *Store) ListActiveInstances(ctx context.Context) ([]CloudInstance, error) {
	rows, err := s.runner().Query(ctx, `SELECT `+instanceSelectCols+` `+instanceFromSQL+`
		WHERE ci.state IN (`+activeInstanceStatesSQL+`) ORDER BY ci.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectInstances(rows)
}

// ListRecentInstances 按创建时间倒序返回最近的云实例记录。
func (s *Store) ListRecentInstances(ctx context.Context, limit int) ([]CloudInstance, error) {
	if limit <= 0 {
		limit = defaultRecentInstLimit
	}
	rows, err := s.runner().Query(ctx, `SELECT `+instanceSelectCols+` `+instanceFromSQL+` ORDER BY ci.created_at DESC, ci.id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectInstances(rows)
}

func collectInstances(rows pgx.Rows) ([]CloudInstance, error) {
	var list []CloudInstance
	for rows.Next() {
		inst, err := scanInstanceWithDisk(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *inst)
	}
	return list, rows.Err()
}

// UpdateInstanceRequestID 更新创建中实例的请求幂等标识（供多区回退复用同一实例意图行）。
func (s *Store) UpdateInstanceRequestID(ctx context.Context, instanceID int64, requestID string) error {
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_instances
		SET request_id=$2
		WHERE id=$1 AND state='creating'`, instanceID, requestID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkTransitionErr(ctx, s.runner(), instanceID)
	}
	return nil
}

func (s *Store) checkTransitionErr(ctx context.Context, q store.Querier, id int64) error {
	var exists bool
	if err := q.QueryRow(ctx, `SELECT exists(SELECT 1 FROM cloud_instances WHERE id=$1)`, id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	return ErrInvalidTransition
}

// MarkInstanceBooting 将创建中的云实例推进为 booting 并记录可用区与云端引用。
func (s *Store) MarkInstanceBooting(ctx context.Context, id int64, zone, providerRef string) error {
	return s.MarkInstanceBootingWithFallbackNote(ctx, id, zone, providerRef, "")
}

// MarkInstanceBootingWithFallbackNote 将创建中的云实例推进为 booting，记录可用区、云端引用与跨区回退轨迹且清空错误。
func (s *Store) MarkInstanceBootingWithFallbackNote(ctx context.Context, id int64, zone, providerRef, zoneFallbackNote string) error {
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_instances
		SET state='booting', zone=$2, provider_ref=$3, zone_fallback_note=$4, booted_at=coalesce(booted_at, now()), last_error=''
		WHERE id=$1 AND state='creating'`, id, zone, providerRef, zoneFallbackNote)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkTransitionErr(ctx, s.runner(), id)
	}
	return nil
}

// AttachInstanceCloudRef 在实例已进入 booting/online/draining/deleting 时补写可用区与云端引用。
func (s *Store) AttachInstanceCloudRef(ctx context.Context, id int64, zone, providerRef string) error {
	return s.AttachInstanceCloudRefWithFallbackNote(ctx, id, zone, providerRef, "")
}

// AttachInstanceCloudRefWithFallbackNote 在实例已进入活跃状态时补写可用区、云端引用与跨区回退轨迹且清空错误。
func (s *Store) AttachInstanceCloudRefWithFallbackNote(ctx context.Context, id int64, zone, providerRef, zoneFallbackNote string) error {
	_, err := s.runner().Exec(ctx, `UPDATE cloud_instances
		SET zone=coalesce(nullif(zone, ''), $2),
			provider_ref=coalesce(nullif(provider_ref, ''), $3),
			zone_fallback_note=CASE WHEN $4<>'' THEN $4 ELSE zone_fallback_note END,
			last_error=''
		WHERE id=$1 AND state IN ('booting','online','draining','deleting')`, id, zone, providerRef, zoneFallbackNote)
	return err
}

// SetInstanceLastError 记录云实例最近一次操作错误。
func (s *Store) SetInstanceLastError(ctx context.Context, id int64, lastErr string) error {
	_, err := s.runner().Exec(ctx, `UPDATE cloud_instances SET last_error=$2 WHERE id=$1`, id, lastErr)
	return err
}

// FinalizeTerminatedInstance 在单个事务中将云实例标记为 terminated，作废绑定令牌、吊销归档临时 Runner，并按默认兼容策略解绑关联缓存数据盘。
func (s *Store) FinalizeTerminatedInstance(ctx context.Context, id int64, reason string, terminatedAt time.Time) (*CloudInstance, error) {
	return s.FinalizeTerminatedInstanceWithDiskPolicy(ctx, id, reason, terminatedAt, true)
}

// FinalizeTerminatedInstanceWithDiskPolicy 在单个事务中终止云实例并按模板与调用方提供的驱动兼容策略解绑关联缓存数据盘。
func (s *Store) FinalizeTerminatedInstanceWithDiskPolicy(ctx context.Context, id int64, reason string, terminatedAt time.Time, diskCompatible bool) (*CloudInstance, error) {
	if terminatedAt.IsZero() {
		terminatedAt = time.Now()
	}
	var inst *CloudInstance
	err := s.tx(ctx, func(tx pgx.Tx) error {
		got, qerr := scanInstance(tx.QueryRow(ctx, `UPDATE cloud_instances
			SET state='terminated',
				termination_reason=CASE
					WHEN termination_reason='preempted' THEN termination_reason
					WHEN $2='preempted' OR ($2<>'' AND termination_reason='') THEN $2
					ELSE termination_reason
				END,
				terminated_at=coalesce(terminated_at, $3)
			WHERE id=$1 AND state NOT IN (`+terminalInstanceStatesSQL+`)
			RETURNING `+instanceCols, id, reason, terminatedAt))
		if errors.Is(qerr, ErrNotFound) {
			got, qerr = scanInstanceWithDisk(tx.QueryRow(ctx, `SELECT `+instanceSelectCols+` `+instanceFromSQL+` WHERE ci.id=$1`, id))
			if qerr != nil {
				return qerr
			}
			inst = got
			return nil
		}
		if qerr != nil {
			return qerr
		}
		if _, qerr = tx.Exec(ctx, `UPDATE enrollment_tokens
			SET used_at=coalesce(used_at, now())
			WHERE cloud_instance_id=$1 AND used_at IS NULL`, id); qerr != nil {
			return qerr
		}
		var runnerID int64
		if got.RunnerID != nil {
			runnerID = *got.RunnerID
		}
		if _, qerr = tx.Exec(ctx, `UPDATE runners
			SET state=$1, drain=true
			WHERE id=$2 OR id IN (SELECT runner_id FROM ci_runners WHERE cloud_instance_id=$3)`,
			store.RunnerRevoked, runnerID, id); qerr != nil {
			return qerr
		}
		if _, qerr = tx.Exec(ctx, `UPDATE ci_runners
			SET archived_at=coalesce(archived_at, now())
			WHERE runner_id=$1 OR cloud_instance_id=$2`, runnerID, id); qerr != nil {
			return qerr
		}
		if qerr = s.finalizeAttachedCacheDisk(ctx, tx, got, terminatedAt, diskCompatible); qerr != nil {
			return qerr
		}
		inst = got
		return nil
	})
	return inst, err
}

func (s *Store) finalizeAttachedCacheDisk(ctx context.Context, tx pgx.Tx, inst *CloudInstance, terminatedAt time.Time, diskCompatible bool) error {
	var (
		diskID       int64
		diskProvID   int64
		tplID        int64
		sizeGB       int
		archKey      string
		state        CacheDiskState
		bootFailures int
	)
	err := tx.QueryRow(ctx, `SELECT id, provider_id, template_id, size_gb, arch_key, state, boot_failures
		FROM cloud_cache_disks
		WHERE attached_instance_id=$1
		FOR UPDATE`, inst.ID).Scan(&diskID, &diskProvID, &tplID, &sizeGB, &archKey, &state, &bootFailures)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	if state == CacheDiskCreating {
		if inst.Zone == "" {
			_, err = tx.Exec(ctx, `UPDATE cloud_cache_disks
				SET state='failed',
					attached_instance_id=NULL,
					cooldown_until=NULL,
					deleted_at=coalesce(deleted_at, $2),
					billed_reported=(provider_ref=''),
					deletion_reason=CASE WHEN provider_ref='' AND deletion_reason='' THEN $3 ELSE deletion_reason END,
					last_error=CASE WHEN last_error='' THEN '实例未建出即终止' ELSE last_error END
				WHERE id=$1`, diskID, terminatedAt, DiskDeletionCreateFailed)
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE cloud_cache_disks
			SET state='deleting',
				attached_instance_id=NULL,
				cooldown_until=NULL,
				zone=coalesce(nullif(zone, ''), $2),
				last_error=CASE WHEN last_error='' THEN '实例终止时缓存盘未完成挂载确认，转待清理' ELSE last_error END
			WHERE id=$1`, diskID, inst.Zone)
		return err
	}

	compatible := false
	if diskCompatible {
		if strings.TrimSpace(archKey) != "" {
			err = tx.QueryRow(ctx, `SELECT exists(
				SELECT 1 FROM cloud_templates
				WHERE provider_id=$1
					AND cache_disk_enabled=true
					AND cache_disk_size_gb=$2
					AND coalesce(platforms[1], '')=$3
			)`, diskProvID, sizeGB, archKey).Scan(&compatible)
		} else {
			err = tx.QueryRow(ctx, `SELECT exists(
				SELECT 1 FROM cloud_templates
				WHERE id=$1
					AND provider_id=$2
					AND cache_disk_enabled=true
					AND cache_disk_size_gb=$3
			)`, tplID, diskProvID, sizeGB).Scan(&compatible)
		}
		if err != nil {
			return err
		}
	}

	if inst.RunnerID != nil {
		var (
			lastRepoID *int64
			rid        int64
		)
		if qerr := tx.QueryRow(ctx, `SELECT r.repo_id
			FROM attempts a
			JOIN jobs j ON j.id=a.job_id
			JOIN runs r ON r.id=j.run_id
			WHERE a.runner_id=$1
			ORDER BY coalesce(a.finished_at, a.started_at) DESC, a.id DESC
			LIMIT 1`, *inst.RunnerID).Scan(&rid); qerr == nil {
			lastRepoID = &rid
		} else if !errors.Is(qerr, pgx.ErrNoRows) {
			return qerr
		}

		nextState := CacheDiskIdle
		deletionReason := ""
		if !compatible {
			nextState = CacheDiskDeleting
			deletionReason = DiskDeletionConfigMismatch
		}
		_, err = tx.Exec(ctx, `UPDATE cloud_cache_disks
			SET state=$2,
				attached_instance_id=NULL,
				boot_failures=0,
				cooldown_until=NULL,
				last_used_at=$3,
				last_repo_id=coalesce($4, last_repo_id),
				deletion_reason=$5,
				last_error=''
			WHERE id=$1`, diskID, nextState, terminatedAt, lastRepoID, deletionReason)
		return err
	}

	newFailures := bootFailures + 1
	nextState := CacheDiskIdle
	deletionReason := ""
	lastErr := ""
	switch {
	case newFailures >= ToxicCacheDiskBootFailureThreshold:
		nextState = CacheDiskDeleting
		deletionReason = DiskDeletionToxic
		lastErr = fmt.Sprintf("连续 %d 次启动未上线，触发毒盘熔断淘汰", newFailures)
	case !compatible:
		nextState = CacheDiskDeleting
		deletionReason = DiskDeletionConfigMismatch
	}
	_, err = tx.Exec(ctx, `UPDATE cloud_cache_disks
		SET state=$2,
			attached_instance_id=NULL,
			boot_failures=$3,
			cooldown_until=NULL,
			deletion_reason=$4,
			last_error=$5
		WHERE id=$1`, diskID, nextState, newFailures, deletionReason, lastErr)
	return err
}

// DrainInstanceAndRunner 在单个事务中将云实例置为 draining（保护已有明确原因与 preempted）、作废未使用注册令牌并将关联 Runner 置为 drain。
func (s *Store) DrainInstanceAndRunner(ctx context.Context, id int64, reason string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		var runnerID *int64
		err := tx.QueryRow(ctx, `UPDATE cloud_instances
			SET state='draining',
				termination_reason=CASE
					WHEN termination_reason='preempted' THEN termination_reason
					WHEN $2='preempted' OR ($2<>'' AND termination_reason='') THEN $2
					ELSE termination_reason
				END
			WHERE id=$1 AND state IN ('creating','booting','online','draining')
			RETURNING runner_id`, id, reason).Scan(&runnerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return s.checkTransitionErr(ctx, tx, id)
		}
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE enrollment_tokens
			SET used_at=coalesce(used_at, now())
			WHERE cloud_instance_id=$1 AND used_at IS NULL`, id); err != nil {
			return err
		}
		var rid int64
		if runnerID != nil {
			rid = *runnerID
		}
		_, err = tx.Exec(ctx, `UPDATE runners
			SET drain=true
			WHERE id=$1 OR id IN (SELECT runner_id FROM ci_runners WHERE cloud_instance_id=$2)`, rid, id)
		return err
	})
}

// ListUnbilledTerminalInstances 返回已进入终态但尚未入账月度用量的云实例。
func (s *Store) ListUnbilledTerminalInstances(ctx context.Context) ([]CloudInstance, error) {
	rows, err := s.runner().Query(ctx, `SELECT `+instanceSelectCols+` `+instanceFromSQL+`
		WHERE ci.state IN (`+terminalInstanceStatesSQL+`) AND ci.billed_reported=false ORDER BY ci.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectInstances(rows)
}

// MarkInstanceDeleting 将实例推进为 deleting（正在调用云端销毁）。
func (s *Store) MarkInstanceDeleting(ctx context.Context, id int64, reason string) error {
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_instances
		SET state='deleting',
			termination_reason=CASE
				WHEN termination_reason='preempted' THEN termination_reason
				WHEN $2='preempted' OR ($2<>'' AND termination_reason='') THEN $2
				ELSE termination_reason
			END
		WHERE id=$1 AND state IN (`+activeInstanceStatesSQL+`)`, id, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkTransitionErr(ctx, s.runner(), id)
	}
	return nil
}

// MarkInstanceFailedAt 以指定终止时间将 creating 状态的实例推进为 failed 终态、记录失败原因并作废绑定注册令牌。
func (s *Store) MarkInstanceFailedAt(ctx context.Context, id int64, reason, lastErr string, terminatedAt time.Time) error {
	return s.MarkInstanceFailedAtWithFallbackNote(ctx, id, reason, lastErr, "", terminatedAt)
}

// MarkInstanceFailedAtWithFallbackNote 以指定终止时间将 creating 实例推进为 failed 终态，同时持久化跨区回退轨迹与失败错误。
func (s *Store) MarkInstanceFailedAtWithFallbackNote(ctx context.Context, id int64, reason, lastErr, zoneFallbackNote string, terminatedAt time.Time) error {
	if terminatedAt.IsZero() {
		terminatedAt = time.Now()
	}
	return s.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE cloud_instances
			SET state='failed',
				termination_reason=CASE
					WHEN termination_reason='preempted' THEN termination_reason
					WHEN $2='preempted' OR ($2<>'' AND termination_reason='') THEN $2
					ELSE termination_reason
				END,
				last_error=$3,
				zone_fallback_note=$4,
				terminated_at=coalesce(terminated_at, $5)
			WHERE id=$1 AND state='creating'`, id, reason, lastErr, zoneFallbackNote, terminatedAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return s.checkTransitionErr(ctx, tx, id)
		}
		_, err = tx.Exec(ctx, `UPDATE enrollment_tokens
			SET used_at=coalesce(used_at, now())
			WHERE cloud_instance_id=$1 AND used_at IS NULL`, id)
		return err
	})
}
