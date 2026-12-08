package managed

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// inflight 是一个已经越过预留、还没有结束的托管 attempt。
type inflight struct {
	scheduler.Reservation
	Pool            string
	Phase           cistore.Phase
	ExternalID      string
	SinceSubmit     time.Duration
	CancelRequested bool
}

func (a *inflight) started() bool { return a.Phase == cistore.PhaseRunning }

// Reconcile 用平台的观察推进在途的托管 attempt（只看越过预留、还没有结束的）：补上提交时没拿到的平台标识，把取消传给平台，
// 结束平台上已经不在执行的。单个 attempt 的失败不影响其他的，下一轮再试。
func (s *Service) Reconcile(ctx context.Context) error {
	rows, err := s.db.Query(ctx, `SELECT a.job_id, a.id, a.epoch, a.managed_pool, a.phase, coalesce(a.external_id, ''),
			coalesce(extract(epoch FROM now() - a.submitted_at), 0)::float8, j.cancel_requested
		FROM attempts a JOIN jobs j ON j.current_attempt_id=a.id AND j.epoch=a.epoch
		WHERE a.managed_pool IS NOT NULL AND a.outcome IS NULL AND a.phase <> $1 AND j.state=$2 ORDER BY a.id`,
		cistore.PhaseReserved, store.JobRunning)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*inflight, error) {
		var a inflight
		var since float64
		err := r.Scan(&a.JobID, &a.AttemptID, &a.Epoch, &a.Pool, &a.Phase, &a.ExternalID, &since, &a.CancelRequested)
		a.SinceSubmit = time.Duration(since * float64(time.Second))
		return &a, err
	})
	if err != nil {
		return err
	}
	pools := map[string]*Pool{}
	for _, a := range list {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p, ok := pools[a.Pool]
		if !ok {
			if p, err = GetPool(ctx, s.db, a.Pool); err != nil {
				return err
			}
			pools[a.Pool] = p
		}
		if err := s.reconcileOne(ctx, p, a); err != nil {
			s.log.Warn("托管执行对账失败，下一轮再试", "pool", a.Pool, "job", a.JobID, "attempt", a.AttemptID, "err", err)
		}
	}
	return nil
}

func (s *Service) reconcileOne(ctx context.Context, p *Pool, a *inflight) error {
	if p == nil {
		return fmt.Errorf("托管池 %s 已不存在，无法确认这次执行是否结束", a.Pool)
	}
	if a.Phase == cistore.PhaseSubmitting {
		// 提交的调用还可能在进行；超过它的时限仍停在 submitting 说明结果没有记下（Server 重启），按结果不明对账
		if a.SinceSubmit <= s.cfg.SubmitTimeout+recordTimeout {
			return nil
		}
		if err := s.markUnknown(ctx, a.Reservation); err != nil {
			return err
		}
		a.Phase = cistore.PhaseUnknown
		s.hub.All()
	}
	prov, err := s.provider(ctx, p)
	if err != nil {
		return err
	}
	if a.CancelRequested && a.ExternalID != "" {
		if err := prov.Cancel(ctx, a.ExternalID); err != nil {
			return fmt.Errorf("请求平台取消：%w", err)
		}
	}
	obs, err := prov.Observe(ctx, TagFor(a.AttemptID, a.Epoch), a.ExternalID)
	if err != nil {
		return fmt.Errorf("观察平台上的执行：%w", err)
	}
	switch obs.State {
	case StateAbsent:
		if a.SinceSubmit <= s.cfg.AbsentAfter {
			return nil
		}
		res := engine.AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: errClassAbsent, Message: "提交结果不明，平台上没有这次执行"}
		if a.ExternalID != "" {
			res.ErrClass, res.Message = errClassLost, "平台上找不到这次执行（"+a.ExternalID+"）"
		}
		return s.finish(ctx, a.Reservation, res, a.started())
	case StateQueued, StateRunning:
		if a.ExternalID != "" {
			return nil
		}
		// 平台标识补上之后，取消请求在下一轮传给平台
		err := s.db.Tx(ctx, func(tx pgx.Tx) error {
			return s.engine.MarkQueued(ctx, tx, a.JobID, a.AttemptID, a.Epoch, obs.ExternalID, obs.URL)
		})
		if err != nil && !errors.Is(err, engine.ErrStale) {
			return err
		}
		s.hub.All()
		return nil
	case StateEnded:
		res, ran := endResult(a, obs)
		return s.finish(ctx, a.Reservation, res, ran)
	}
	return fmt.Errorf("Provider 返回了不认识的状态 %q", obs.State)
}

// endResult 把平台上已经结束、却没有交回结果的执行换成 attempt 的结果，以及平台上是否执行过。
func endResult(a *inflight, obs Observation) (engine.AttemptResult, bool) {
	detail := ""
	if obs.Detail != "" {
		detail = "：" + obs.Detail
	}
	switch obs.End {
	case EndTimedOut:
		return engine.AttemptResult{Outcome: store.OutcomeTimedOut, ErrClass: errClassTimeout, Message: "超时（平台判定）"}, a.started()
	case EndCancelled:
		if a.CancelRequested {
			return engine.AttemptResult{Outcome: store.OutcomeCancelled, Message: "已取消"}, a.started()
		}
		return engine.AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: errClassLost, Message: "执行在平台上被取消" + detail}, a.started()
	case EndExpired:
		return engine.AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: errClassExpired, Message: "在平台上排队太久，没有执行" + detail}, false
	}
	return engine.AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: errClassLost, Message: "托管执行已经结束，没有交回结果" + detail}, a.started()
}
