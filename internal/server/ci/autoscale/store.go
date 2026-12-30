package autoscale

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	kvAutoscalingEnabled      = "autoscaling.enabled"
	kvAutoscalingPolicy       = "autoscaling.policy"
	defaultEnrollTokenTTL     = 15 * time.Minute
	defaultIdleTimeoutSec     = 600
	defaultFirstIdleSec       = 300
	defaultMaxLifetimeSec     = 21600
	defaultRecentInstLimit    = 100
	defaultRecentDiskLimit    = 100
	expiredCacheDiskReason    = "闲置超过保留期自动清理"
	zoneHealthWindow          = 24 * time.Hour
	activeInstanceStatesSQL   = "'creating','booting','online','draining','deleting'"
	terminalInstanceStatesSQL = "'terminated','failed'"
	activeCacheDiskStatesSQL  = "'creating','attached','idle','deleting'"
)

type dbRunner interface {
	store.Querier
	store.Execer
	store.Beginner
}

// Store 负责弹性扩容配置、云实例状态、月度用量统计及过程数据清理的持久化。
type Store struct {
	db        *store.DB
	conn      dbRunner
	masterKey []byte
}

// NewStore 创建弹性扩容持久化层；masterKey 用于信封加密云账号凭据。
func NewStore(db *store.DB, masterKey []byte) *Store {
	return &Store{db: db, masterKey: bytes.Clone(masterKey)}
}

// WithConn 返回绑定到指定连接（例如持有会话级 advisory lock 的连接）的轻量视图，避免在持锁期间再向连接池借连接。
func (s *Store) WithConn(conn *pgxpool.Conn) *Store {
	if conn == nil {
		return s
	}
	return &Store{db: s.db, conn: conn, masterKey: s.masterKey}
}

// WithTx 返回绑定到既有事务的轻量视图，使调用方可将多个写操作与审计日志纳入同一事务提交。
func (s *Store) WithTx(tx pgx.Tx) *Store {
	if tx == nil {
		return s
	}
	return &Store{db: s.db, conn: tx, masterKey: s.masterKey}
}

func (s *Store) runner() dbRunner {
	if s.conn != nil {
		return s.conn
	}
	return s.db
}

func (s *Store) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	if tx, ok := s.conn.(pgx.Tx); ok {
		return fn(tx)
	}
	if s.conn != nil {
		return store.TxOn(ctx, s.conn, fn)
	}
	return s.db.Tx(ctx, fn)
}

func providerCredAAD(id int64) []byte {
	return fmt.Appendf(nil, "cloud_provider:%d", id)
}

// GlobalEnabled 返回全局弹性扩容开关（kv 键 autoscaling.enabled，未配置时默认为 false）。
func (s *Store) GlobalEnabled(ctx context.Context) (bool, error) {
	var v string
	err := s.runner().QueryRow(ctx, `SELECT value FROM kv WHERE key=$1`, kvAutoscalingEnabled).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读取全局弹性开关：%w", err)
	}
	return v == "true", nil
}

// SetGlobalEnabled 设置全局弹性扩容开关。
func (s *Store) SetGlobalEnabled(ctx context.Context, enabled bool) error {
	v := "false"
	if enabled {
		v = "true"
	}
	_, err := s.runner().Exec(ctx, `INSERT INTO kv (key, value) VALUES ($1,$2)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, kvAutoscalingEnabled, v)
	if err != nil {
		return fmt.Errorf("写入全局弹性开关：%w", err)
	}
	return nil
}

// ScalePolicy 返回全局弹性扩容策略（kv 键 autoscaling.policy，未配置时默认 balanced）。
func (s *Store) ScalePolicy(ctx context.Context) (ScalePolicy, error) {
	var v string
	err := s.runner().QueryRow(ctx, `SELECT value FROM kv WHERE key=$1`, kvAutoscalingPolicy).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return ScalePolicyBalanced, nil
	}
	if err != nil {
		return "", fmt.Errorf("读取全局弹性扩容策略：%w", err)
	}
	if strings.TrimSpace(v) == "" {
		return ScalePolicyBalanced, nil
	}
	policy, err := ParseScalePolicy(v)
	if err != nil {
		return "", fmt.Errorf("解析全局弹性扩容策略：%w", err)
	}
	return policy, nil
}

// SetScalePolicy 校验并持久化全局弹性扩容策略。
func (s *Store) SetScalePolicy(ctx context.Context, policy ScalePolicy) error {
	parsed, err := ParseScalePolicy(string(policy))
	if err != nil {
		return err
	}
	_, err = s.runner().Exec(ctx, `INSERT INTO kv (key, value) VALUES ($1,$2)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, kvAutoscalingPolicy, string(parsed))
	if err != nil {
		return fmt.Errorf("写入全局弹性扩容策略：%w", err)
	}
	return nil
}

