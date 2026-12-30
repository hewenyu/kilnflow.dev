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
	defaultMonthlyUsageMonths = 24
	defaultPurgeBatchSize     = 250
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

func defaultJSONObject(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage(`{}`)
	}
	return raw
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
