package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/managed"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// maxPoolCredential 是托管池平台凭据的长度上限。
const maxPoolCredential = 64 << 10

var (
	errNoManaged      = errors.New("这个 Server 没有启用托管执行")
	errPoolMissing    = errors.New("缺少托管池")
	errPoolCredential = fmt.Errorf("%w：凭据太长", managed.ErrInvalid)
	errPoolConfig     = fmt.Errorf("%w：config 必须是一个 JSON 对象", managed.ErrInvalid)
)

// PoolNotFoundError 表示要删除的托管池不存在。
type PoolNotFoundError struct{ Key string }

func (e *PoolNotFoundError) Error() string { return "托管池 " + e.Key + " 不存在" }

func managedCode(err error) connect.Code {
	if _, ok := errors.AsType[*PoolNotFoundError](err); ok {
		return connect.CodeNotFound
	}
	if errors.Is(err, managed.ErrInUse) || errors.Is(err, errNoManaged) {
		return connect.CodeFailedPrecondition
	}
	return connect.CodeInvalidArgument
}

func (a *rpcAPI) ListManagedPools(ctx context.Context, _ *connect.Request[apiv1.ListManagedPoolsRequest]) (*connect.Response[apiv1.ListManagedPoolsResponse], error) {
	pools, providers, err := a.s.ListManagedPools(ctx)
	if err != nil {
		return nil, rpcError(managedCode(err), err)
	}
	return connect.NewResponse(&apiv1.ListManagedPoolsResponse{Pools: pools, Providers: providers}), nil
}

func (a *rpcAPI) SetManagedPool(ctx context.Context, req *connect.Request[apiv1.SetManagedPoolRequest]) (*connect.Response[apiv1.SetManagedPoolResponse], error) {
	p, err := a.s.SetManagedPool(ctx, req.Msg.GetPool(), req.Msg.GetCredential(), rpcActor(ctx))
	if err != nil {
		return nil, rpcError(managedCode(err), err)
	}
	return connect.NewResponse(&apiv1.SetManagedPoolResponse{Pool: p}), nil
}

func (a *rpcAPI) DeleteManagedPool(ctx context.Context, req *connect.Request[apiv1.DeleteManagedPoolRequest]) (*connect.Response[apiv1.DeleteManagedPoolResponse], error) {
	if err := a.s.DeleteManagedPool(ctx, req.Msg.GetKey(), rpcActor(ctx)); err != nil {
		return nil, rpcError(managedCode(err), err)
	}
	return connect.NewResponse(&apiv1.DeleteManagedPoolResponse{}), nil
}

// ListManagedPools 返回全部托管池（不含凭据）和这个 Server 支持的 Provider。
func (s *Service) ListManagedPools(ctx context.Context) ([]*apiv1.ManagedPool, []string, error) {
	if s.managed == nil {
		return nil, nil, errNoManaged
	}
	list, err := managed.ListPools(ctx, s.db)
	if err != nil {
		return nil, nil, err
	}
	out := make([]*apiv1.ManagedPool, 0, len(list))
	for _, p := range list {
		out = append(out, managedPoolMsg(p, s.managed.Status(ctx, p)))
	}
	return out, s.managed.ProviderNames(), nil
}

// ManagedPoolSnapshots 返回用于调度兼容性判断的托管池快照（含 Provider 时限上限）；未启用托管执行时回退到静态表查询。
func (s *Service) ManagedPoolSnapshots(ctx context.Context) ([]scheduler.ManagedPool, error) {
	if s.managed != nil {
		return s.managed.Pools(ctx)
	}
	return scheduler.LoadStaticManagedPools(ctx, s.db)
}

// SetManagedPool 新建或覆盖一个托管池。credential 为空时保留已有的凭据；凭据只写入密文，不进入审计日志和错误信息。
// 配置无效时返回包装 managed.ErrInvalid 的错误。
func (s *Service) SetManagedPool(ctx context.Context, m *apiv1.ManagedPool, cred []byte, actor string) (*apiv1.ManagedPool, error) {
	switch {
	case s.managed == nil:
		return nil, errNoManaged
	case m == nil:
		return nil, errPoolMissing
	case len(cred) > maxPoolCredential:
		return nil, errPoolCredential
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(m.Config), &obj); err != nil || obj == nil {
		return nil, errPoolConfig
	}
	if len(cred) == 0 {
		cred = nil
	}
	p := &managed.Pool{
		Key: m.Key, Provider: m.Provider, Enabled: m.Enabled, Platforms: m.Platforms, Capabilities: m.Capabilities,
		PerJob: store.Resources{CPU: m.Cpu, Memory: m.MemoryBytes}, MaxConcurrent: int(m.MaxConcurrent), MonthlyMinutes: int(m.MonthlyMinutes),
		Config: json.RawMessage(m.Config),
	}
	if p.Capabilities == nil {
		p.Capabilities = []string{}
	}
	var (
		saved       *managed.Pool
		unavailable string
	)
	if err := s.managed.Save(ctx, p, cred, func(tx pgx.Tx) error {
		if err := store.Audit(ctx, tx, actor, "managed_pool.set", map[string]any{
			"key": p.Key, "provider": p.Provider, "enabled": p.Enabled, "platforms": p.Platforms, "max_concurrent": p.MaxConcurrent,
			"monthly_minutes": p.MonthlyMinutes, "credential_replaced": cred != nil,
		}); err != nil {
			return err
		}
		var err error
		saved, err = managed.GetPool(ctx, tx, p.Key)
		if err != nil {
			return err
		}
		unavailable = s.managed.StatusInTx(ctx, tx, saved)
		return nil
	}); err != nil {
		return nil, err
	}
	if saved == nil {
		return nil, nil
	}
	return managedPoolMsg(saved, unavailable), nil
}

// DeleteManagedPool 删除一个托管池；不存在时返回 *PoolNotFoundError，还有没结束的执行时返回 managed.ErrInUse。
func (s *Service) DeleteManagedPool(ctx context.Context, key, actor string) error {
	if s.managed == nil {
		return errNoManaged
	}
	err := s.managed.Delete(ctx, key, func(tx pgx.Tx) error {
		return store.Audit(ctx, tx, actor, "managed_pool.delete", map[string]any{"key": key})
	})
	if errors.Is(err, managed.ErrNotFound) {
		return &PoolNotFoundError{Key: key}
	}
	return err
}

func managedPoolMsg(p *managed.Pool, unavailable string) *apiv1.ManagedPool {
	return &apiv1.ManagedPool{
		Key: p.Key, Provider: p.Provider, Enabled: p.Enabled, Platforms: p.Platforms, Capabilities: p.Capabilities,
		Cpu: p.PerJob.CPU, MemoryBytes: p.PerJob.Memory, MaxConcurrent: int32(p.MaxConcurrent), MonthlyMinutes: int32(p.MonthlyMinutes), //nolint:gosec // G115：两者保存时已限制在 int32 范围内（来自 int32 的请求字段）
		Config: string(p.Config), UsedSeconds: p.UsedSeconds, Unavailable: unavailable, UpdatedAt: p.UpdatedAt.Unix(),
	}
}
