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

	"github.com/hewenyu/kilnflow.dev/internal/randtoken"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	kvAutoscalingEnabled   = "autoscaling.enabled"
	defaultEnrollTokenTTL  = 15 * time.Minute
	defaultIdleTimeoutSec  = 600
	defaultFirstIdleSec    = 300
	defaultMaxLifetimeSec  = 21600
	defaultRecentInstLimit = 100
)

// Store 负责弹性扩容配置、云实例状态、月度用量统计及过程数据清理的持久化。
type Store struct {
	db        *store.DB
	masterKey []byte
}

// NewStore 创建弹性扩容持久化层；masterKey 用于信封加密云账号凭据。
func NewStore(db *store.DB, masterKey []byte) *Store {
	return &Store{db: db, masterKey: bytes.Clone(masterKey)}
}

func providerCredAAD(id int64) []byte {
	return fmt.Appendf(nil, "cloud_provider:%d", id)
}

// GlobalEnabled 返回全局弹性扩容开关（kv 键 autoscaling.enabled，未配置时默认为 false）。
func (s *Store) GlobalEnabled(ctx context.Context) (bool, error) {
	var v string
	err := s.db.QueryRow(ctx, `SELECT value FROM kv WHERE key=$1`, kvAutoscalingEnabled).Scan(&v)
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
	_, err := s.db.Exec(ctx, `INSERT INTO kv (key, value) VALUES ($1,$2)
		ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, kvAutoscalingEnabled, v)
	if err != nil {
		return fmt.Errorf("写入全局弹性开关：%w", err)
	}
	return nil
}

const providerCols = `id, name, kind, enabled, max_instances, config,
	(credentials_ct IS NOT NULL AND credentials_dek IS NOT NULL), credentials_hint,
	last_error, last_checked_at, created_at, updated_at`

func scanProvider(row pgx.Row) (*CloudProvider, error) {
	var p CloudProvider
	err := row.Scan(&p.ID, &p.Name, &p.Kind, &p.Enabled, &p.MaxInstances, &p.Config,
		&p.HasCredentials, &p.CredentialsHint, &p.LastError, &p.LastCheckedAt, &p.CreatedAt, &p.UpdatedAt)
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
		return scanProvider(s.db.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, enabled, max_instances, config, credentials_hint)
			VALUES ($1,$2,$3,$4,$5,$6) RETURNING `+providerCols,
			in.Name, in.Kind, in.Enabled, in.MaxInstances, cfg, hint))
	}
	var out *CloudProvider
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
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
	return scanProvider(s.db.QueryRow(ctx, `SELECT `+providerCols+` FROM cloud_providers WHERE id=$1`, id))
}

// GetProviderByName 按名称读取云账号。
func (s *Store) GetProviderByName(ctx context.Context, name string) (*CloudProvider, error) {
	return scanProvider(s.db.QueryRow(ctx, `SELECT `+providerCols+` FROM cloud_providers WHERE name=$1`, name))
}

// ListProviders 列出全部云账号。
func (s *Store) ListProviders(ctx context.Context) ([]CloudProvider, error) {
	rows, err := s.db.Query(ctx, `SELECT `+providerCols+` FROM cloud_providers ORDER BY id`)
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

// UpdateProvider 更新云账号；Credentials 为空时默认保留原有密文，ClearCredentials=true 时清空密文切换为无密钥模式。
func (s *Store) UpdateProvider(ctx context.Context, id int64, in ProviderInput) (*CloudProvider, error) {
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
			return scanProvider(s.db.QueryRow(ctx, `UPDATE cloud_providers
				SET name=$2, kind=$3, enabled=$4, max_instances=$5, config=$6,
					credentials_ct=NULL, credentials_dek=NULL, credentials_hint=$7, updated_at=now()
				WHERE id=$1 RETURNING `+providerCols,
				id, in.Name, in.Kind, in.Enabled, in.MaxInstances, cfg, hint))
		}
		return scanProvider(s.db.QueryRow(ctx, `UPDATE cloud_providers
			SET name=$2, kind=$3, enabled=$4, max_instances=$5, config=$6,
				credentials_hint=CASE WHEN $7<>'' THEN $7 ELSE credentials_hint END,
				updated_at=now()
			WHERE id=$1 RETURNING `+providerCols,
			id, in.Name, in.Kind, in.Enabled, in.MaxInstances, cfg, hint))
	}
	sealed, err := secretbox.Seal(s.masterKey, providerCredAAD(id), in.Credentials)
	if err != nil {
		return nil, fmt.Errorf("加密云账号凭据：%w", err)
	}
	return scanProvider(s.db.QueryRow(ctx, `UPDATE cloud_providers
		SET name=$2, kind=$3, enabled=$4, max_instances=$5, config=$6,
			credentials_ct=$7, credentials_dek=$8, credentials_hint=$9, updated_at=now()
		WHERE id=$1 RETURNING `+providerCols,
		id, in.Name, in.Kind, in.Enabled, in.MaxInstances, cfg, sealed.Ciphertext, sealed.WrappedDEK, hint))
}