const providerCols = `id, name, kind, enabled, max_instances, config,
	(credentials_ct IS NOT NULL AND credentials_dek IS NOT NULL), credentials_hint, config_revision,
	last_error, last_checked_at, created_at, updated_at`

func scanProvider(row pgx.Row) (*CloudProvider, error) {
	var p CloudProvider
	err := row.Scan(&p.ID, &p.Name, &p.Kind, &p.Enabled, &p.MaxInstances, &p.Config,
		&p.HasCredentials, &p.CredentialsHint, &p.ConfigRevision, &p.LastError, &p.LastCheckedAt, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func defaultJSONObject(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage(`{}`)
	}
	return raw
}

// CreateProvider 创建云账号；提供凭据时在单事务内信封加密保存，无密钥模式（如 WIF）须提供 CredentialsHint。
func (s *Store) CreateProvider(ctx context.Context, in ProviderInput) (*CloudProvider, error) {
	if in.Name == "" {
		return nil, errors.New("云账号名称不能为空")
	}
	if in.Kind == "" {
		return nil, errors.New("云厂商类型不能为空")
	}
	hint := strings.TrimSpace(in.CredentialsHint)
	if len(in.Credentials) == 0 && hint == "" {
		return nil, errors.New("云账号凭据不能为空")
	}
	if in.MaxInstances < 0 {
		return nil, errors.New("云账号实例上限不能为负数")
	}
	cfg := defaultJSONObject(in.Config)
	if len(in.Credentials) == 0 {
		return scanProvider(s.runner().QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, enabled, max_instances, config, credentials_hint)
			VALUES ($1,$2,$3,$4,$5,$6) RETURNING `+providerCols,
			in.Name, in.Kind, in.Enabled, in.MaxInstances, cfg, hint))
	}
	var out *CloudProvider
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, enabled, max_instances, config, credentials_hint)
			VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
			in.Name, in.Kind, in.Enabled, in.MaxInstances, cfg, hint).Scan(&id); err != nil {
			return err
		}
		sealed, err := secretbox.Seal(s.masterKey, providerCredAAD(id), in.Credentials)
		if err != nil {
			return fmt.Errorf("加密云账号凭据：%w", err)
		}
		p, err := scanProvider(tx.QueryRow(ctx, `UPDATE cloud_providers
			SET credentials_ct=$2, credentials_dek=$3 WHERE id=$1 RETURNING `+providerCols,
			id, sealed.Ciphertext, sealed.WrappedDEK))
		if err != nil {
			return err
		}
		out = p
		return nil
	})
	return out, err
}

// GetProvider 按 ID 读取云账号。
func (s *Store) GetProvider(ctx context.Context, id int64) (*CloudProvider, error) {
	return scanProvider(s.runner().QueryRow(ctx, `SELECT `+providerCols+` FROM cloud_providers WHERE id=$1`, id))
}

// GetProviderByName 按名称读取云账号。
func (s *Store) GetProviderByName(ctx context.Context, name string) (*CloudProvider, error) {
	return scanProvider(s.runner().QueryRow(ctx, `SELECT `+providerCols+` FROM cloud_providers WHERE name=$1`, name))
}

// ListProviders 列出全部云账号。
func (s *Store) ListProviders(ctx context.Context) ([]CloudProvider, error) {
	rows, err := s.runner().Query(ctx, `SELECT `+providerCols+` FROM cloud_providers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []CloudProvider
	for rows.Next() {
		p, err := scanProvider(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *p)
	}
	return list, rows.Err()
}

func guardNoActiveProviderResources(ctx context.Context, q store.Querier, providerID int64) error {
	var activeInst int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM cloud_instances
		WHERE provider_id=$1 AND state IN (`+activeInstanceStatesSQL+`)`, providerID).Scan(&activeInst); err != nil {
		return err
	}
	if activeInst > 0 {
		return &ActiveInstancesError{Count: activeInst}
	}
	var activeDisks int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM cloud_cache_disks
		WHERE provider_id=$1 AND state IN (`+activeCacheDiskStatesSQL+`)`, providerID).Scan(&activeDisks); err != nil {
		return err
	}
	if activeDisks > 0 {
		return &ActiveCacheDisksError{Count: activeDisks}
	}
	return nil
}

func guardProviderDeleteResources(ctx context.Context, q store.Querier, providerID int64) error {
	var activeInst, unbilledInst int
	if err := q.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE state IN (`+activeInstanceStatesSQL+`)),
		count(*) FILTER (WHERE state IN (`+terminalInstanceStatesSQL+`) AND billed_reported=false)
		FROM cloud_instances WHERE provider_id=$1`, providerID).Scan(&activeInst, &unbilledInst); err != nil {
		return err
	}
	if activeInst > 0 {
		return &ActiveInstancesError{Count: activeInst}
	}
	var activeDisks int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM cloud_cache_disks
		WHERE provider_id=$1 AND state IN (`+activeCacheDiskStatesSQL+`)`, providerID).Scan(&activeDisks); err != nil {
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

// CheckNoActiveProviderResources 检查云账号是否存在活跃实例或非终态缓存盘，用于管理面探活前快速拒绝。
func (s *Store) CheckNoActiveProviderResources(ctx context.Context, providerID int64) error {
	return guardNoActiveProviderResources(ctx, s.runner(), providerID)
}

// UpdateProviderGuarded 在单事务内对云账号加行锁更新；forbidActive 为 true 时，若存在非终态实例或非终态缓存盘则分别返回 *ActiveInstancesError 或 *ActiveCacheDisksError。
func (s *Store) UpdateProviderGuarded(ctx context.Context, id int64, in ProviderInput, forbidActive bool) (*CloudProvider, error) {
	if !forbidActive {
		return s.updateProviderOn(ctx, s.runner(), id, in)
	}
	var out *CloudProvider
	err := s.tx(ctx, func(tx pgx.Tx) error {
		var lockedID int64
		if qerr := tx.QueryRow(ctx, `SELECT id FROM cloud_providers WHERE id=$1 FOR UPDATE`, id).Scan(&lockedID); errors.Is(qerr, pgx.ErrNoRows) {
			return ErrNotFound
		} else if qerr != nil {
			return qerr
		}
		if qerr := guardNoActiveProviderResources(ctx, tx, id); qerr != nil {
			return qerr
		}
		p, qerr := s.updateProviderOn(ctx, tx, id, in)
		if qerr != nil {
			return qerr
		}
		out = p
		return nil
	})
	return out, err
}

func (s *Store) updateProviderOn(ctx context.Context, q store.Querier, id int64, in ProviderInput) (*CloudProvider, error) {
	if in.Name == "" {
		return nil, errors.New("云账号名称不能为空")
	}
	if in.Kind == "" {
		return nil, errors.New("云厂商类型不能为空")
	}
	if in.MaxInstances < 0 {
		return nil, errors.New("云账号实例上限不能为负数")
	}
	if in.ClearCredentials && len(in.Credentials) > 0 {
		return nil, errors.New("不能同时提供新凭据并清空云账号凭据")
	}
	cfg := defaultJSONObject(in.Config)
	hint := strings.TrimSpace(in.CredentialsHint)
	if len(in.Credentials) == 0 {
		if in.ClearCredentials {
			if hint == "" {
				return nil, errors.New("清空云账号凭据时必须提供无密钥凭据提示")
			}
			return scanProvider(q.QueryRow(ctx, `UPDATE cloud_providers
				SET name=$2, kind=$3, enabled=$4, max_instances=$5, config=$6,
					credentials_ct=NULL, credentials_dek=NULL, credentials_hint=$7,
					config_revision=config_revision+1, updated_at=now()
				WHERE id=$1 RETURNING `+providerCols,
				id, in.Name, in.Kind, in.Enabled, in.MaxInstances, cfg, hint))
		}
		return scanProvider(q.QueryRow(ctx, `UPDATE cloud_providers
			SET name=$2, kind=$3, enabled=$4, max_instances=$5, config=$6,
				credentials_hint=CASE WHEN $7<>'' THEN $7 ELSE credentials_hint END,
				config_revision=config_revision+1, updated_at=now()
			WHERE id=$1 RETURNING `+providerCols,
			id, in.Name, in.Kind, in.Enabled, in.MaxInstances, cfg, hint))
	}
	sealed, err := secretbox.Seal(s.masterKey, providerCredAAD(id), in.Credentials)
	if err != nil {
		return nil, fmt.Errorf("加密云账号凭据：%w", err)
	}
	return scanProvider(q.QueryRow(ctx, `UPDATE cloud_providers
		SET name=$2, kind=$3, enabled=$4, max_instances=$5, config=$6,
			credentials_ct=$7, credentials_dek=$8, credentials_hint=$9,
			config_revision=config_revision+1, updated_at=now()
		WHERE id=$1 RETURNING `+providerCols,
		id, in.Name, in.Kind, in.Enabled, in.MaxInstances, cfg, sealed.Ciphertext, sealed.WrappedDEK, hint))
}

// DeleteProviderGuarded 在单事务行锁下校验无活跃实例、非终态缓存盘及未结算终态实例后删除云账号。
func (s *Store) DeleteProviderGuarded(ctx context.Context, id int64) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		var lockedID int64
		if err := tx.QueryRow(ctx, `SELECT id FROM cloud_providers WHERE id=$1 FOR UPDATE`, id).Scan(&lockedID); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if err := guardProviderDeleteResources(ctx, tx, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM cloud_providers WHERE id=$1`, id)
		return err
	})
}

// SetProviderEnabled 启用或停用云账号。
func (s *Store) SetProviderEnabled(ctx context.Context, id int64, enabled bool) error {
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_providers
		SET enabled=$2, config_revision=config_revision+1, updated_at=now() WHERE id=$1`, id, enabled)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateProviderCredentials 单独轮换云账号的加密凭据与提示信息。
func (s *Store) UpdateProviderCredentials(ctx context.Context, id int64, creds []byte, hint string) error {
	if len(creds) == 0 {
		return errors.New("云账号凭据不能为空")
	}
	sealed, err := secretbox.Seal(s.masterKey, providerCredAAD(id), creds)
	if err != nil {
		return fmt.Errorf("加密云账号凭据：%w", err)
	}
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_providers
		SET credentials_ct=$2, credentials_dek=$3, credentials_hint=$4,
			config_revision=config_revision+1, updated_at=now()
		WHERE id=$1`, id, sealed.Ciphertext, sealed.WrappedDEK, hint)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DecryptProviderCredentials 解密返回云账号的明文凭据；无密钥云账号（密文均为空）返回 nil, nil。
func (s *Store) DecryptProviderCredentials(ctx context.Context, id int64) ([]byte, error) {
	var ct, dek []byte
	err := s.runner().QueryRow(ctx, `SELECT credentials_ct, credentials_dek FROM cloud_providers WHERE id=$1`, id).Scan(&ct, &dek)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if len(ct) == 0 && len(dek) == 0 {
		return nil, nil
	}
	if len(ct) == 0 || len(dek) == 0 {
		return nil, fmt.Errorf("云账号 %d 凭据密文不完整", id)
	}
	plain, err := secretbox.Open(s.masterKey, providerCredAAD(id), secretbox.Sealed{Ciphertext: ct, WrappedDEK: dek})
	if err != nil {
		return nil, fmt.Errorf("解密云账号 %d 凭据：%w", id, err)
	}
	return plain, nil
}

// UpdateProviderHealth 记录云账号最近一次连通性或操作检查结果。
func (s *Store) UpdateProviderHealth(ctx context.Context, id int64, checkedAt time.Time, lastErr string) error {
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_providers
		SET last_checked_at=$2, last_error=$3, updated_at=now() WHERE id=$1`, id, checkedAt, lastErr)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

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

const instanceCols = `id, provider_id, template_id, name, zone, provider_ref, request_id,
	runner_id, state, spot, cpu, boot_disk_size_gb, hourly_cost_usd,
	os_license_per_vcpu_hourly_usd, disk_gb_monthly_usd, ephemeral_ip_hourly_usd, min_billing_seconds,
	trigger_reason, termination_reason,
	jobs_executed, billed_reported, created_at, booted_at, terminated_at, last_error`

const instanceSelectCols = `ci.id, ci.provider_id, ci.template_id, ci.name, ci.zone, ci.provider_ref, ci.request_id,
	ci.runner_id, ci.state, ci.spot, ci.cpu, ci.boot_disk_size_gb, ci.hourly_cost_usd,
	ci.os_license_per_vcpu_hourly_usd, ci.disk_gb_monthly_usd, ci.ephemeral_ip_hourly_usd, ci.min_billing_seconds,
	ci.trigger_reason, ci.termination_reason,
	ci.jobs_executed, ci.billed_reported, ci.created_at, ci.booted_at, ci.terminated_at, ci.last_error,
	d.id, coalesce(d.name, '')`

const instanceFromSQL = `FROM cloud_instances ci LEFT JOIN cloud_cache_disks d ON d.attached_instance_id = ci.id`

func scanInstance(row pgx.Row) (*CloudInstance, error) {
	var inst CloudInstance
	err := row.Scan(&inst.ID, &inst.ProviderID, &inst.TemplateID, &inst.Name, &inst.Zone, &inst.ProviderRef,
		&inst.RequestID, &inst.RunnerID, &inst.State, &inst.Spot, &inst.CPU, &inst.BootDiskSizeGB, &inst.HourlyCostUSD,
		&inst.OSLicensePerVCPUHourlyUSD, &inst.DiskGBMonthlyUSD, &inst.EphemeralIPHourlyUSD, &inst.MinBillingSeconds,
		&inst.TriggerReason, &inst.TerminationReason, &inst.JobsExecuted, &inst.BilledReported,
		&inst.CreatedAt, &inst.BootedAt, &inst.TerminatedAt, &inst.LastError)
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
		&inst.CreatedAt, &inst.BootedAt, &inst.TerminatedAt, &inst.LastError,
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
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_instances
		SET state='booting', zone=$2, provider_ref=$3, booted_at=coalesce(booted_at, now()), last_error=''
		WHERE id=$1 AND state='creating'`, id, zone, providerRef)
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
	_, err := s.runner().Exec(ctx, `UPDATE cloud_instances
		SET zone=coalesce(nullif(zone, ''), $2),
			provider_ref=coalesce(nullif(provider_ref, ''), $3),
			last_error=''
		WHERE id=$1 AND state IN ('booting','online','draining','deleting')`, id, zone, providerRef)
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
					last_error=CASE WHEN last_error='' THEN '实例未建出即终止' ELSE last_error END
				WHERE id=$1`, diskID, terminatedAt)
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
		lastErr := ""
		if !compatible {
			nextState = CacheDiskDeleting
			lastErr = "模板缓存盘配置已变更，释放后销毁"
		}
		_, err = tx.Exec(ctx, `UPDATE cloud_cache_disks
			SET state=$2,
				attached_instance_id=NULL,
				boot_failures=0,
				cooldown_until=NULL,
				last_used_at=$3,
				last_repo_id=coalesce($4, last_repo_id),
				last_error=$5
			WHERE id=$1`, diskID, nextState, terminatedAt, lastRepoID, lastErr)
		return err
	}

	newFailures := bootFailures + 1
	nextState := CacheDiskIdle
	lastErr := ""
	switch {
	case newFailures >= ToxicCacheDiskBootFailureThreshold:
		nextState = CacheDiskDeleting
		lastErr = fmt.Sprintf("连续 %d 次启动未上线，触发毒盘熔断淘汰", newFailures)
	case !compatible:
		nextState = CacheDiskDeleting
		lastErr = "模板缓存盘配置已变更，释放后销毁"
	}
	_, err = tx.Exec(ctx, `UPDATE cloud_cache_disks
		SET state=$2,
			attached_instance_id=NULL,
			boot_failures=$3,
			cooldown_until=NULL,
			last_error=$4
		WHERE id=$1`, diskID, nextState, newFailures, lastErr)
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

