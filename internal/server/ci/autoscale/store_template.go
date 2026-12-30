package autoscale

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const templateCols = `id, provider_id, name, pool, scale_mode, platforms, executors,
	cpu, memory_bytes, max_jobs, nominal_capacity, spot, hourly_cost_usd, os_license_per_vcpu_hourly_usd,
	disk_gb_monthly_usd, ephemeral_ip_hourly_usd, min_billing_seconds, priority, max_instances,
	queue_grace_seconds, idle_timeout_seconds, first_idle_timeout_seconds, fast_idle_timeout_seconds, max_lifetime_seconds,
	cache_disk_enabled, cache_disk_size_gb, config_revision,
	provider_config, cooldown_until, last_error, created_at, updated_at`

func scanTemplate(row pgx.Row) (*CloudTemplate, error) {
	var t CloudTemplate
	err := row.Scan(&t.ID, &t.ProviderID, &t.Name, &t.Pool, &t.ScaleMode, &t.Platforms, &t.Executors,
		&t.CPU, &t.MemoryBytes, &t.MaxJobs, &t.NominalCapacity, &t.Spot, &t.HourlyCostUSD, &t.OSLicensePerVCPUHourlyUSD,
		&t.DiskGBMonthlyUSD, &t.EphemeralIPHourlyUSD, &t.MinBillingSeconds, &t.Priority, &t.MaxInstances,
		&t.QueueGraceSeconds, &t.IdleTimeoutSeconds, &t.FirstIdleTimeoutSeconds, &t.FastIdleTimeoutSeconds, &t.MaxLifetimeSeconds,
		&t.CacheDiskEnabled, &t.CacheDiskSizeGB, &t.ConfigRevision,
		&t.ProviderConfig, &t.CooldownUntil, &t.LastError, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func normalizeTemplateInput(in TemplateInput) (TemplateInput, error) {
	if in.ProviderID <= 0 {
		return in, errors.New("模板必须关联有效的云账号")
	}
	if in.Name == "" {
		return in, errors.New("模板名称不能为空")
	}
	if in.CPU <= 0 || in.MemoryBytes <= 0 {
		return in, errors.New("模板 CPU 与内存规格必须大于 0")
	}
	if in.HourlyCostUSD < 0 {
		return in, errors.New("模板小时单价不能为负数")
	}
	if in.OSLicensePerVCPUHourlyUSD < 0 {
		return in, errors.New("操作系统授权单价不能为负数")
	}
	if in.DiskGBMonthlyUSD < 0 {
		return in, errors.New("磁盘月单价不能为负数")
	}
	if in.EphemeralIPHourlyUSD < 0 {
		return in, errors.New("临时公网 IP 单价不能为负数")
	}
	if in.MinBillingSeconds < 0 {
		return in, errors.New("最低计费时长不能为负数")
	}
	if in.CacheDiskSizeGB < 0 {
		return in, errors.New("缓存数据盘容量不能为负数")
	}
	if in.CacheDiskEnabled && in.CacheDiskSizeGB <= 0 {
		return in, errors.New("启用缓存数据盘时容量必须大于 0")
	}
	if in.FastIdleTimeoutSeconds < 0 {
		return in, errors.New("快速空闲回收超时不能为负数")
	}
	if in.Pool == "" {
		in.Pool = store.DefaultPool
	}
	if in.ScaleMode == "" {
		in.ScaleMode = ScaleModeAuto
	}
	if in.Platforms == nil {
		in.Platforms = []string{}
	}
	if in.Executors == nil {
		in.Executors = []string{}
	}
	if in.MaxJobs == 0 {
		in.MaxJobs = 1
	}
	if in.NominalCapacity && in.MaxJobs != 1 {
		return in, errors.New("仅独占模板（max_jobs = 1）支持按标称套餐匹配容量")
	}
	if in.IdleTimeoutSeconds == 0 {
		in.IdleTimeoutSeconds = defaultIdleTimeoutSec
	}
	if in.FirstIdleTimeoutSeconds == 0 {
		in.FirstIdleTimeoutSeconds = defaultFirstIdleSec
	}
	if in.MaxLifetimeSeconds == 0 {
		in.MaxLifetimeSeconds = defaultMaxLifetimeSec
	}
	in.ProviderConfig = defaultJSONObject(in.ProviderConfig)
	return in, nil
}

func guardNoActiveTemplateResources(ctx context.Context, q store.Querier, templateID int64) error {
	var activeInst int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM cloud_instances
		WHERE template_id=$1 AND state IN (`+activeInstanceStatesSQL+`)`, templateID).Scan(&activeInst); err != nil {
		return err
	}
	if activeInst > 0 {
		return &ActiveInstancesError{Count: activeInst}
	}
	var activeDisks int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM cloud_cache_disks
		WHERE template_id=$1 AND state IN (`+activeCacheDiskStatesSQL+`)`, templateID).Scan(&activeDisks); err != nil {
		return err
	}
	if activeDisks > 0 {
		return &ActiveCacheDisksError{Count: activeDisks}
	}
	return nil
}

func guardTemplateDeleteResources(ctx context.Context, q store.Querier, templateID int64) error {
	var activeInst, unbilledInst int
	if err := q.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE state IN (`+activeInstanceStatesSQL+`)),
		count(*) FILTER (WHERE state IN (`+terminalInstanceStatesSQL+`) AND billed_reported=false)
		FROM cloud_instances WHERE template_id=$1`, templateID).Scan(&activeInst, &unbilledInst); err != nil {
		return err
	}
	if activeInst > 0 {
		return &ActiveInstancesError{Count: activeInst}
	}
	var activeDisks int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM cloud_cache_disks
		WHERE template_id=$1 AND state IN (`+activeCacheDiskStatesSQL+`)`, templateID).Scan(&activeDisks); err != nil {
		return err
	}
	if activeDisks > 0 {
		return &ActiveCacheDisksError{Count: activeDisks}
	}
	if unbilledInst > 0 {
		return &UnbilledInstancesError{Count: unbilledInst}
	}
	return nil
}

