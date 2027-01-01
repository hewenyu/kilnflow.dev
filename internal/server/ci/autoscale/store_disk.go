package autoscale

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const cacheDiskCols = `id, provider_id, template_id, name, zone, provider_ref, size_gb, disk_type,
	arch_key, last_repo_id, disk_gb_monthly_usd, state, attached_instance_id, boot_failures, cooldown_until, last_used_at, created_at, deleted_at, billed_reported, deletion_reason, last_error`

const cacheDiskAliasCols = `d.id, d.provider_id, d.template_id, d.name, d.zone, d.provider_ref, d.size_gb, d.disk_type,
	d.arch_key, d.last_repo_id, d.disk_gb_monthly_usd, d.state, d.attached_instance_id, d.boot_failures, d.cooldown_until, d.last_used_at, d.created_at, d.deleted_at, d.billed_reported, d.deletion_reason, d.last_error`

func scanCacheDisk(row pgx.Row) (*CloudCacheDisk, error) {
	var d CloudCacheDisk
	err := row.Scan(&d.ID, &d.ProviderID, &d.TemplateID, &d.Name, &d.Zone, &d.ProviderRef, &d.SizeGB, &d.DiskType,
		&d.ArchKey, &d.LastRepoID, &d.DiskGBMonthlyUSD, &d.State, &d.AttachedInstanceID, &d.BootFailures, &d.CooldownUntil, &d.LastUsedAt, &d.CreatedAt, &d.DeletedAt, &d.BilledReported, &d.DeletionReason, &d.LastError)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func collectCacheDisks(rows pgx.Rows) ([]CloudCacheDisk, error) {
	var list []CloudCacheDisk
	for rows.Next() {
		d, err := scanCacheDisk(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *d)
	}
	return list, rows.Err()
}

func (s *Store) checkCacheDiskTransitionErr(ctx context.Context, q store.Querier, id int64) error {
	var exists bool
	if err := q.QueryRow(ctx, `SELECT exists(SELECT 1 FROM cloud_cache_disks WHERE id=$1)`, id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	return ErrInvalidTransition
}

// ClaimIdleCacheDiskForInstance 在行锁下原子认领一块兼容空闲缓存盘并绑定至目标实例；无可用盘时返回 nil, nil。
// 当 archKey 非空时按 (provider_id, arch_key, disk_type, size_gb, zone) 跨模板共享认领，否则回退按 template_id 认领；
// 若传入 preferRepoID > 0，优先认领最近服务过该仓库的热盘。
func (s *Store) ClaimIdleCacheDiskForInstance(
	ctx context.Context,
	instanceID, templateID int64,
	archKey string,
	sizeGB int,
	diskType string,
	zones []string,
	preferRepoID int64,
	now time.Time,
) (*CloudCacheDisk, error) {
	if instanceID <= 0 || templateID <= 0 {
		return nil, errors.New("认领缓存数据盘需要有效的实例与模板 ID")
	}
	if sizeGB <= 0 {
		return nil, errors.New("认领缓存数据盘需要大于 0 的容量")
	}
	if len(zones) == 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	archKey = strings.TrimSpace(archKey)

	var (
		query string
		args  []any
	)
	if archKey != "" {
		query = `WITH picked AS (
			SELECT id FROM cloud_cache_disks
			WHERE provider_id=(SELECT provider_id FROM cloud_instances WHERE id=$1)
				AND arch_key=$2
				AND state='idle'
				AND size_gb=$3
				AND disk_type=$4
				AND zone=ANY($5)
				AND (cooldown_until IS NULL OR cooldown_until <= $6)
			ORDER BY (CASE WHEN $7::bigint > 0 AND last_repo_id = $7::bigint THEN 0 ELSE 1 END), last_used_at DESC, id DESC
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		UPDATE cloud_cache_disks d
		SET state='attached',
			attached_instance_id=$1,
			cooldown_until=NULL,
			deletion_reason='',
			last_error=''
		FROM picked
		WHERE d.id=picked.id
		RETURNING ` + cacheDiskAliasCols
		args = []any{instanceID, archKey, sizeGB, diskType, zones, now, preferRepoID}
	} else {
		query = `WITH picked AS (
			SELECT id FROM cloud_cache_disks
			WHERE template_id=$2
				AND provider_id=(SELECT provider_id FROM cloud_instances WHERE id=$1)
				AND state='idle'
				AND size_gb=$3
				AND disk_type=$4
				AND zone=ANY($5)
				AND (cooldown_until IS NULL OR cooldown_until <= $6)
			ORDER BY (CASE WHEN $7::bigint > 0 AND last_repo_id = $7::bigint THEN 0 ELSE 1 END), last_used_at DESC, id DESC
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		UPDATE cloud_cache_disks d
		SET state='attached',
			attached_instance_id=$1,
			cooldown_until=NULL,
			deletion_reason='',
			last_error=''
		FROM picked
		WHERE d.id=picked.id
		RETURNING ` + cacheDiskAliasCols
		args = []any{instanceID, templateID, sizeGB, diskType, zones, now, preferRepoID}
	}

	d, err := scanCacheDisk(s.runner().QueryRow(ctx, query, args...))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return d, err
}

// CreateCacheDiskForInstance 为目标实例写入 creating 状态的新缓存数据盘意图。
func (s *Store) CreateCacheDiskForInstance(ctx context.Context, in CreateCacheDiskInput) (*CloudCacheDisk, error) {
	if in.ProviderID <= 0 || in.TemplateID <= 0 || in.InstanceID <= 0 {
		return nil, errors.New("创建缓存数据盘意图需要有效的云账号、模板与实例 ID")
	}
	if strings.TrimSpace(in.Name) == "" {
		return nil, errors.New("缓存数据盘名称不能为空")
	}
	if in.SizeGB <= 0 {
		return nil, errors.New("缓存数据盘容量必须大于 0")
	}
	if in.DiskGBMonthlyUSD < 0 {
		return nil, errors.New("缓存数据盘月单价不能为负数")
	}
	archKey := strings.TrimSpace(in.ArchKey)
	return scanCacheDisk(s.runner().QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, size_gb, disk_type, arch_key, last_repo_id, disk_gb_monthly_usd, state, attached_instance_id
	) VALUES (
		$1,$2,$3,$4,$5,$6,
		coalesce(nullif($7, ''), (SELECT coalesce(platforms[1], '') FROM cloud_templates WHERE id=$2), ''),
		$8,$9,$10,$11
	) RETURNING `+cacheDiskCols,
		in.ProviderID, in.TemplateID, in.Name, in.Zone, in.SizeGB, in.DiskType,
		archKey, in.LastRepoID, in.DiskGBMonthlyUSD, CacheDiskCreating, in.InstanceID))
}

// ConfirmCacheDiskAttached 将 creating 缓存盘确认推进为 attached 并补全可用区与云端引用；若已为同引用 attached 则幂等返回 nil。
func (s *Store) ConfirmCacheDiskAttached(ctx context.Context, diskID int64, zone, providerRef string) error {
	if strings.TrimSpace(zone) == "" || strings.TrimSpace(providerRef) == "" {
		return errors.New("确认缓存数据盘挂载需要非空的可用区与云端引用")
	}
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_cache_disks
		SET state='attached', zone=$2, provider_ref=$3, last_error=''
		WHERE id=$1 AND (state='creating' OR (state='attached' AND zone=$2 AND provider_ref=$3))`,
		diskID, zone, providerRef)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkCacheDiskTransitionErr(ctx, s.runner(), diskID)
	}
	return nil
}