// DeleteProvider 删除云账号（级联删除其模板与实例记录）。
func (s *Store) DeleteProvider(ctx context.Context, id int64) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM cloud_providers WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetProviderEnabled 启用或停用云账号。
func (s *Store) SetProviderEnabled(ctx context.Context, id int64, enabled bool) error {
	tag, err := s.db.Exec(ctx, `UPDATE cloud_providers SET enabled=$2, updated_at=now() WHERE id=$1`, id, enabled)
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
	tag, err := s.db.Exec(ctx, `UPDATE cloud_providers
		SET credentials_ct=$2, credentials_dek=$3, credentials_hint=$4, updated_at=now()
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
	err := s.db.QueryRow(ctx, `SELECT credentials_ct, credentials_dek FROM cloud_providers WHERE id=$1`, id).Scan(&ct, &dek)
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
	tag, err := s.db.Exec(ctx, `UPDATE cloud_providers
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
	cpu, memory_bytes, max_jobs, spot, hourly_cost_usd, priority, max_instances,
	queue_grace_seconds, idle_timeout_seconds, first_idle_timeout_seconds, max_lifetime_seconds,
	provider_config, cooldown_until, last_error, created_at, updated_at`

func scanTemplate(row pgx.Row) (*CloudTemplate, error) {
	var t CloudTemplate
	err := row.Scan(&t.ID, &t.ProviderID, &t.Name, &t.Pool, &t.ScaleMode, &t.Platforms, &t.Executors,
		&t.CPU, &t.MemoryBytes, &t.MaxJobs, &t.Spot, &t.HourlyCostUSD, &t.Priority, &t.MaxInstances,
		&t.QueueGraceSeconds, &t.IdleTimeoutSeconds, &t.FirstIdleTimeoutSeconds, &t.MaxLifetimeSeconds,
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
	return scanTemplate(s.db.QueryRow(ctx, `INSERT INTO cloud_templates (
		provider_id, name, pool, scale_mode, platforms, executors,
		cpu, memory_bytes, max_jobs, spot, hourly_cost_usd, priority, max_instances,
		queue_grace_seconds, idle_timeout_seconds, first_idle_timeout_seconds, max_lifetime_seconds, provider_config
	) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18) RETURNING `+templateCols,
		in.ProviderID, in.Name, in.Pool, in.ScaleMode, in.Platforms, in.Executors,
		in.CPU, in.MemoryBytes, in.MaxJobs, in.Spot, in.HourlyCostUSD, in.Priority, in.MaxInstances,
		in.QueueGraceSeconds, in.IdleTimeoutSeconds, in.FirstIdleTimeoutSeconds, in.MaxLifetimeSeconds, in.ProviderConfig))
}

// GetTemplate 按 ID 读取模板。
func (s *Store) GetTemplate(ctx context.Context, id int64) (*CloudTemplate, error) {
	return scanTemplate(s.db.QueryRow(ctx, `SELECT `+templateCols+` FROM cloud_templates WHERE id=$1`, id))
}

// GetTemplateByName 按名称读取模板。
func (s *Store) GetTemplateByName(ctx context.Context, name string) (*CloudTemplate, error) {
	return scanTemplate(s.db.QueryRow(ctx, `SELECT `+templateCols+` FROM cloud_templates WHERE name=$1`, name))
}

// ListTemplates 列出全部模板，按优先级与 ID 升序。
func (s *Store) ListTemplates(ctx context.Context) ([]CloudTemplate, error) {
	rows, err := s.db.Query(ctx, `SELECT `+templateCols+` FROM cloud_templates ORDER BY priority, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectTemplates(rows)
}

