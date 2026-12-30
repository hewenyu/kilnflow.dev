package cistore

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// sqlRecorder 记录收到的 SQL 和参数并返回错误：只检查生成的语句，不访问数据库。
type sqlRecorder struct {
	sql  string
	args []any
}

func (q *sqlRecorder) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	q.sql, q.args = sql, args
	return nil, errors.New("停止")
}

func (q *sqlRecorder) QueryRow(context.Context, string, ...any) pgx.Row {
	panic("不应使用 QueryRow")
}

// TestRunWorkflowsSQL：按是否有仓库给出递归 CTE loose index scan 语句，不含 SELECT DISTINCT 或 OR。
func TestRunWorkflowsSQL(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name         string
		repoID       int64
		wantContains []string
		wantAbsent   []string
		args         []any
	}{
		{
			name:         "全部仓库",
			wantContains: []string{"WITH RECURSIVE w AS", "JOIN LATERAL", "r.workflow > w.workflow", "LIMIT $1"},
			wantAbsent:   []string{"SELECT DISTINCT", " OR ", "repo_id"},
			args:         []any{200},
		},
		{
			name:         "单个仓库",
			repoID:       42,
			wantContains: []string{"WITH RECURSIVE w AS", "JOIN LATERAL", "WHERE repo_id=$1 ORDER BY workflow LIMIT 1", "r.repo_id=$1 AND r.workflow > w.workflow", "LIMIT $2"},
			wantAbsent:   []string{"SELECT DISTINCT", " OR "},
			args:         []any{int64(42), 200},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := &sqlRecorder{}
			_, err := RunWorkflows(t.Context(), q, c.repoID, 200)
			if err == nil {
				t.Fatal("Query 返回错误时应返回错误")
			}
			for _, sub := range c.wantContains {
				if !strings.Contains(q.sql, sub) {
					t.Errorf("SQL 应包含 %q：\n%s", sub, q.sql)
				}
			}
			for _, sub := range c.wantAbsent {
				if strings.Contains(q.sql, sub) {
					t.Errorf("SQL 不应包含 %q：\n%s", sub, q.sql)
				}
			}
			if !slices.Equal(q.args, c.args) {
				t.Errorf("参数 = %v，应为 %v", q.args, c.args)
			}
		})
	}
}

// TestQueryRunsSQL：列表查询只取摘要列（不含 r.inputs 和全量 r.github_ctx），带扩展名的 workflow 筛选不使用 OR。
func TestQueryRunsSQL(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name         string
		filter       RunFilter
		wantContains []string
		wantAbsent   []string
	}{
		{
			name:         "摘要列不读全量 JSONB",
			filter:       RunFilter{Limit: 50},
			wantContains: []string{"coalesce(r.github_ctx->>'head_ref', '')"},
			wantAbsent:   []string{"r.inputs", "r.github_ctx,"},
		},
		{
			name:         "带 .yml 扩展名的 workflow 走精确匹配不含 OR",
			filter:       RunFilter{RepoID: 10, Workflow: "ci.yml", Limit: 50},
			wantContains: []string{"r.repo_id=$2", "r.workflow=$3"},
			wantAbsent:   []string{" OR ", "workflow_name=$"},
		},
		{
			name:         "带 .yaml 扩展名的 workflow 走精确匹配不含 OR",
			filter:       RunFilter{Workflow: "release.yaml", Limit: 50},
			wantContains: []string{"r.workflow=$2"},
			wantAbsent:   []string{" OR ", "workflow_name=$"},
		},
		{
			name:         "无扩展名的 workflow 兼容文件名与 workflow_name",
			filter:       RunFilter{Workflow: "ci", Limit: 50},
			wantContains: []string{"r.workflow IN ($2, $2||'.yml', $2||'.yaml') OR r.workflow_name=$2"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := &sqlRecorder{}
			_, _, err := QueryRuns(t.Context(), q, &c.filter)
			if err == nil {
				t.Fatal("Query 返回错误时应返回错误")
			}
			for _, sub := range c.wantContains {
				if !strings.Contains(q.sql, sub) {
					t.Errorf("SQL 应包含 %q：\n%s", sub, q.sql)
				}
			}
			for _, sub := range c.wantAbsent {
				if strings.Contains(q.sql, sub) {
					t.Errorf("SQL 不应包含 %q：\n%s", sub, q.sql)
				}
			}
		})
	}
}

// TestQueryCIRunnersSQL：按缓存投影模式控制 cache_report 读取，pool 条件直接下推到 SQL。
func TestQueryCIRunnersSQL(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name         string
		query        CIRunnerQuery
		wantContains []string
		wantAbsent   []string
		wantArgs     []any
	}{
		{
			name:         "CacheReportNone 不读取 cache_report",
			query:        CIRunnerQuery{Cache: CacheReportNone},
			wantContains: []string{"r.kind='ci'", "c.archived_at IS NULL"},
			wantAbsent:   []string{"c.cache_report,", "c.cache_report ", "c.cache_report->", "c.cache_report\n", " OR "},
		},
		{
			name:         "CacheReportBytes 在 SQL 中汇总总字节且下推 pool",
			query:        CIRunnerQuery{Pool: "linux", Cache: CacheReportBytes},
			wantContains: []string{"c.pool=$1", "jsonb_array_elements(c.cache_report->'entries')"},
			wantAbsent:   []string{", c.cache_report,", ", c.cache_report ", " OR "},
			wantArgs:     []any{"linux"},
		},
		{
			name:         "CacheReportFull 按名称读取完整 cache_report 且不隐藏已归档",
			query:        CIRunnerQuery{Name: "arm", Cache: CacheReportFull},
			wantContains: []string{"r.name=$1", ", c.cache_report"},
			wantAbsent:   []string{"c.archived_at IS NULL", "jsonb_array_elements", " OR "},
			wantArgs:     []any{"arm"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := &sqlRecorder{}
			_, err := QueryCIRunners(t.Context(), q, c.query)
			if err == nil {
				t.Fatal("Query 返回错误时应返回错误")
			}
			for _, sub := range c.wantContains {
				if !strings.Contains(q.sql, sub) {
					t.Errorf("SQL 应包含 %q：\n%s", sub, q.sql)
				}
			}
			for _, sub := range c.wantAbsent {
				if strings.Contains(q.sql, sub) {
					t.Errorf("SQL 不应包含 %q：\n%s", sub, q.sql)
				}
			}
			if !slices.Equal(q.args, c.wantArgs) {
				t.Errorf("参数 = %v，应为 %v", q.args, c.wantArgs)
			}
		})
	}
}