// ReleaseCacheDiskToIdle 在建机回退时将 attached 盘释放回 idle（不刷新 last_used_at），可选记录冷却时间与最近错误。
func (s *Store) ReleaseCacheDiskToIdle(ctx context.Context, diskID int64, cooldownUntil *time.Time, lastErr string) error {
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_cache_disks
		SET state='idle', attached_instance_id=NULL, cooldown_until=$2, last_error=$3
		WHERE id=$1 AND state='attached'`, diskID, cooldownUntil, lastErr)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkCacheDiskTransitionErr(ctx, s.runner(), diskID)
	}
	return nil
}

// MarkCacheDiskFailed 将未确认建出的 creating 盘解绑并标记为 failed 终态。
func (s *Store) MarkCacheDiskFailed(ctx context.Context, diskID int64, lastErr string, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_cache_disks
		SET state='failed', attached_instance_id=NULL, cooldown_until=NULL,
			deleted_at=coalesce(deleted_at, $2), billed_reported=(provider_ref=''),
			deletion_reason=CASE WHEN provider_ref='' THEN $4 ELSE deletion_reason END,
			last_error=$3
		WHERE id=$1 AND state='creating'`, diskID, at, lastErr, DiskDeletionCreateFailed)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkCacheDiskTransitionErr(ctx, s.runner(), diskID)
	}
	return nil
}

