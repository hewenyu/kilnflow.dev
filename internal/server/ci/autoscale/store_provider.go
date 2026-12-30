package autoscale

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const providerCols = `id, name, kind, enabled, max_instances, config,
	(credentials_ct IS NOT NULL AND credentials_dek IS NOT NULL), credentials_hint, config_revision,
	last_error, last_checked_at, created_at, updated_at`

func providerCredAAD(id int64) []byte {
	return fmt.Appendf(nil, "cloud_provider:%d", id)
}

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
