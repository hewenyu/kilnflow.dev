package runnerapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// caller 是执行接口的调用方：注册过的 CI Runner，或托管执行的一次性 Runner（只能操作 token 对应的那一次 attempt）。
type caller struct {
	runnerID  int64
	attemptID int64
}

func (c caller) managed() bool { return c.attemptID != 0 }

// owns 判断 attempt 属于调用方；owner 是 attempts.runner_id（托管 attempt、已删除的 Runner 为 0）。
func (c caller) owns(attemptID, owner int64) bool {
	if c.managed() {
		return attemptID == c.attemptID
	}
	return owner == c.runnerID
}

// actor 是审计日志中的操作者。
func (c caller) actor() string {
	if c.managed() {
		return fmt.Sprintf("attempt:%d", c.attemptID)
	}
	return fmt.Sprintf("runner:%d", c.runnerID)
}

// authorize 校验请求的凭据：attempt token（托管执行的一次性 Runner），或 CI Runner 的 access token（AI 执行节点的执行接口是
// airunner.v2，PLAN #33.6）。
func (s *Service) authorize(ctx context.Context, h interface{ Header() http.Header }) (caller, error) {
	if tok, ok := strings.CutPrefix(h.Header().Get("Authorization"), "Bearer "); ok && strings.HasPrefix(tok, cistore.AttemptTokenPrefix) {
		id, ok, err := cistore.AttemptOfToken(ctx, s.db, tok)
		if err != nil {
			return caller{}, err
		}
		if !ok {
			return caller{}, connect.NewError(connect.CodeUnauthenticated, errAttemptToken)
		}
		return caller{attemptID: id}, nil
	}
	id, err := s.auth.AuthorizeKind(ctx, h.Header(), store.RunnerKindCI)
	return caller{runnerID: id}, err
}

var errAttemptToken = errors.New("attempt token 无效或已作废")

// StartAttempt 把一次托管 attempt 的 JobSpec 交给它的一次性 Runner，并记录执行开始。重复调用返回同一份 JobSpec。
// job 已请求取消时阻止下发，返回 cancelled=true 让一次性 Runner 退出（由对账确认平台结束）。
// job 本身的问题导致生成不了 JobSpec 时 job 直接失败（平台上没有执行过任何 step）。
func (s *Service) StartAttempt(ctx context.Context, req *connect.Request[runnerv1.StartAttemptRequest]) (*connect.Response[runnerv1.StartAttemptResponse], error) {
	who, err := s.authorize(ctx, req)
	if err != nil {
		return nil, err
	}
	if !who.managed() {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("StartAttempt 只接受 attempt token"))
	}
	var (
		spec      *runnerv1.JobSpec
		bad       *specError
		cancelled bool
	)
	err = s.db.Tx(ctx, func(tx pgx.Tx) error {
		spec, bad, cancelled = nil, nil, false
		ref := &runnerv1.AttemptRef{AttemptId: who.attemptID}
		err := tx.QueryRow(ctx, `SELECT epoch FROM attempts WHERE id=$1`, who.attemptID).Scan(&ref.Epoch)
		if errors.Is(err, pgx.ErrNoRows) {
			return rpcerr.StaleEpoch()
		}
		if err != nil {
			return err
		}
		runs, err := lockAttemptRuns(ctx, tx, ref)
		if err != nil {
			return err
		}
		j, err := s.attemptJob(ctx, tx, who, ref, true)
		if err != nil {
			return err
		}
		if p := req.Msg.GetPlatform(); p != j.Platform {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("job 的平台是 %s，这次执行在 %s 上", j.Platform, p))
		}
		if j.CancelRequested {
			cancelled = true
			return nil
		}
		exec, err := cistore.GetAttemptExec(ctx, tx, j.CurrentAttemptID)
		if err != nil {
			return err
		}
		if exec.Phase != cistore.PhaseRunning {
			err := s.engine.MarkStarted(ctx, tx, j.ID, ref.AttemptId, ref.Epoch)
			if errors.Is(err, engine.ErrStale) {
				return rpcerr.StaleEpoch()
			}
			if err != nil {
				return err
			}
		}
		spec, err = s.buildJobSpec(ctx, tx, j, ref.AttemptId, ref.Epoch)
		if errors.As(err, &bad) {
			res := engine.AttemptResult{Outcome: store.OutcomeFailed, Message: "无法生成下发给 Runner 的 job：" + bad.Error()}
			return s.engine.FinishObserved(ctx, tx, j, res, runs)
		}
		if err != nil {
			return err
		}
		spec.Ref = ref
		return nil
	})
	if err != nil {
		return nil, err
	}
	if cancelled {
		return connect.NewResponse(&runnerv1.StartAttemptResponse{Cancelled: true}), nil
	}
	s.hub.All()
	if bad != nil {
		s.engine.AttemptEnded(ctx, who.attemptID)
		return nil, connect.NewError(connect.CodeFailedPrecondition, bad)
	}
	return connect.NewResponse(&runnerv1.StartAttemptResponse{Job: spec}), nil
}