// DetachCacheDiskForDeleting 将 creating 或 attached 盘解绑并转为 deleting 待销毁状态，同时补全已知的可用区与云端引用。
func (s *Store) DetachCacheDiskForDeleting(ctx context.Context, diskID int64, zone, providerRef, reason string) error {
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_cache_disks
		SET state='deleting',
			attached_instance_id=NULL,
			cooldown_until=NULL,
			zone=coalesce(nullif($2, ''), zone),
			provider_ref=coalesce(nullif($3, ''), provider_ref),
			last_error=CASE WHEN $4<>'' THEN $4 ELSE last_error END
		WHERE id=$1 AND state IN ('creating','attached')`, diskID, zone, providerRef, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkCacheDiskTransitionErr(ctx, s.runner(), diskID)
	}
	return nil
}

// MarkCacheDiskDeleting 将 idle 缓存盘标记为 deleting 并记录 deletion_reason；若已处于 deleting 状态则幂等返回 nil 且保留已有真实错误。
func (s *Store) MarkCacheDiskDeleting(ctx context.Context, diskID int64, reason string) error {
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_cache_disks
		SET state='deleting',
			cooldown_until=NULL,
			deletion_reason=CASE
				WHEN state='idle' THEN $2
				WHEN $2<>'' AND deletion_reason='' THEN $2
				ELSE deletion_reason
			END
		WHERE id=$1 AND state IN ('idle','deleting')`, diskID, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkCacheDiskTransitionErr(ctx, s.runner(), diskID)
	}
	return nil
}

// MarkCacheDiskDeleted 将未挂载的 idle 或 deleting 缓存盘标记为 deleted 终态。
func (s *Store) MarkCacheDiskDeleted(ctx context.Context, diskID int64, reason string, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_cache_disks
		SET state='deleted',
			cooldown_until=NULL,
			deleted_at=coalesce(deleted_at, $2),
			last_error=CASE WHEN $3<>'' THEN $3 ELSE last_error END
		WHERE id=$1 AND state IN ('idle','deleting')`, diskID, at, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkCacheDiskTransitionErr(ctx, s.runner(), diskID)
	}
	return nil
}

// MarkAttachedCacheDiskMissingDeleted 专用于挂已有盘遇云端 404 时在单语句内原子解绑并标记为 deleted 终态。
func (s *Store) MarkAttachedCacheDiskMissingDeleted(ctx context.Context, diskID int64, reason string, at time.Time) error {
	if at.IsZero() {
		at = time.Now()
	}
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_cache_disks
		SET state='deleted',
			attached_instance_id=NULL,
			cooldown_until=NULL,
			deleted_at=coalesce(deleted_at, $2),
			last_error=CASE WHEN $3<>'' THEN $3 ELSE last_error END
		WHERE id=$1 AND state='attached'`, diskID, at, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkCacheDiskTransitionErr(ctx, s.runner(), diskID)
	}
	return nil
}

// GetCacheDisk 按 ID 读取缓存数据盘。
func (s *Store) GetCacheDisk(ctx context.Context, id int64) (*CloudCacheDisk, error) {
	return scanCacheDisk(s.runner().QueryRow(ctx, `SELECT `+cacheDiskCols+` FROM cloud_cache_disks WHERE id=$1`, id))
}

// GetCacheDiskByName 按名称读取缓存数据盘。
func (s *Store) GetCacheDiskByName(ctx context.Context, name string) (*CloudCacheDisk, error) {
	return scanCacheDisk(s.runner().QueryRow(ctx, `SELECT `+cacheDiskCols+` FROM cloud_cache_disks WHERE name=$1`, name))
}

// GetCacheDiskByInstance 读取当前挂载到指定实例的缓存数据盘。
func (s *Store) GetCacheDiskByInstance(ctx context.Context, instanceID int64) (*CloudCacheDisk, error) {
	return scanCacheDisk(s.runner().QueryRow(ctx, `SELECT `+cacheDiskCols+` FROM cloud_cache_disks WHERE attached_instance_id=$1`, instanceID))
}

