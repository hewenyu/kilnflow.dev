package managed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// Pool 是一个托管池的配置。Key 同时是 job 的 pool: 能指向的名称和 attempts.managed_pool 记录的标识。
type Pool struct {
	Key      string
	Version  int64
	Provider string
	Enabled  bool
	// Platforms 只能是 linux 平台：托管 job 在容器中执行（oci executor）。
	Platforms    []string
	Capabilities []string
	// PerJob 是一个执行槽的规格。
	PerJob        store.Resources
	MaxConcurrent int
	// MonthlyMinutes 是每个自然月（UTC）可用的执行分钟数，0 表示不限。
	MonthlyMinutes int
	Config         json.RawMessage
	// PausedUntil、LastError 是平台最近一次拒绝提交之后的暂停。
	PausedUntil *time.Time
	LastError   string
	// UsedSeconds 是本月已经用掉的执行时间（按一次性 Runner 开始执行到 attempt 结束计，是估算，不是平台的账单）。
	UsedSeconds float64
	UpdatedAt   time.Time
}

// ErrInvalid 包装池配置的校验错误（内容给管理员看）。
var ErrInvalid = errors.New("托管池配置无效")

// ErrInUse 表示池还有没结束的执行：不能删除，也不能改它的 Provider、配置和凭据。
var ErrInUse = errors.New("托管池还有没结束的执行")

// ErrNotFound 表示托管池不存在。
var ErrNotFound = errors.New("托管池不存在")

var (
	keyRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
	// poolCaps 是托管池可以声明的能力。signing 只在 macOS 的 host executor 上有意义，托管池没有。
	poolCaps = []string{workflow.CapBuildkit, scheduler.CapServices, scheduler.CapEffects}
)

const (
	linuxPrefix      = "linux/"
	secondsPerMinute = 60
	poolCols         = `p.key, p.version, p.provider, p.enabled, p.platforms, p.capabilities, p.cpu, p.memory_bytes, p.max_concurrent, p.monthly_minutes,
		p.config, p.paused_until, p.last_error, p.updated_at,
		coalesce((SELECT sum(greatest(0, extract(epoch FROM coalesce(a.finished_at, m.now_ts) - greatest(a.exec_started_at, m.start))))
			FROM attempts a, (SELECT ts AS now_ts, date_trunc('month', ts AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AS start FROM (SELECT clock_timestamp() AS ts) t) m
			WHERE a.managed_pool=p.key AND a.exec_started_at IS NOT NULL AND (a.finished_at IS NULL OR a.finished_at > m.start)), 0)::float8`
)

func scanPool(row pgx.Row) (*Pool, error) {
	var p Pool
	err := row.Scan(&p.Key, &p.Version, &p.Provider, &p.Enabled, &p.Platforms, &p.Capabilities, &p.PerJob.CPU, &p.PerJob.Memory, &p.MaxConcurrent,
		&p.MonthlyMinutes, &p.Config, &p.PausedUntil, &p.LastError, &p.UpdatedAt, &p.UsedSeconds)
	return &p, err
}

// ListPools 返回全部托管池，按 key 排序。
func ListPools(ctx context.Context, q store.Querier) ([]*Pool, error) {
	rows, err := q.Query(ctx, `SELECT `+poolCols+` FROM ci_managed_pools p ORDER BY p.key`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Pool, error) { return scanPool(r) })
}

// GetPool 返回一个托管池；不存在时返回 nil。
func GetPool(ctx context.Context, q store.Querier, key string) (*Pool, error) {
	p, err := scanPool(q.QueryRow(ctx, `SELECT `+poolCols+` FROM ci_managed_pools p WHERE p.key=$1`, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

func credentialAAD(key string) []byte { return []byte("ci-managed-pool:" + key) }

// validate 检查与 Provider 无关的字段。
func (p *Pool) validate() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w：%s", ErrInvalid, fmt.Sprintf(format, args...))
	}
	switch {
	case !keyRe.MatchString(p.Key):
		return bad("key 只能用小写字母、数字和连字符，1–40 个字符，不以连字符开头或结尾")
	case len(p.Platforms) == 0:
		return bad("至少要有一个平台")
	case !(p.PerJob.CPU > 0) || math.IsInf(p.PerJob.CPU, 0) || p.PerJob.Memory <= 0:
		return bad("执行槽的 CPU 和内存必须为正数")
	case p.MaxConcurrent <= 0:
		return bad("并发上限必须为正数")
	case p.MonthlyMinutes < 0:
		return bad("每月分钟数不能为负数")
	}
	for _, pl := range p.Platforms {
		if !workflow.ValidPlatform(pl) || !strings.HasPrefix(pl, linuxPrefix) {
			return bad("平台 %s 不是 linux 平台（托管 job 在容器中执行）", pl)
		}
	}
	for _, c := range p.Capabilities {
		if !slices.Contains(poolCaps, c) {
			return bad("不认识的能力 %s（可以用 %s）", c, strings.Join(poolCaps, "、"))
		}
	}
	return nil
}

// usable 返回池现在不接 job 的原因（空表示可以），不含停用（停用由 scheduler.PoolDisabled 表示）。
func (p *Pool) unavailable(known bool, now time.Time) string {
	switch {
	case !known:
		return "这个 Server 不支持 Provider " + p.Provider
	case p.PausedUntil != nil && p.PausedUntil.After(now):
		return fmt.Sprintf("平台拒绝了提交，暂停到 %s：%s", p.PausedUntil.UTC().Format(time.RFC3339), p.LastError)
	case p.MonthlyMinutes > 0 && p.UsedSeconds >= float64(p.MonthlyMinutes)*secondsPerMinute:
		return fmt.Sprintf("本月的 %d 分钟预算已用完", p.MonthlyMinutes)
	}
	return ""
}

// nextUTCMonth 返回 now 之后的下一个 UTC 自然月起始时间（留 1 秒余量，确保唤醒时数据库与本机时钟均已跨月）。
func nextUTCMonth(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month()+1, 1, 0, 0, 1, 0, time.UTC)
}