// ListTemplatesByProvider 列出指定云账号下的全部模板。
func (s *Store) ListTemplatesByProvider(ctx context.Context, providerID int64) ([]CloudTemplate, error) {
	rows, err := s.db.Query(ctx, `SELECT `+templateCols+` FROM cloud_templates WHERE provider_id=$1 ORDER BY priority, id`, providerID)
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

// UpdateTemplate 更新模板配置。
func (s *Store) UpdateTemplate(ctx context.Context, id int64, in TemplateInput) (*CloudTemplate, error) {
	in, err := normalizeTemplateInput(in)
	if err != nil {
		return nil, err
	}
	return scanTemplate(s.db.QueryRow(ctx, `UPDATE cloud_templates SET
		provider_id=$2, name=$3, pool=$4, scale_mode=$5, platforms=$6, executors=$7,
		cpu=$8, memory_bytes=$9, max_jobs=$10, spot=$11, hourly_cost_usd=$12, priority=$13, max_instances=$14,
		queue_grace_seconds=$15, idle_timeout_seconds=$16, first_idle_timeout_seconds=$17, max_lifetime_seconds=$18,
		provider_config=$19, updated_at=now()
		WHERE id=$1 RETURNING `+templateCols,
		id, in.ProviderID, in.Name, in.Pool, in.ScaleMode, in.Platforms, in.Executors,
		in.CPU, in.MemoryBytes, in.MaxJobs, in.Spot, in.HourlyCostUSD, in.Priority, in.MaxInstances,
		in.QueueGraceSeconds, in.IdleTimeoutSeconds, in.FirstIdleTimeoutSeconds, in.MaxLifetimeSeconds, in.ProviderConfig))
}

// DeleteTemplate 删除模板。
func (s *Store) DeleteTemplate(ctx context.Context, id int64) error {
	tag, err := s.db.Exec(ctx, `DELETE FROM cloud_templates WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetTemplateScaleMode 更新模板的扩容模式。
func (s *Store) SetTemplateScaleMode(ctx context.Context, id int64, mode ScaleMode) error {
	tag, err := s.db.Exec(ctx, `UPDATE cloud_templates SET scale_mode=$2, updated_at=now() WHERE id=$1`, id, mode)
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
	tag, err := s.db.Exec(ctx, `UPDATE cloud_templates SET cooldown_until=$2, last_error=$3, updated_at=now() WHERE id=$1`,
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
	runner_id, state, spot, hourly_cost_usd, trigger_reason, termination_reason,
	jobs_executed, billed_reported, created_at, booted_at, terminated_at, last_error`

func scanInstance(row pgx.Row) (*CloudInstance, error) {
	var inst CloudInstance
	err := row.Scan(&inst.ID, &inst.ProviderID, &inst.TemplateID, &inst.Name, &inst.Zone, &inst.ProviderRef,
		&inst.RequestID, &inst.RunnerID, &inst.State, &inst.Spot, &inst.HourlyCostUSD,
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

// CreateInstanceIntent 在同一事务中写入 creating 状态的云实例意图和绑定实例名称的一次性注册令牌。
func (s *Store) CreateInstanceIntent(ctx context.Context, in CreateInstanceIntentInput) (inst *CloudInstance, enrollToken string, expiresAt time.Time, err error) {
	if in.ProviderID <= 0 || in.TemplateID <= 0 {
		return nil, "", time.Time{}, errors.New("创建实例意图需要有效的云账号与模板 ID")
	}
	if in.Name == "" {
		return nil, "", time.Time{}, errors.New("实例名称不能为空")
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

	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		created, qerr := scanInstance(tx.QueryRow(ctx, `INSERT INTO cloud_instances (
			provider_id, template_id, name, request_id, state, spot, hourly_cost_usd, trigger_reason
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING `+instanceCols,
			in.ProviderID, in.TemplateID, in.Name, in.RequestID, InstanceCreating, in.Spot, in.HourlyCostUSD, in.TriggerReason))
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
	return scanInstance(s.db.QueryRow(ctx, `SELECT `+instanceCols+` FROM cloud_instances WHERE id=$1`, id))
}

// GetInstanceByName 按名称读取云实例。
func (s *Store) GetInstanceByName(ctx context.Context, name string) (*CloudInstance, error) {
	return scanInstance(s.db.QueryRow(ctx, `SELECT `+instanceCols+` FROM cloud_instances WHERE name=$1`, name))
}

// ListActiveInstances 返回所有尚未进入终态的活跃云实例。
func (s *Store) ListActiveInstances(ctx context.Context) ([]CloudInstance, error) {
	rows, err := s.db.Query(ctx, `SELECT `+instanceCols+` FROM cloud_instances
		WHERE state IN ('creating','booting','online','draining','deleting') ORDER BY id`)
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
	rows, err := s.db.Query(ctx, `SELECT `+instanceCols+` FROM cloud_instances ORDER BY created_at DESC, id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectInstances(rows)
}

func collectInstances(rows pgx.Rows) ([]CloudInstance, error) {
	var list []CloudInstance
	for rows.Next() {
		inst, err := scanInstance(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *inst)
	}
	return list, rows.Err()
}

func (s *Store) checkTransitionErr(ctx context.Context, id int64) error {
	var exists bool
	if err := s.db.QueryRow(ctx, `SELECT exists(SELECT 1 FROM cloud_instances WHERE id=$1)`, id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	return ErrInvalidTransition
}

// MarkInstanceBooting 将创建中的云实例推进为 booting 并记录可用区与云端引用。
func (s *Store) MarkInstanceBooting(ctx context.Context, id int64, zone, providerRef string) error {
	tag, err := s.db.Exec(ctx, `UPDATE cloud_instances
		SET state='booting', zone=$2, provider_ref=$3, booted_at=coalesce(booted_at, now()), last_error=''
		WHERE id=$1 AND state='creating'`, id, zone, providerRef)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkTransitionErr(ctx, id)
	}
	return nil
}

// AttachInstanceCloudRef 在实例已进入 booting/online/draining/deleting 时补写可用区与云端引用。
func (s *Store) AttachInstanceCloudRef(ctx context.Context, id int64, zone, providerRef string) error {
	_, err := s.db.Exec(ctx, `UPDATE cloud_instances
		SET zone=coalesce(nullif(zone, ''), $2),
			provider_ref=coalesce(nullif(provider_ref, ''), $3),
			last_error=''
		WHERE id=$1 AND state IN ('booting','online','draining','deleting')`, id, zone, providerRef)
	return err
}

// SetInstanceLastError 记录云实例最近一次操作错误。
func (s *Store) SetInstanceLastError(ctx context.Context, id int64, lastErr string) error {
	_, err := s.db.Exec(ctx, `UPDATE cloud_instances SET last_error=$2 WHERE id=$1`, id, lastErr)
	return err
}

// FinalizeTerminatedInstance 在单个事务中将云实例标记为 terminated，作废绑定令牌并吊销归档其关联的临时 Runner。
func (s *Store) FinalizeTerminatedInstance(ctx context.Context, id int64, reason string, terminatedAt time.Time) (*CloudInstance, error) {
	if terminatedAt.IsZero() {
		terminatedAt = time.Now()
	}
	var inst *CloudInstance
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		got, qerr := scanInstance(tx.QueryRow(ctx, `UPDATE cloud_instances
			SET state='terminated',
				termination_reason=CASE
					WHEN termination_reason='preempted' THEN termination_reason
					WHEN $2='preempted' OR ($2<>'' AND termination_reason='') THEN $2
					ELSE termination_reason
				END,
				terminated_at=coalesce(terminated_at, $3)
			WHERE id=$1 AND state NOT IN ('terminated','failed')
			RETURNING `+instanceCols, id, reason, terminatedAt))
		if errors.Is(qerr, ErrNotFound) {
			got, qerr = scanInstance(tx.QueryRow(ctx, `SELECT `+instanceCols+` FROM cloud_instances WHERE id=$1`, id))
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
		inst = got
		return nil
	})
	return inst, err
}

// DrainInstanceAndRunner 在单个事务中将云实例置为 draining（保护已有明确原因与 preempted）并将关联 Runner 置为 drain。
func (s *Store) DrainInstanceAndRunner(ctx context.Context, id int64, reason string) error {
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		var runnerID *int64
		err := tx.QueryRow(ctx, `UPDATE cloud_instances
			SET state='draining',
				termination_reason=CASE
					WHEN termination_reason='preempted' THEN termination_reason
					WHEN $2='preempted' OR ($2<>'' AND termination_reason='') THEN $2
					ELSE termination_reason
				END
			WHERE id=$1 AND state IN ('booting','online','draining')
			RETURNING runner_id`, id, reason).Scan(&runnerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return s.checkTransitionErr(ctx, id)
		}
		if err != nil {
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
	rows, err := s.db.Query(ctx, `SELECT `+instanceCols+` FROM cloud_instances
		WHERE state IN ('terminated','failed') AND billed_reported=false ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectInstances(rows)
}

// MarkInstanceOnline 将实例绑定已注册的 Runner 并推进为 online。
func (s *Store) MarkInstanceOnline(ctx context.Context, id, runnerID int64) error {
	tag, err := s.db.Exec(ctx, `UPDATE cloud_instances
		SET state='online', runner_id=$2, booted_at=coalesce(booted_at, now()), last_error=''
		WHERE id=$1 AND state IN ('creating','booting','online')`, id, runnerID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkTransitionErr(ctx, id)
	}
	return nil
}

// MarkInstanceDraining 将实例推进为 draining（不再接新任务，等待已有任务结束）。
func (s *Store) MarkInstanceDraining(ctx context.Context, id int64, reason string) error {
	tag, err := s.db.Exec(ctx, `UPDATE cloud_instances
		SET state='draining',
			termination_reason=CASE
				WHEN termination_reason='preempted' THEN termination_reason
				WHEN $2='preempted' OR ($2<>'' AND termination_reason='') THEN $2
				ELSE termination_reason
			END
		WHERE id=$1 AND state IN ('booting','online','draining')`, id, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkTransitionErr(ctx, id)
	}
	return nil
}

// MarkInstanceDeleting 将实例推进为 deleting（正在调用云端销毁）。
func (s *Store) MarkInstanceDeleting(ctx context.Context, id int64, reason string) error {
	tag, err := s.db.Exec(ctx, `UPDATE cloud_instances
		SET state='deleting',
			termination_reason=CASE
				WHEN termination_reason='preempted' THEN termination_reason
				WHEN $2='preempted' OR ($2<>'' AND termination_reason='') THEN $2
				ELSE termination_reason
			END
		WHERE id=$1 AND state IN ('creating','booting','online','draining','deleting')`, id, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkTransitionErr(ctx, id)
	}
	return nil
}

// MarkInstanceTerminated 将实例推进为 terminated 终态。
func (s *Store) MarkInstanceTerminated(ctx context.Context, id int64, reason string, jobsExecuted int) error {
	tag, err := s.db.Exec(ctx, `UPDATE cloud_instances
		SET state='terminated',
			termination_reason=CASE WHEN $2<>'' THEN $2 ELSE termination_reason END,
			jobs_executed=GREATEST(jobs_executed, $3),
			terminated_at=coalesce(terminated_at, now())
		WHERE id=$1 AND state NOT IN ('terminated','failed')`, id, reason, max(jobsExecuted, 0))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return s.checkTransitionErr(ctx, id)
	}
	return nil
}

// MarkInstanceFailed 将实例推进为 failed 终态、记录失败原因并作废绑定注册令牌。
func (s *Store) MarkInstanceFailed(ctx context.Context, id int64, reason, lastErr string) error {
	return s.MarkInstanceFailedAt(ctx, id, reason, lastErr, time.Now())
}

// MarkInstanceFailedAt 以指定终止时间将实例推进为 failed 终态、记录失败原因并作废绑定注册令牌。
func (s *Store) MarkInstanceFailedAt(ctx context.Context, id int64, reason, lastErr string, terminatedAt time.Time) error {
	if terminatedAt.IsZero() {
		terminatedAt = time.Now()
	}
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE cloud_instances
			SET state='failed',
				termination_reason=CASE
					WHEN termination_reason='preempted' THEN termination_reason
					WHEN $2='preempted' OR ($2<>'' AND termination_reason='') THEN $2
					ELSE termination_reason
				END,
				last_error=$3,
				terminated_at=coalesce(terminated_at, $4)
			WHERE id=$1 AND state NOT IN ('terminated','failed')`, id, reason, lastErr, terminatedAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return s.checkTransitionErr(ctx, id)
		}
		_, err = tx.Exec(ctx, `UPDATE enrollment_tokens
			SET used_at=coalesce(used_at, now())
			WHERE cloud_instance_id=$1 AND used_at IS NULL`, id)
		return err
	})
}

// IncrementInstanceJobs 累加实例已执行的 job 数。
func (s *Store) IncrementInstanceJobs(ctx context.Context, id int64, delta int) error {
	if delta <= 0 {
		return nil
	}
	tag, err := s.db.Exec(ctx, `UPDATE cloud_instances SET jobs_executed=jobs_executed+$2 WHERE id=$1`, id, delta)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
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
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		var (
			spot         bool
			hourlyCost   float64
			instJobs     int
			createdAt    time.Time
			bootedAt     *time.Time
			terminatedAt *time.Time
			instState    InstanceState
		)
		qerr := tx.QueryRow(ctx, `UPDATE cloud_instances
			SET billed_reported=true
			WHERE id=$1 AND billed_reported=false AND state IN ('terminated','failed')
			RETURNING spot, hourly_cost_usd, jobs_executed, created_at, booted_at, terminated_at, state`, in.InstanceID).
			Scan(&spot, &hourlyCost, &instJobs, &createdAt, &bootedAt, &terminatedAt, &instState)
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
		jobs := max(in.JobsExecuted, instJobs)
		cost := in.EstimatedCostUSD
		if cost <= 0 && hourlyCost > 0 && runtimeSec > 0 {
			cost = hourlyCost * float64(runtimeSec) / 3600.0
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
			launches, failures, preemptions, jobs_executed, runtime_seconds, estimated_cost_usd, updated_at
		) VALUES ($1,$2,$3,$4,$5,1,$6,$7,$8,$9,$10,now())
		ON CONFLICT (month, provider_kind, provider_name, template_name, spot) DO UPDATE SET
			launches           = cloud_usage_monthly.launches + EXCLUDED.launches,
			failures           = cloud_usage_monthly.failures + EXCLUDED.failures,
			preemptions        = cloud_usage_monthly.preemptions + EXCLUDED.preemptions,
			jobs_executed      = cloud_usage_monthly.jobs_executed + EXCLUDED.jobs_executed,
			runtime_seconds    = cloud_usage_monthly.runtime_seconds + EXCLUDED.runtime_seconds,
			estimated_cost_usd = cloud_usage_monthly.estimated_cost_usd + EXCLUDED.estimated_cost_usd,
			updated_at         = now()`,
			month, in.ProviderKind, in.ProviderName, in.TemplateName, spot,
			failures, preemptions, jobs, runtimeSec, cost); qerr != nil {
			return qerr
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
		launches, failures, preemptions, jobs_executed, runtime_seconds, estimated_cost_usd, updated_at`
	if month != "" {
		rows, err = s.db.Query(ctx, `SELECT `+cols+` FROM cloud_usage_monthly
			WHERE month=$1 ORDER BY provider_kind, provider_name, template_name, spot`, month)
	} else {
		rows, err = s.db.Query(ctx, `SELECT `+cols+` FROM cloud_usage_monthly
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
			&u.Launches, &u.Failures, &u.Preemptions, &u.JobsExecuted, &u.RuntimeSeconds,
			&u.EstimatedCostUSD, &u.UpdatedAt); err != nil {
			return nil, err
		}
		list = append(list, u)
	}
	return list, rows.Err()
}

// Purge 实现 retention.Purger：删除超过保留期且已完成月度结算的终态云实例，以及已归档、已吊销且无在途任务的临时 Runner。
func (s *Store) Purge(ctx context.Context, cutoff time.Time) (map[string]int64, error) {
	deleted := map[string]int64{}
	var errs []error

	tag, err := s.db.Exec(ctx, `DELETE FROM cloud_instances
		WHERE state IN ('terminated','failed') AND billed_reported=true AND terminated_at < $1`, cutoff)
	if err != nil {
		errs = append(errs, fmt.Errorf("清理过期云实例：%w", err))
	} else if n := tag.RowsAffected(); n > 0 {
		deleted["cloud_instances"] = n
	}

	var runnersDeleted int64
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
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
		// 删除 Runner 前回填 attempts.runner_name，满足 attempts_executor_known 约束并保留历史执行者名称。
		if _, qerr = tx.Exec(ctx, `UPDATE attempts a SET runner_name=r.name
			FROM runners r WHERE a.runner_id=r.id AND a.runner_id=ANY($1) AND a.runner_name IS NULL`, ids); qerr != nil {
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
