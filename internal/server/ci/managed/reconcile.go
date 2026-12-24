package managed

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

// inflight 是一个已经越过预留、还没有结束的托管 attempt。
type inflight struct {
	scheduler.Reservation
	Pool        string
	Phase       cistore.Phase
	ExternalID  string
	SubmitTag   string
	SinceSubmit time.Duration
	// Timeout 是 job 的时限（平台按它加余量强制结束执行）。
	Timeout         time.Duration
	CancelRequested bool
}

type poolBatch struct {
	key   string
	pool  *Pool
	items []*inflight
}

func (s *Service) loadInflightPools(ctx context.Context) ([]poolBatch, error) {
	rows, err := s.db.Query(ctx, `SELECT a.job_id, a.id, a.epoch, a.managed_pool, a.phase, coalesce(a.external_id, ''), coalesce(a.submit_tag, ''),
			coalesce(extract(epoch FROM now() - a.submitted_at), 0)::float8,
			CASE WHEN (j.spec->>'timeout_minutes')::int > 0 THEN (j.spec->>'timeout_minutes')::int ELSE $3 END, j.cancel_requested
		FROM attempts a JOIN jobs j ON j.current_attempt_id=a.id AND j.epoch=a.epoch
		WHERE a.managed_pool IS NOT NULL AND a.outcome IS NULL AND a.phase <> $1 AND j.state=$2 ORDER BY a.id`,
		cistore.PhaseReserved, store.JobRunning, workflow.DefaultTimeoutMinutes)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (*inflight, error) {
		var a inflight
		var since float64
		var minutes int
		err := r.Scan(&a.JobID, &a.AttemptID, &a.Epoch, &a.Pool, &a.Phase, &a.ExternalID, &a.SubmitTag, &since, &minutes, &a.CancelRequested)
		a.SinceSubmit, a.Timeout = time.Duration(since*float64(time.Second)), time.Duration(minutes)*time.Minute
		return &a, err
	})
	if err != nil {
		return nil, err
	}
	var batches []poolBatch
	idx := map[string]int{}
	for _, a := range list {
		i, ok := idx[a.Pool]
		if !ok {
			p, err := GetPool(ctx, s.db, a.Pool)
			if err != nil {
				return nil, err
			}
			i = len(batches)
			idx[a.Pool] = i
			batches = append(batches, poolBatch{key: a.Pool, pool: p})
		}
		batches[i].items = append(batches[i].items, a)
	}
	return batches, nil
}

func (s *Service) tryStartPoolReconcile(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reconciling[key] {
		return false
	}
	s.reconciling[key] = true
	return true
}

func (s *Service) endPoolReconcile(key string) {
	s.mu.Lock()
	delete(s.reconciling, key)
	s.mu.Unlock()
}

func (s *Service) reconcilePool(ctx context.Context, b poolBatch) {
	for _, a := range b.items {
		if ctx.Err() != nil {
			return
		}
		rctx, cancel := context.WithTimeout(ctx, defaultReconcileTimeout)
		err := s.reconcileOne(rctx, b.pool, a)
		cancel()
		if err != nil && ctx.Err() == nil {
			s.log.Warn("托管执行对账失败，下一轮再试", "pool", a.Pool, "job", a.JobID, "attempt", a.AttemptID, "err", err)
		}
	}
}

// reconcileAsync 按池异步触发一轮有界并发对账，跳过当前已在对账中的池，避免单个慢池阻塞其他池的周期对账与取消。
func (s *Service) reconcileAsync(ctx context.Context, wg *sync.WaitGroup, sem chan struct{}) error {
	batches, err := s.loadInflightPools(ctx)
	if err != nil {
		return err
	}
	for _, b := range batches {
		if !s.tryStartPoolReconcile(b.key) {
			continue
		}
		select {
		case sem <- struct{}{}:
		default:
			s.endPoolReconcile(b.key)
			continue
		}
		wg.Go(func() {
			defer func() {
				<-sem
				s.endPoolReconcile(b.key)
			}()
			s.reconcilePool(ctx, b)
		})
	}
	return nil
}