// resumeAt 返回池因暂停或本月预算耗尽而不可用时，自动恢复可用的时间（零值表示无需或无法定时恢复）。
// 同时受暂停和预算限制时取两者中较晚者。
func (p *Pool) resumeAt(known bool, now time.Time) time.Time {
	if !known {
		return time.Time{}
	}
	var at time.Time
	if p.PausedUntil != nil && p.PausedUntil.After(now) {
		at = *p.PausedUntil
	}
	if p.MonthlyMinutes > 0 && p.UsedSeconds >= float64(p.MonthlyMinutes)*secondsPerMinute {
		if next := nextUTCMonth(now); at.IsZero() || next.After(at) {
			at = next
		}
	}
	return at
}

func (p *Pool) snapshot(known bool, now time.Time) scheduler.ManagedPool {
	state := scheduler.PoolReady
	if !p.Enabled {
		state = scheduler.PoolDisabled
	}
	return scheduler.ManagedPool{
		Key: p.Key, Name: p.Key, Pool: p.Key, Platforms: p.Platforms, Executors: []string{string(workflow.ExecutorOCI)},
		Caps: p.Capabilities, PerJob: p.PerJob, MaxConcurrent: p.MaxConcurrent, State: state,
		Unavailable: p.unavailable(known, now), StructuralUnavailable: !known,
	}
}