const cacheDiskCols = `id, provider_id, template_id, name, zone, provider_ref, size_gb, disk_type,
	arch_key, last_repo_id, disk_gb_monthly_usd, state, attached_instance_id, boot_failures, cooldown_until, last_used_at, created_at, deleted_at, billed_reported, last_error`

const cacheDiskAliasCols = `d.id, d.provider_id, d.template_id, d.name, d.zone, d.provider_ref, d.size_gb, d.disk_type,
	d.arch_key, d.last_repo_id, d.disk_gb_monthly_usd, d.state, d.attached_instance_id, d.boot_failures, d.cooldown_until, d.last_used_at, d.created_at, d.deleted_at, d.billed_reported, d.last_error`

func scanCacheDisk(row pgx.Row) (*CloudCacheDisk, error) {
	var d CloudCacheDisk
	err := row.Scan(&d.ID, &d.ProviderID, &d.TemplateID, &d.Name, &d.Zone, &d.ProviderRef, &d.SizeGB, &d.DiskType,
		&d.ArchKey, &d.LastRepoID, &d.DiskGBMonthlyUSD, &d.State, &d.AttachedInstanceID, &d.BootFailures, &d.CooldownUntil, &d.LastUsedAt, &d.CreatedAt, &d.DeletedAt, &d.BilledReported, &d.LastError)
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
			deleted_at=coalesce(deleted_at, $2), billed_reported=(provider_ref=''), last_error=$3
		WHERE id=$1 AND state='creating'`, diskID, at, lastErr)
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

// MarkCacheDiskDeleting 将 idle 缓存盘标记为 deleting；若已处于 deleting 状态则幂等返回 nil。
func (s *Store) MarkCacheDiskDeleting(ctx context.Context, diskID int64, reason string) error {
	tag, err := s.runner().Exec(ctx, `UPDATE cloud_cache_disks
		SET state='deleting',
			cooldown_until=NULL,
			last_error=CASE
				WHEN state='idle' THEN $2
				WHEN $2<>'' AND last_error='' THEN $2
				ELSE last_error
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
	if limit <= 0 {
		limit = defaultRecentDiskLimit
	}
	q := `SELECT ` + cacheDiskCols + ` FROM cloud_cache_disks WHERE template_id=$1 ORDER BY last_used_at DESC, id DESC LIMIT $2`
	if !includeTerminal {
		q = `SELECT ` + cacheDiskCols + ` FROM cloud_cache_disks
			WHERE template_id=$1 AND state IN (` + activeCacheDiskStatesSQL + `)
			ORDER BY last_used_at DESC, id DESC LIMIT $2`
	}
	rows, err := s.runner().Query(ctx, q, templateID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectCacheDisks(rows)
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

// MarkInstanceFailedAt 以指定终止时间将实例推进为 failed 终态、记录失败原因并作废绑定注册令牌。
func (s *Store) MarkInstanceFailedAt(ctx context.Context, id int64, reason, lastErr string, terminatedAt time.Time) error {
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
				terminated_at=coalesce(terminated_at, $4)
			WHERE id=$1 AND state NOT IN (`+terminalInstanceStatesSQL+`)`, id, reason, lastErr, terminatedAt)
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

// ListMonthlyUsage 查询月度用量汇总；month 为空时返回全部月份（按月份倒序）。
func (s *Store) ListMonthlyUsage(ctx context.Context, month string) ([]MonthlyUsage, error) {
	var (
		rows pgx.Rows
		err  error
	)
	const cols = `month, provider_kind, provider_name, template_name, spot,
		launches, failures, preemptions, jobs_executed, runtime_seconds, exec_seconds,
		compute_cost_usd, license_cost_usd, disk_cost_usd, ip_cost_usd, estimated_cost_usd, updated_at`
	if month != "" {
		rows, err = s.runner().Query(ctx, `SELECT `+cols+` FROM cloud_usage_monthly
			WHERE month=$1 ORDER BY provider_kind, provider_name, template_name, spot`, month)
	} else {
		rows, err = s.runner().Query(ctx, `SELECT `+cols+` FROM cloud_usage_monthly
			ORDER BY month DESC, provider_kind, provider_name, template_name, spot`)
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

// Purge 实现 retention.Purger：删除超过保留期且已完成月度结算的终态云实例、标记超期闲置缓存盘待删并清理过期终态盘记录，以及已归档、已吊销且无在途任务的临时 Runner。
func (s *Store) Purge(ctx context.Context, cutoff time.Time) (map[string]int64, error) {
	deleted := map[string]int64{}
	var errs []error

	tag, err := s.runner().Exec(ctx, `DELETE FROM cloud_instances
		WHERE state IN (`+terminalInstanceStatesSQL+`) AND billed_reported=true AND terminated_at < $1`, cutoff)
	if err != nil {
		errs = append(errs, fmt.Errorf("清理过期云实例：%w", err))
	} else if n := tag.RowsAffected(); n > 0 {
		deleted["cloud_instances"] = n
	}

	expiredTag, err := s.runner().Exec(ctx, `UPDATE cloud_cache_disks
		SET state='deleting', cooldown_until=NULL, last_error=$2
		WHERE state='idle' AND last_used_at < $1`, cutoff, expiredCacheDiskReason)
	if err != nil {
		errs = append(errs, fmt.Errorf("标记过期缓存数据盘：%w", err))
	} else if n := expiredTag.RowsAffected(); n > 0 {
		deleted["cloud_cache_disks_expired"] = n
	}

	disksTag, err := s.runner().Exec(ctx, `DELETE FROM cloud_cache_disks
		WHERE state IN ('deleted','failed') AND billed_reported=true AND deleted_at < $1`, cutoff)
	if err != nil {
		errs = append(errs, fmt.Errorf("清理过期缓存数据盘记录：%w", err))
	} else if n := disksTag.RowsAffected(); n > 0 {
		deleted["cloud_cache_disks"] = n
	}

	var runnersDeleted int64
	err = s.tx(ctx, func(tx pgx.Tx) error {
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
			FOR UPDATE OF r SKIP LOCKED`, cutoff, store.RunnerRevoked)
		if qerr != nil || len(ids) == 0 {
			return qerr
		}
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
		runnersDeleted = rtag.RowsAffected()
		return nil
	})
	if err != nil {
		errs = append(errs, fmt.Errorf("清理归档临时 Runner：%w", err))
	} else if runnersDeleted > 0 {
		deleted["ephemeral_runners"] = runnersDeleted
	}

	return deleted, errors.Join(errs...)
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

