package admin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/server/upgradectl"
	"github.com/hewenyu/kilnflow.dev/internal/upgrade"
)

// Runner 管理（CLI 和 Dashboard 共用）。

const (
	// RunnerOfflineAfter 是 Runner 多久没有联系 Server 后显示为 offline（CLI 和 Dashboard 共用）。
	RunnerOfflineAfter = 2 * time.Minute
	// defaultEnrollTokenTTL 是注册令牌的默认有效期。
	defaultEnrollTokenTTL = time.Hour
	// runnerUpgradeHistoryLimit 是 GetRunner 返回的最近升级请求数上限。
	runnerUpgradeHistoryLimit = 10
)

// maxEnrollTokenTTLMinutes 是 CreateEnrollToken 请求中有效期（分钟）的上限：再大换算成 time.Duration 时会溢出，
// 得到负数（被当作默认值）或任意的有效期。
const maxEnrollTokenTTLMinutes = int64(math.MaxInt64 / time.Minute)

func (a *rpcAPI) CreateEnrollToken(ctx context.Context, req *connect.Request[apiv1.CreateEnrollTokenRequest]) (*connect.Response[apiv1.CreateEnrollTokenResponse], error) {
	if int64(req.Msg.TtlMinutes) > maxEnrollTokenTTLMinutes {
		return nil, invalid(fmt.Errorf("有效期太长：%d 分钟", req.Msg.TtlMinutes))
	}
	ttl := time.Duration(req.Msg.TtlMinutes) * time.Minute
	tok, exp, err := a.s.CreateEnrollToken(ctx, req.Msg.Pool, ttl, rpcActor(ctx))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.CreateEnrollTokenResponse{Token: tok, ExpiresAt: exp.Unix()}), nil
}

// CreateEnrollToken 生成 CI Runner 的一次性注册令牌，在同一个事务中记录审计日志（没有审计记录的令牌不会生成）。
// pool 为空时是 default；ttl 不大于 0 时使用默认有效期（1 小时）。
func (s *Service) CreateEnrollToken(ctx context.Context, pool string, ttl time.Duration, actor string) (string, time.Time, error) {
	if ttl <= 0 {
		ttl = defaultEnrollTokenTTL
	}
	if pool == "" {
		pool = store.DefaultPool
	}
	var tok string
	var exp time.Time
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		if tok, exp, err = auth.CreateEnrollToken(ctx, tx, pool, ttl); err != nil {
			return err
		}
		return store.Audit(ctx, tx, actor, "runner.token_create", map[string]any{"pool": pool})
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return tok, exp, nil
}

func runnerMatchesState(r *cistore.CIRunner, runningJobs int, state string, now time.Time) (bool, error) {
	online := RunnerOnline(&r.Runner, now)
	revoked := r.Revoked()
	switch state {
	case "":
		return true, nil
	case "online":
		return !revoked && online, nil
	case "accepting", store.RunnerActive:
		return !revoked && online && !r.Drain, nil
	case "paused", store.RunnerDraining:
		return !revoked && r.Drain, nil
	case "busy":
		return runningJobs > 0, nil
	case store.RunnerOffline:
		return !revoked && !online, nil
	case store.RunnerRevoked:
		return revoked, nil
	default:
		return false, invalid(fmt.Errorf("未知的 Runner 状态 %q（支持 online、accepting、paused、busy、offline、revoked）", state))
	}
}