// CreateTemplate 创建弹性规格模板。
func (s *Store) CreateTemplate(ctx context.Context, in TemplateInput) (*CloudTemplate, error) {
	in, err := normalizeTemplateInput(in)
	if err != nil {
		return nil, err
	}
	return scanTemplate(s.runner().QueryRow(ctx, `INSERT INTO cloud_templates (
		provider_id, name, pool, scale_mode, platforms, executors,
		cpu, memory_bytes, max_jobs, nominal_capacity, spot, hourly_cost_usd, os_license_per_vcpu_hourly_usd,
		disk_gb_monthly_usd, ephemeral_ip_hourly_usd, min_billing_seconds, priority, max_instances,
		queue_grace_seconds, idle_timeout_seconds, first_idle_timeout_seconds, fast_idle_timeout_seconds, max_lifetime_seconds,
		cache_disk_enabled, cache_disk_size_gb, provider_config
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26) RETURNING `+templateCols,
		in.ProviderID, in.Name, in.Pool, in.ScaleMode, in.Platforms, in.Executors,
		in.CPU, in.MemoryBytes, in.MaxJobs, in.NominalCapacity, in.Spot, in.HourlyCostUSD, in.OSLicensePerVCPUHourlyUSD,
		in.DiskGBMonthlyUSD, in.EphemeralIPHourlyUSD, in.MinBillingSeconds, in.Priority, in.MaxInstances,
		in.QueueGraceSeconds, in.IdleTimeoutSeconds, in.FirstIdleTimeoutSeconds, in.FastIdleTimeoutSeconds, in.MaxLifetimeSeconds,
		in.CacheDiskEnabled, in.CacheDiskSizeGB, in.ProviderConfig))
}

// GetTemplate 按 ID 读取模板。
func (s *Store) GetTemplate(ctx context.Context, id int64) (*CloudTemplate, error) {
	return scanTemplate(s.runner().QueryRow(ctx, `SELECT `+templateCols+` FROM cloud_templates WHERE id=$1`, id))
}

// GetTemplateByName 按名称读取模板。
func (s *Store) GetTemplateByName(ctx context.Context, name string) (*CloudTemplate, error) {
	return scanTemplate(s.runner().QueryRow(ctx, `SELECT `+templateCols+` FROM cloud_templates WHERE name=$1`, name))
}