// Reconcile 用平台的观察推进在途的托管 attempt（只看越过预留、还没有结束的）：补上提交时没拿到的平台标识，把取消传给平台，
// 结束平台上已经不在执行的。不同池按有界并发隔离对账，单个池或 attempt 的慢查询/失败不影响其他的。
func (s *Service) Reconcile(ctx context.Context) error {
	batches, err := s.loadInflightPools(ctx)
	if err != nil {
		return err
	}
	if len(batches) == 0 {
		return nil
	}
	sem := make(chan struct{}, maxReconcilePools)
	var wg sync.WaitGroup
	for _, b := range batches {
		if ctx.Err() != nil {
			break
		}
		if !s.tryStartPoolReconcile(b.key) {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			s.endPoolReconcile(b.key)
			continue
		}
		wg.Go(func() {
			defer func() {
				<-sem
				s.endPoolReconcile(b.key)
			}()
			s.reconcilePool(ctx, b)
		})
	}
	wg.Wait()
	return ctx.Err()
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
	var cancelErr error
	if a.CancelRequested && a.ExternalID != "" {
		cancelErr = prov.Cancel(ctx, a.ExternalID)
	}
	tag := a.SubmitTag
	if tag == "" {
		tag = TagFor(a.AttemptID, a.Epoch)
	}
	obs, err := prov.Observe(ctx, tag, a.ExternalID)
	if err != nil {
		if cancelErr != nil {
			return fmt.Errorf("请求平台取消：%w；观察平台上的执行：%w", cancelErr, err)
		}
		return fmt.Errorf("观察平台上的执行：%w", err)
	}
	switch obs.State {
	case StateAbsent:
		if a.SinceSubmit <= s.cfg.AbsentAfter {
			if cancelErr != nil {
				return fmt.Errorf("请求平台取消：%w", cancelErr)
			}
			return nil
		}
		if err := s.finishUnseen(ctx, a); err != nil {
			return err
		}
		return nil
	case StateQueued, StateRunning:
		if a.ExternalID == "" {
			// 平台标识补上之后，取消请求在下一轮传给平台
			err := s.db.Tx(ctx, func(tx pgx.Tx) error {
				return s.engine.MarkQueued(ctx, tx, a.JobID, a.AttemptID, a.Epoch, obs.ExternalID, obs.URL)
			})
			if err != nil && !errors.Is(err, engine.ErrStale) {
				return err
			}
			s.hub.All()
		}
		if cancelErr != nil {
			return fmt.Errorf("请求平台取消：%w", cancelErr)
		}
		return nil
	case StateEnded:
		return s.finish(ctx, a.Reservation, endResult(a, obs))
	}
	return fmt.Errorf("Provider 返回了不认识的状态 %q", obs.State)
}

// finishUnseen 处理在平台上查不到的 attempt（提交结果不明、按标记查不到，或者按平台标识查不到）。查不到不等于不存在：
// 一次性 Runner 带着 token 来取过任务，执行就确实存在。没有取过任务的直接结束；取过的不结束，直到从它开始执行算起超过
// job 的时限加余量——平台到那时一定已经强制结束了它——才按丢失结束。排队的时间不算在执行时限里。
func (s *Service) finishUnseen(ctx context.Context, a *inflight) error {
	limit := a.Timeout + s.cfg.TimeoutMargin
	return s.finishWith(ctx, a.Reservation, func(started bool, running time.Duration) (engine.AttemptResult, bool) {
		switch {
		case started && running <= limit:
			return engine.AttemptResult{}, false
		case started:
			return engine.AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: errClassLost, Message: "托管执行超过时限仍没有交回结果，平台上查不到它"}, true
		case a.ExternalID != "":
			return engine.AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: errClassLost, Message: "平台上找不到这次执行（" + a.ExternalID + "）"}, true
		}
		return engine.AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: errClassAbsent, Message: "提交结果不明，平台上没有这次执行"}, true
	})
}

// endResult 把平台上已经结束、却没有交回结果的执行换成 attempt 的结果。
func endResult(a *inflight, obs Observation) engine.AttemptResult {
	detail := ""
	if obs.Detail != "" {
		detail = "：" + obs.Detail
	}
	switch obs.End {
	case EndTimedOut:
		return engine.AttemptResult{Outcome: store.OutcomeTimedOut, ErrClass: errClassTimeout, Message: "超时（平台判定）"}
	case EndCancelled:
		if a.CancelRequested {
			return engine.AttemptResult{Outcome: store.OutcomeCancelled, Message: "已取消"}
		}
		return engine.AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: errClassLost, Message: "执行在平台上被取消" + detail}
	case EndExited:
		if a.CancelRequested {
			return engine.AttemptResult{Outcome: store.OutcomeCancelled, Message: "已取消"}
		}
	case EndExpired:
		return engine.AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: errClassExpired, Message: "在平台上排队太久，没有执行" + detail}
	}
	return engine.AttemptResult{Outcome: store.OutcomeInfraError, ErrClass: errClassLost, Message: "托管执行已经结束，没有交回结果" + detail}
}
