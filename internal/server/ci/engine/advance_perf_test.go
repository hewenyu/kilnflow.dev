package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

type repoCountingTx struct {
	pgx.Tx
	repoQueries int
}

func (c *repoCountingTx) count(sql string) {
	if strings.Contains(sql, "FROM repos") {
		c.repoQueries++
	}
}

func (c *repoCountingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c.count(sql)
	return c.Tx.Exec(ctx, sql, args...)
}

func (c *repoCountingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.count(sql)
	return c.Tx.Query(ctx, sql, args...)
}

func (c *repoCountingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.count(sql)
	return c.Tx.QueryRow(ctx, sql, args...)
}

func TestAdvanceRunHoistsGetRepoAcrossJobs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`UPDATE repos SET cache_salt = 'salt-hoist-v1' WHERE id = $1`, testRepoID)

	runID := e.newRun(runOpts{})
	const jobCount = 10
	jobIDs := make([]int64, jobCount)
	for i := range jobCount {
		name := fmt.Sprintf("job-%02d", i)
		jobIDs[i] = e.addJob(runID, jobOpts{
			key:  name,
			name: name,
			spec: workflow.Spec{
				Cache: true,
				Steps: []workflow.StepSpec{{Run: fmt.Sprintf("echo %d", i), Shell: "sh"}},
			},
		})
	}

	var repoQueries int
	e.tx(func(tx pgx.Tx) error {
		ct := &repoCountingTx{Tx: tx}
		if err := e.eng.AdvanceRun(e.ctx, ct, runID); err != nil {
			return err
		}
		repoQueries = ct.repoQueries
		return nil
	})
	if repoQueries != 1 {
		t.Fatalf("AdvanceRun 推进 %d 个需计算 action key 的 job 时查询了 repos 表 %d 次，期望仅 1 次", jobCount, repoQueries)
	}

	keys := make(map[string]bool, jobCount)
	for _, id := range jobIDs {
		j, err := cistore.GetJob(e.ctx, e.db, id, false)
		if err != nil {
			t.Fatal(err)
		}
		if j.State != store.JobPending || j.ActionKey == nil || *j.ActionKey == "" {
			t.Fatalf("job %d 应进入 pending 并算出非空 action_key：state=%s key=%v", id, j.State, j.ActionKey)
		}
		keys[*j.ActionKey] = true
	}
	if len(keys) != jobCount {
		t.Fatalf("不同步骤的 %d 个 job 仅算出 %d 个不同 action_key", jobCount, len(keys))
	}

	// 没有任何 waiting normal job 需要计算 action key 时，不应查询 repos 表。
	var idleQueries int
	e.tx(func(tx pgx.Tx) error {
		ct := &repoCountingTx{Tx: tx}
		if err := e.eng.AdvanceRun(e.ctx, ct, runID); err != nil {
			return err
		}
		idleQueries = ct.repoQueries
		return nil
	})
	if idleQueries != 0 {
		t.Fatalf("无需计算 action key 的 AdvanceRun 查询了 repos 表 %d 次，期望 0", idleQueries)
	}
}