// ListTemplates 列出全部模板，按优先级与 ID 升序。
func (s *Store) ListTemplates(ctx context.Context) ([]CloudTemplate, error) {
	rows, err := s.runner().Query(ctx, `SELECT `+templateCols+` FROM cloud_templates ORDER BY priority, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectTemplates(rows)
}

// ListTemplatesByProvider 列出指定云账号下的全部模板。
func (s *Store) ListTemplatesByProvider(ctx context.Context, providerID int64) ([]CloudTemplate, error) {
	rows, err := s.runner().Query(ctx, `SELECT `+templateCols+` FROM cloud_templates WHERE provider_id=$1 ORDER BY priority, id`, providerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectTemplates(rows)
}

func collectTemplates(rows pgx.Rows) ([]CloudTemplate, error) {
	var list []CloudTemplate
	for rows.Next() {
		t, err := scanTemplate(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *t)
	}
	return list, rows.Err()
}

// UpdateTemplateGuarded 在单事务内对模板加行锁更新；forbidActive 为 true 时，若存在非终态实例或非终态缓存盘则分别返回 *ActiveInstancesError 或 *ActiveCacheDisksError。
func (s *Store) UpdateTemplateGuarded(ctx context.Context, id int64, in TemplateInput, forbidActive bool) (*CloudTemplate, error) {
	if !forbidActive {
		return s.updateTemplateOn(ctx, s.runner(), id, in)
	}
	var out *CloudTemplate
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var lockedID int64
		if qerr := tx.QueryRow(ctx, `SELECT id FROM cloud_templates WHERE id=$1 FOR UPDATE`, id).Scan(&lockedID); errors.Is(qerr, pgx.ErrNoRows) {
			return ErrNotFound
		} else if qerr != nil {
			return qerr
		}
		if qerr := guardNoActiveTemplateResources(ctx, tx, id); qerr != nil {
			return qerr
		}
		tpl, qerr := s.updateTemplateOn(ctx, tx, id, in)
		if qerr != nil {
			return qerr
		}
		out = tpl
		return nil
	})
	return out, err
}

func (s *Store) updateTemplateOn(ctx context.Context, q store.Querier, id int64, in TemplateInput) (*CloudTemplate, error) {
	in, err := normalizeTemplateInput(in)
	if err != nil {
		return nil, err
	}
	return scanTemplate(q.QueryRow(ctx, `UPDATE cloud_templates SET
		provider_id=$2, name=$3, pool=$4, scale_mode=$5, platforms=$6, executors=$7,
		cpu=$8, memory_bytes=$9, max_jobs=$10, nominal_capacity=$11, spot=$12, hourly_cost_usd=$13,
		os_license_per_vcpu_hourly_usd=$14, disk_gb_monthly_usd=$15, ephemeral_ip_hourly_usd=$16, min_billing_seconds=$17,
		priority=$18, max_instances=$19,
		queue_grace_seconds=$20, idle_timeout_seconds=$21, first_idle_timeout_seconds=$22, fast_idle_timeout_seconds=$23, max_lifetime_seconds=$24,
		cache_disk_enabled=$25, cache_disk_size_gb=$26,
		provider_config=$27, config_revision=config_revision+1, updated_at=now()
		WHERE id=$1 RETURNING `+templateCols,
		id, in.ProviderID, in.Name, in.Pool, in.ScaleMode, in.Platforms, in.Executors,
		in.CPU, in.MemoryBytes, in.MaxJobs, in.NominalCapacity, in.Spot, in.HourlyCostUSD,
		in.OSLicensePerVCPUHourlyUSD, in.DiskGBMonthlyUSD, in.EphemeralIPHourlyUSD, in.MinBillingSeconds,
		in.Priority, in.MaxInstances,
		in.QueueGraceSeconds, in.IdleTimeoutSeconds, in.FirstIdleTimeoutSeconds, in.FastIdleTimeoutSeconds, in.MaxLifetimeSeconds,
		in.CacheDiskEnabled, in.CacheDiskSizeGB, in.ProviderConfig))
}

// DeleteTemplateGuarded 在单事务行锁下校验无活跃实例、非终态缓存盘及未结算终态实例后删除模板。
func (s *Store) DeleteTemplateGuarded(ctx context.Context, id int64) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		var lockedID int64
		if err := tx.QueryRow(ctx, `SELECT id FROM cloud_templates WHERE id=$1 FOR UPDATE`, id).Scan(&lockedID); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if err := guardTemplateDeleteResources(ctx, tx, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM cloud_templates WHERE id=$1`, id)
		return err
	})
}

// SetTemplateScaleMode 更新模板的扩容模式。
func (s *Store) SetTemplateScaleMode(ctx context.Context, id int64, mode ScaleMode) error {
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_templates
		SET scale_mode=$2, config_revision=config_revision+1, updated_at=now() WHERE id=$1`, id, mode)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetTemplateCooldown 更新模板的冷却截止时间与最近错误（until 为 nil 表示清除冷却）。
func (s *Store) SetTemplateCooldown(ctx context.Context, id int64, until *time.Time, lastErr string) error {
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_templates SET cooldown_until=$2, last_error=$3, updated_at=now() WHERE id=$1`,
		id, until, lastErr)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