// savePool 写入池并返回被替换的旧版本号（新建时为 0）；credential 为 nil 时保留已有的凭据（新建时必须给）。
// 池有已经提交、还没结束的执行时，Provider 和配置不能改（对账要用提交时的目标去平台上找它们）；凭据只有在同一账号轮换
// （sameAccount 返回真）或原样不变时才允许更新，以便旧凭据失效后恢复对账。其他字段可以改。hooks 在同一事务提交前执行。
func savePool(ctx context.Context, db *store.DB, masterKey []byte, p *Pool, cred []byte, sameAccount func(provider string, config json.RawMessage, oldCred []byte) bool, hooks ...func(pgx.Tx) error) (oldVersion int64, err error) {
	err = db.Tx(ctx, func(tx pgx.Tx) error {
		oldVersion = 0
		writeCred := cred
		// 与预留、删除互斥：检查之后不会有新的预留用旧配置提交
		if err := store.LockXact(ctx, tx, scheduler.PoolLockKey(p.Key)); err != nil {
			return err
		}
		var (
			oldProvider string
			oldConfig   json.RawMessage
			oldSealed   secretbox.Sealed
			relocated   bool
			submitted   bool
		)
		err := tx.QueryRow(ctx, `SELECT p.provider, p.config, p.ciphertext, p.wrapped_dek, p.version,
				p.provider <> $2 OR p.config <> $3::jsonb,
				EXISTS (SELECT 1 FROM attempts a WHERE a.managed_pool=p.key AND a.outcome IS NULL AND a.phase <> $4)
			FROM ci_managed_pools p WHERE p.key=$1`, p.Key, p.Provider, p.Config, cistore.PhaseReserved).
			Scan(&oldProvider, &oldConfig, &oldSealed.Ciphertext, &oldSealed.WrappedDEK, &oldVersion, &relocated, &submitted)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		exists := !errors.Is(err, pgx.ErrNoRows)
		if exists && writeCred != nil {
			oldCred, err := secretbox.Open(masterKey, credentialAAD(p.Key), oldSealed)
			if err != nil {
				return err
			}
			if bytes.Equal(writeCred, oldCred) {
				// 原样再给一遍的凭据不算更换：池有在途执行时也可以用完整的命令改其他字段
				writeCred = nil
			} else if submitted && (relocated || sameAccount == nil || !sameAccount(oldProvider, oldConfig, oldCred)) {
				return fmt.Errorf("%w，不能改 Provider、配置或更换其他账号的凭据：先停用这个池，等它们结束", ErrInUse)
			}
		}
		if exists && submitted && relocated {
			return fmt.Errorf("%w，不能改 Provider、配置或更换其他账号的凭据：先停用这个池，等它们结束", ErrInUse)
		}
		if writeCred == nil {
			tag, err := tx.Exec(ctx, `UPDATE ci_managed_pools SET provider=$2, enabled=$3, platforms=$4, capabilities=$5, cpu=$6, memory_bytes=$7,
				max_concurrent=$8, monthly_minutes=$9, config=$10, paused_until=NULL, last_error='',
				version=nextval('ci_managed_pools_version_seq'),
				updated_at=greatest(clock_timestamp(), ci_managed_pools.updated_at + interval '1 microsecond') WHERE key=$1`,
				p.Key, p.Provider, p.Enabled, p.Platforms, p.Capabilities, p.PerJob.CPU, p.PerJob.Memory, p.MaxConcurrent, p.MonthlyMinutes, p.Config)
			if err == nil && tag.RowsAffected() == 0 {
				return fmt.Errorf("%w：新建托管池必须提供凭据", ErrInvalid)
			}
			if err != nil {
				return err
			}
		} else {
			sealed, err := secretbox.Seal(masterKey, credentialAAD(p.Key), writeCred)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `INSERT INTO ci_managed_pools (key, provider, enabled, platforms, capabilities, cpu, memory_bytes, max_concurrent,
					monthly_minutes, config, ciphertext, wrapped_dek, updated_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,clock_timestamp())
				ON CONFLICT (key) DO UPDATE SET provider=EXCLUDED.provider, enabled=EXCLUDED.enabled, platforms=EXCLUDED.platforms,
					capabilities=EXCLUDED.capabilities, cpu=EXCLUDED.cpu, memory_bytes=EXCLUDED.memory_bytes, max_concurrent=EXCLUDED.max_concurrent,
					monthly_minutes=EXCLUDED.monthly_minutes, config=EXCLUDED.config, ciphertext=EXCLUDED.ciphertext, wrapped_dek=EXCLUDED.wrapped_dek,
					paused_until=NULL, last_error='', version=nextval('ci_managed_pools_version_seq'),
					updated_at=greatest(clock_timestamp(), ci_managed_pools.updated_at + interval '1 microsecond')`,
				p.Key, p.Provider, p.Enabled, p.Platforms, p.Capabilities, p.PerJob.CPU, p.PerJob.Memory, p.MaxConcurrent, p.MonthlyMinutes, p.Config,
				sealed.Ciphertext, sealed.WrappedDEK); err != nil {
				return err
			}
		}
		for _, h := range hooks {
			if h != nil {
				if err := h(tx); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return oldVersion, err
}

// credential 解密池的平台凭据。
func credential(ctx context.Context, q store.Querier, masterKey []byte, key string) ([]byte, error) {
	cred, _, err := credentialWithVersion(ctx, q, masterKey, key)
	return cred, err
}

// credentialWithVersion 解密池的平台凭据，同时返回读取到的单调版本号 version。
func credentialWithVersion(ctx context.Context, q store.Querier, masterKey []byte, key string) ([]byte, int64, error) {
	var (
		s       secretbox.Sealed
		version int64
	)
	if err := q.QueryRow(ctx, `SELECT ciphertext, wrapped_dek, version FROM ci_managed_pools WHERE key=$1`, key).
		Scan(&s.Ciphertext, &s.WrappedDEK, &version); err != nil {
		return nil, 0, err
	}
	cred, err := secretbox.Open(masterKey, credentialAAD(key), s)
	if err != nil {
		return nil, 0, err
	}
	return cred, version, nil
}

// deletePool 删除池并返回被删除行的单调版本号；池不存在时返回 ErrNotFound，还有没结束的执行时返回 ErrInUse
// （对账需要池的凭据才能确认它们结束）。hooks 在同一事务提交前执行（只有实际删到行时才执行）。
func deletePool(ctx context.Context, db *store.DB, key string, hooks ...func(pgx.Tx) error) (oldVersion int64, err error) {
	err = db.Tx(ctx, func(tx pgx.Tx) error {
		oldVersion = 0
		// 与预留互斥：删除期间不会有新的预留落到这个池上
		if err := store.LockXact(ctx, tx, scheduler.PoolLockKey(key)); err != nil {
			return err
		}
		var open bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM attempts WHERE managed_pool=$1 AND outcome IS NULL)`, key).Scan(&open); err != nil {
			return err
		}
		if open {
			return ErrInUse
		}
		err := tx.QueryRow(ctx, `DELETE FROM ci_managed_pools WHERE key=$1 RETURNING version`, key).Scan(&oldVersion)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		for _, h := range hooks {
			if h != nil {
				if err := h(tx); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return oldVersion, err
}