// BootingElasticInstances 返回正在创建或启动中的弹性实例列表。
func (s *Service) BootingElasticInstances(ctx context.Context) ([]*apiv1.BootingElasticInstance, error) {
	rows, err := s.db.Query(ctx, `SELECT i.id, i.name, t.name, p.kind, i.zone, i.state, i.spot, i.created_at
		FROM cloud_instances i
		JOIN cloud_templates t ON t.id=i.template_id
		JOIN cloud_providers p ON p.id=i.provider_id
		WHERE i.state IN ('creating', 'booting')
		ORDER BY i.created_at, i.id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*apiv1.BootingElasticInstance, error) {
		var b apiv1.BootingElasticInstance
		var createdAt time.Time
		if err := row.Scan(&b.Id, &b.Name, &b.TemplateName, &b.ProviderKind, &b.Zone, &b.State, &b.Spot, &createdAt); err != nil {
			return nil, err
		}
		b.CreatedAt = createdAt.Unix()
		return &b, nil
	})
}

func (a *rpcAPI) ListRunners(ctx context.Context, req *connect.Request[apiv1.ListRunnersRequest]) (*connect.Response[apiv1.ListRunnersResponse], error) {
	stateFilter := strings.TrimSpace(req.Msg.State)
	poolFilter := strings.TrimSpace(req.Msg.Pool)
	if stateFilter != "" {
		if _, err := runnerMatchesState(&cistore.CIRunner{}, 0, stateFilter, time.Now()); err != nil {
			return nil, err
		}
	}
	runners, err := cistore.QueryCIRunners(ctx, a.s.db, cistore.CIRunnerQuery{
		Pool:  poolFilter,
		Cache: cistore.CacheReportBytes,
	})
	if err != nil {
		return nil, err
	}
	list, _, err := a.s.buildAPIRunners(ctx, runners, stateFilter)
	if err != nil {
		return nil, err
	}
	booting, err := a.s.BootingElasticInstances(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.ListRunnersResponse{Runners: list, BootingElastic: booting}), nil
}

func (a *rpcAPI) GetRunner(ctx context.Context, req *connect.Request[apiv1.GetRunnerRequest]) (*connect.Response[apiv1.GetRunnerResponse], error) {
	name := strings.TrimSpace(req.Msg.Name)
	if name == "" {
		return nil, invalid(errors.New("需要指定 Runner 名称"))
	}
	runners, err := cistore.QueryCIRunners(ctx, a.s.db, cistore.CIRunnerQuery{
		Name:  name,
		Cache: cistore.CacheReportBytes,
	})
	if err != nil {
		return nil, err
	}
	if len(runners) == 0 {
		return nil, notFound("没有 Runner %s", name)
	}
	r := runners[0]
	apiRunners, jobs, err := a.s.buildAPIRunners(ctx, runners, "")
	if err != nil {
		return nil, err
	}
	runningJobs := make([]*apiv1.RunnerRunningJob, 0, len(jobs))
	for _, j := range jobs {
		runningJobs = append(runningJobs, &apiv1.RunnerRunningJob{
			JobId:     j.JobID,
			Name:      j.Name,
			RunId:     j.RunID,
			Workflow:  j.Workflow,
			Repo:      j.Repo,
			StartedAt: j.Started.Unix(),
		})
	}
	history, err := upgradectl.History(ctx, a.s.db, r.ID, runnerUpgradeHistoryLimit)
	if err != nil {
		return nil, err
	}
	ov, err := a.s.GetRunnerUpgrade(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.GetRunnerResponse{
		Runner:                 apiRunners[0],
		RunningJobs:            runningJobs,
		UpgradeHistory:         history,
		UpgradeRegistry:        upgrade.Registry(ov.Registry),
		DefaultUpgradeRegistry: upgrade.DefaultRegistry,
	}), nil
}

// RunnerOnline 判断 Runner 在 now 时是否在线：最近 RunnerOfflineAfter 内联系过 Server（CLI 和 Dashboard 共用）。
func RunnerOnline(r *store.Runner, now time.Time) bool {
	return r.LastSeen != nil && now.Sub(*r.LastSeen) <= RunnerOfflineAfter
}

// RunnerState 返回 Runner 在 now 时的显示状态：已吊销为 revoked；否则暂停接单为 draining，离线为 offline，其余为 active。
func RunnerState(r *store.Runner, now time.Time) string {
	switch {
	case r.State != store.RunnerActive:
		return r.State
	case r.Drain:
		return store.RunnerDraining
	case !RunnerOnline(r, now):
		return store.RunnerOffline
	}
	return store.RunnerActive
}

// ListRunners 返回全部 CI Runner 及其显示状态（见 RunnerState）和正在执行的 job 数。
func (s *Service) ListRunners(ctx context.Context) ([]*apiv1.Runner, error) {
	runners, err := cistore.QueryCIRunners(ctx, s.db, cistore.CIRunnerQuery{Cache: cistore.CacheReportBytes})
	if err != nil || len(runners) == 0 {
		return nil, err
	}
	list, _, err := s.buildAPIRunners(ctx, runners, "")
	return list, err
}

func (s *Service) buildAPIRunners(ctx context.Context, runners []*cistore.CIRunner, stateFilter string) ([]*apiv1.Runner, []cistore.RunningJob, error) {
	if len(runners) == 0 {
		return nil, nil, nil
	}
	ids := make([]int64, len(runners))
	for i, r := range runners {
		ids[i] = r.ID
	}
	jobs, alloc, err := cistore.RunningJobsAndAllocations(ctx, s.db, ids)
	if err != nil {
		return nil, nil, err
	}
	running := map[int64]int{}
	for _, j := range jobs {
		running[j.RunnerID]++
	}
	upgrades, err := upgradectl.RunnerInfos(ctx, s.db, ids)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	out := make([]*apiv1.Runner, 0, len(runners))
	for _, r := range runners {
		ok, err := runnerMatchesState(r, running[r.ID], stateFilter, now)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			continue
		}
		cb := r.CacheBytes
		if cb == 0 && len(r.CacheReport) > 0 {
			cb = cacheBytes(r.CacheReport)
		}
		v := &apiv1.Runner{
			Id: r.ID, Name: r.Name, Pool: r.Pool, Kind: r.Kind, Platforms: r.Platforms, Executors: r.Executors, Version: r.Version,
			State: RunnerState(&r.Runner, now), HostFingerprint: r.HostFingerprint, RunningJobs: clampInt32(running[r.ID]),
			Capacity: capacityView(r.Capacity, alloc[r.ID]), CacheBytes: cb, Upgrade: upgrades[r.ID].Info,
			Ephemeral: r.Ephemeral, Spot: r.Spot,
		}
		if r.CloudInstanceID != nil {
			v.CloudInstanceId = *r.CloudInstanceID
		}
		if r.ArchivedAt != nil {
			v.ArchivedAt = r.ArchivedAt.Unix()
		}
		if r.CacheReportedAt != nil {
			v.CacheReportedAt = r.CacheReportedAt.Unix()
		}
		if r.LastSeen != nil {
			// 与原来 SQL 中 extract(epoch ...)::bigint 一致：四舍五入到秒
			v.LastSeenAt = r.LastSeen.Round(time.Second).Unix()
		}
		out = append(out, v)
	}
	return out, jobs, nil
}

func (a *rpcAPI) RevokeRunner(ctx context.Context, req *connect.Request[apiv1.RevokeRunnerRequest]) (*connect.Response[apiv1.RevokeRunnerResponse], error) {
	if err := a.s.RevokeRunner(ctx, req.Msg.Name, rpcActor(ctx)); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.RevokeRunnerResponse{}), nil
}

func (a *rpcAPI) DrainRunner(ctx context.Context, req *connect.Request[apiv1.DrainRunnerRequest]) (*connect.Response[apiv1.DrainRunnerResponse], error) {
	if err := a.s.SetRunnerDrain(ctx, req.Msg.Name, req.Msg.Drain, rpcActor(ctx)); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.DrainRunnerResponse{}), nil
}

// RevokeRunner 吊销 Runner（立即生效，PLAN #9.3），同时取消它进行中的升级请求（PLAN #27.13）并作废绑定该名称的未用注册令牌。
func (s *Service) RevokeRunner(ctx context.Context, name, actor string) error {
	defer s.kickAll()
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		// 先锁并作废绑定该名称的注册令牌，再锁 runners 行，与 enrollCI / autoscale 保持 enrollment_tokens → runners 锁序一致；
		// 若 Runner 不存在或已吊销，事务回滚会自动撤销此处更新。
		if _, err := tx.Exec(ctx, `UPDATE enrollment_tokens SET expires_at=least(expires_at, now())
			WHERE id IN (
				SELECT id FROM enrollment_tokens
				WHERE bound_name=$1 AND used_at IS NULL AND expires_at > now()
				ORDER BY id FOR UPDATE
			)`, name); err != nil {
			return err
		}
		var id int64
		var state string
		err := tx.QueryRow(ctx, `SELECT id, state FROM runners WHERE name=$1 FOR UPDATE`, name).Scan(&id, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("没有 Runner %s", name)
		}
		if err != nil {
			return err
		}
		if state == store.RunnerRevoked {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("已吊销 Runner %s，不能重复吊销", name))
		}
		if _, err := tx.Exec(ctx, `UPDATE runners SET state=$2 WHERE id=$1`, id, store.RunnerRevoked); err != nil {
			return err
		}
		if err := upgradectl.CancelForRevoke(ctx, tx, id, name, actor); err != nil {
			return err
		}
		return store.Audit(ctx, tx, actor, "runner.revoke", map[string]any{"name": name})
	})
}

func (a *rpcAPI) DeleteRunner(ctx context.Context, req *connect.Request[apiv1.DeleteRunnerRequest]) (*connect.Response[apiv1.DeleteRunnerResponse], error) {
	if err := a.s.DeleteRunner(ctx, req.Msg.Name, rpcActor(ctx)); err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.DeleteRunnerResponse{}), nil
}

// DeleteRunner 删除已吊销的 Runner（PLAN #9.3）：从列表中移除，名称可以重新注册。
// 它的 attempt 属于结果、保留，记下 Runner 的名称（attempts 的 runner_name）；缓存清理请求、认证随机数随之删除。
// 没有吊销、或还有没结束的任务（吊销时正在执行、租约还没过期）时拒绝。
// 锁住 runners 行：并发的同名注册会等到删除提交后再按新 Runner 注册（吊销的 Runner 也不能再领取任务）。
func (s *Service) DeleteRunner(ctx context.Context, name, actor string) error {
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		var id int64
		var state string
		err := tx.QueryRow(ctx, `SELECT id, state FROM runners WHERE name=$1 FOR UPDATE`, name).Scan(&id, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("没有 Runner %s", name)
		}
		if err != nil {
			return err
		}
		if state != store.RunnerRevoked {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("没有吊销 Runner %s，先吊销再删除", name))
		}
		var running int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM jobs j JOIN attempts a ON a.id=j.current_attempt_id
				WHERE j.state='running' AND a.runner_id=$1`, id).Scan(&running); err != nil {
			return err
		}
		if running > 0 {
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("%s 还有 %d 个任务没有结束（租约过期后判为 Runner 失联），之后再删除", name, running))
		}
		tag, err := tx.Exec(ctx, `UPDATE attempts SET runner_name=$2 WHERE runner_id=$1`, id, name)
		if err != nil {
			return err
		}
		attempts := tag.RowsAffected()
		for _, q := range []string{
			`DELETE FROM auth_nonces WHERE runner_id=$1`,
			`UPDATE enrollment_tokens SET runner_id=NULL WHERE runner_id=$1`,
			`DELETE FROM runners WHERE id=$1`,
		} {
			if _, err := tx.Exec(ctx, q, id); err != nil {
				return err
			}
		}
		return store.Audit(ctx, tx, actor, "runner.delete", map[string]any{"name": name, "runner_id": id, "attempts": attempts})
	})
}

// SetRunnerDrain 设置或取消 Runner 的 drain（不再领取新 job）。
func (s *Service) SetRunnerDrain(ctx context.Context, name string, drain bool, actor string) error {
	action := "runner.undrain"
	if drain {
		action = "runner.drain"
	}
	defer s.kickAll()
	return s.db.Tx(ctx, func(tx pgx.Tx) error {
		var id int64
		var state string
		err := tx.QueryRow(ctx, `SELECT id, state FROM runners WHERE name=$1 FOR UPDATE`, name).Scan(&id, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("没有 Runner %s", name)
		}
		if err != nil {
			return err
		}
		if state == store.RunnerRevoked {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("已吊销 Runner %s，不能修改接单状态", name))
		}
		if _, err := tx.Exec(ctx, `UPDATE runners SET drain=$2 WHERE id=$1`, id, drain); err != nil {
			return err
		}
		return store.Audit(ctx, tx, actor, action, map[string]any{"name": name})
	})
}