// ListCacheDisks 按最近使用时间倒序返回缓存数据盘列表；includeTerminal 为 false 时仅返回非终态盘。
func (s *Store) ListCacheDisks(ctx context.Context, includeTerminal bool, limit int) ([]CloudCacheDisk, error) {
	if limit <= 0 {
		limit = defaultRecentDiskLimit
	}
	q := `SELECT ` + cacheDiskCols + ` FROM cloud_cache_disks ORDER BY last_used_at DESC, id DESC LIMIT $1`
	if !includeTerminal {
		q = `SELECT ` + cacheDiskCols + ` FROM cloud_cache_disks
			WHERE state IN (` + activeCacheDiskStatesSQL + `)
			ORDER BY last_used_at DESC, id DESC LIMIT $1`
	}
	rows, err := s.runner().Query(ctx, q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectCacheDisks(rows)
}

// ListCacheDisksByTemplate 按最近使用时间倒序返回指定模板下的缓存数据盘列表；includeTerminal 为 false 时仅返回非终态盘。
func (s *Store) ListCacheDisksByTemplate(ctx context.Context, templateID int64, includeTerminal bool, limit int) ([]CloudCacheDisk, error) {
	return s.ListCacheDisksFiltered(ctx, 0, templateID, includeTerminal, limit)
}

// ListCacheDisksFiltered 按可选云账号与模板筛选，按最近使用时间倒序返回缓存数据盘列表。
func (s *Store) ListCacheDisksFiltered(ctx context.Context, providerID, templateID int64, includeTerminal bool, limit int) ([]CloudCacheDisk, error) {
	if limit <= 0 {
		limit = defaultRecentDiskLimit
	}
	var (
		conds []string
		args  []any
	)
	if !includeTerminal {
		conds = append(conds, `state IN (`+activeCacheDiskStatesSQL+`)`)
	}
	if providerID > 0 {
		args = append(args, providerID)
		conds = append(conds, `provider_id=$`+itoa(len(args)))
	}
	if templateID > 0 {
		args = append(args, templateID)
		conds = append(conds, `template_id=$`+itoa(len(args)))
	}
	args = append(args, limit)
	q := `SELECT ` + cacheDiskCols + ` FROM cloud_cache_disks`
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	q += ` ORDER BY last_used_at DESC, id DESC LIMIT $` + itoa(len(args))
	rows, err := s.runner().Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectCacheDisks(rows)
}

// CountIdleCacheDisksByProvider 统计各云账号及全局当前处于 idle 状态的缓存数据盘数量。
func (s *Store) CountIdleCacheDisksByProvider(ctx context.Context) (map[int64]int, int, error) {
	rows, err := s.runner().Query(ctx, `SELECT provider_id, count(*)::int FROM cloud_cache_disks WHERE state='idle' GROUP BY provider_id`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	byProv := make(map[int64]int)
	total := 0
	for rows.Next() {
		var provID int64
		var n int
		if err := rows.Scan(&provID, &n); err != nil {
			return nil, 0, err
		}
		byProv[provID] = n
		total += n
	}
	return byProv, total, rows.Err()
}

func itoa(v int) string {
	switch v {
	case 1:
		return "1"
	case 2:
		return "2"
	case 3:
		return "3"
	default:
		return "4"
	}
}

// ListNonTerminalCacheDisks 返回所有尚未进入终态的缓存数据盘。
func (s *Store) ListNonTerminalCacheDisks(ctx context.Context) ([]CloudCacheDisk, error) {
	rows, err := s.runner().Query(ctx, `SELECT `+cacheDiskCols+` FROM cloud_cache_disks
		WHERE state IN (`+activeCacheDiskStatesSQL+`) ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectCacheDisks(rows)
}

// ListIdleCacheDisks 返回指定时刻可用（state='idle' 且未冷却）的缓存数据盘。
func (s *Store) ListIdleCacheDisks(ctx context.Context, now time.Time) ([]CloudCacheDisk, error) {
	if now.IsZero() {
		now = time.Now()
	}
	rows, err := s.runner().Query(ctx, `SELECT `+cacheDiskCols+` FROM cloud_cache_disks
		WHERE state='idle' AND (cooldown_until IS NULL OR cooldown_until <= $1)
		ORDER BY last_used_at DESC, id DESC`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectCacheDisks(rows)
}

// ListDeletingCacheDisks 返回所有处于 deleting 待销毁状态的缓存数据盘。
func (s *Store) ListDeletingCacheDisks(ctx context.Context) ([]CloudCacheDisk, error) {
	rows, err := s.runner().Query(ctx, `SELECT `+cacheDiskCols+` FROM cloud_cache_disks
		WHERE state='deleting' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectCacheDisks(rows)
}

// ListUnbilledTerminalCacheDisks 返回已进入终态但尚未入账月度存储费用的缓存数据盘。
func (s *Store) ListUnbilledTerminalCacheDisks(ctx context.Context) ([]CloudCacheDisk, error) {
	rows, err := s.runner().Query(ctx, `SELECT `+cacheDiskCols+` FROM cloud_cache_disks
		WHERE state IN ('deleted','failed') AND billed_reported=false ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectCacheDisks(rows)
}