// RecordZoneSuccess 记录一次可用区建机成功。
func (s *Store) RecordZoneSuccess(ctx context.Context, providerID, templateID int64, zone string, at time.Time) error {
	zone, err := validateZoneHealthKey(providerID, templateID, zone)
	if err != nil {
		return err
	}
	if at.IsZero() {
		at = time.Now()
	}
	_, err = s.runner().Exec(ctx, `INSERT INTO cloud_zone_health (
		provider_id, template_id, zone, success_count, updated_at
	) VALUES ($1,$2,$3,1,$4)
	ON CONFLICT (provider_id, template_id, zone) DO UPDATE SET
		success_count = cloud_zone_health.success_count + 1,
		updated_at = GREATEST(cloud_zone_health.updated_at, $4)`,
		providerID, templateID, zone, at)
	return err
}

// ListZoneHealth 列出指定云账号与模板下的可用区健康度统计。
func (s *Store) ListZoneHealth(ctx context.Context, providerID, templateID int64) ([]ZoneHealth, error) {
	rows, err := s.runner().Query(ctx, `SELECT provider_id, template_id, zone,
		stockout_count, preempt_count, success_count, last_stockout_at, last_preempt_at, updated_at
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
		stockout_count, preempt_count, success_count, last_stockout_at, last_preempt_at, updated_at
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
			&h.LastStockoutAt, &h.LastPreemptAt, &h.UpdatedAt); err != nil {
			return nil, err
		}
		list = append(list, h)
	}
	return list, rows.Err()
}
