// Package mergequeue 实现合并队列（PLAN #28）：PR 加 label kiln:merge 即入队，按入队顺序一次处理一个；
// 队首的 head 验证通过（pull_request run 全部通过）且不落后于默认分支时合并，落后时更新 PR 分支，
// 等新 head 验证通过后再合并。
//
// 每个仓库只有一个执行者（Process，持有仓库级的 advisory lock），每次按最新状态重新判断（decide）。webhook、run 结束、
// 默认分支 push、Dashboard 只发出通知（outbox 记录 mergequeue.repo）；入队只插入新行。写操作由 Server 调平台接口
// （internal/forge）执行。
package mergequeue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/forge"
	"github.com/hewenyu/kilnflow.dev/internal/server/mqevents"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// Label 是表示"加入合并队列"的 PR label。
const Label = "kiln:merge"

// merge_queue.state 的取值。
const (
	StateQueued  = "queued"
	StateMerged  = "merged"
	StateRemoved = "removed"
)

// merge_queue.action 的取值。
const (
	actionNone     = "none"
	actionUpdating = "updating"
	actionRemoving = "removing"
	// actionMerging：已经请求合并、还不知道结果。之后看到 PR 已合并时按队列自己合并的处理（关闭关联的 issue）。
	actionMerging = "merging"
)

// sweepInterval 是兜底检查的间隔：队列非空的仓库每隔这么久检查一次（处理超时和丢失的 webhook）。
const sweepInterval = 5 * time.Minute

// prPlanRetention 是 pr_plans 的最低保留期限：保留至少 30 天，避免打开多日的 PR 入队时被误判未规划。
const prPlanRetention = 30 * 24 * time.Hour

// auditActor 是审计日志中合并队列自己的操作者。
const auditActor = "mergequeue"

// ForgeFunc 返回仓库的平台接口。
type ForgeFunc func(repo *store.Repo) forge.Repo

// Deps 是 Service 的依赖。
type Deps struct {
	DB *store.DB
	// Forge 为 nil（没有配置 GitHub App）时不处理队列。
	Forge  ForgeFunc
	Outbox *outbox.Writer
	// Hub 在写入通知后唤醒 outbox worker；可以为 nil（等 worker 的兜底轮询）。
	Hub *notify.Hub
	Log *slog.Logger
	// PublicURL 是 Dashboard 的地址，用于 PR 评论中的链接；可以为空。
	PublicURL string
	// Verifications 是 PR 的验证来源（CI），由组装层注入（PLAN #30.3）。
	Verifications []store.VerificationSource
}

// merge_queue.removal 的取值：自动出队的类别（其他出队为空）。
const (
	// RemovalConflictAuthor：与目标分支冲突，等待提交者（或人）解决。
	RemovalConflictAuthor = "conflict_author"
)

// Service 是合并队列：入队、移除、列出，以及执行者 Process。
type Service struct {
	db        *store.DB
	forge     ForgeFunc
	outbox    *outbox.Writer
	hub       *notify.Hub
	log       *slog.Logger
	publicURL string
	now       func() time.Time
	// verifications 是 PR 的验证来源。
	verifications []store.VerificationSource
}

// New 返回 Service。
func New(d Deps) *Service {
	return &Service{
		db: d.DB, forge: d.Forge, outbox: d.Outbox, hub: d.Hub, log: d.Log, publicURL: d.PublicURL, now: time.Now, verifications: d.Verifications,
	}
}

// Entry 是 merge_queue 的一行。
type Entry struct {
	ID      int64
	RepoID  int64
	PR      int
	State   string
	HeadSHA string
	// BaseRef 是排队项最近观测到的目标分支（PLAN #28.5）：用于展示、按目标分支计算排位和 action=updating 期间 PR 改投
	// 目标分支的检测。调度时以平台上的 PR 目标分支为唯一权威，读到后回填这里。旧行为空串。
	BaseRef    string
	EnqueuedBy string
	Action     string
	ActionHead string
	// ActionBase 是发起 action=updating 时那次更新的目标分支（PLAN #28.5）：期间 PR 改投分支时，接受更新产生的新 head
	// 按它核对，绝不把 dev 更新出来的合并提交当成 main 的更新。旧行为空串（未知，按 BaseRef 兼容判断）。
	ActionBase  string
	ActionAt    *time.Time
	ActionTries int
	// Status、Reason 是中文说明（CLI、日志和评论用）；StatusNote、ReasonNote 是同一个判断的原因码和原始参数（Dashboard 按语言
	// 显示，见 notes.go）。升级前的旧行原因码为空。
	Status     string
	Reason     string
	StatusNote Note
	ReasonNote Note
	MergeSHA   string
	// CommentState 是出队评论的状态：attempted 表示已经尝试过（PLAN #29.8，结果不明时不再评论）。
	CommentState string
	// MergeLabels 是请求合并时 PR 的 label（merge_labels，与 action=merging 一起写下；nil 表示没有记下）：自动打 tag 用它
	// 决定版本号，合并的响应丢失后重新读到的 label 可能已经被人整理过（PLAN #29.4）。
	MergeLabels []string
	// Removal 是自动出队的类别（RemovalConflictAuthor，其他出队为空）。
	Removal string
	// IssuesState、IssuesTries 是队列合并后关闭关联 issue 的进度（pending、done、failed；不需要关闭时为空）和失败次数。
	IssuesState string
	IssuesTries int
	EnqueuedAt  time.Time
	UpdatedAt   time.Time
	FinishedAt  *time.Time
}

const entryCols = `id, repo_id, pr_number, state, head_sha, base_ref, enqueued_by, action, action_head, action_base, action_at, action_tries,
	status, reason, status_code, status_params, reason_code, reason_params, merge_sha, comment_state, merge_labels, removal,
	issues_state, issues_tries, enqueued_at, updated_at, finished_at`

func scanEntries(rows pgx.Rows) ([]*Entry, error) {
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (*Entry, error) {
		var e Entry
		err := r.Scan(&e.ID, &e.RepoID, &e.PR, &e.State, &e.HeadSHA, &e.BaseRef, &e.EnqueuedBy, &e.Action, &e.ActionHead, &e.ActionBase,
			&e.ActionAt, &e.ActionTries, &e.Status, &e.Reason, &e.StatusNote.Code, &e.StatusNote.Params, &e.ReasonNote.Code,
			&e.ReasonNote.Params, &e.MergeSHA, &e.CommentState, &e.MergeLabels, &e.Removal, &e.IssuesState, &e.IssuesTries,
			&e.EnqueuedAt, &e.UpdatedAt, &e.FinishedAt)
		return &e, err
	})
}

// Queued 返回指定仓库正在排队的项，每个仓库内按入队顺序排列。
func Queued(ctx context.Context, q store.Querier, repoIDs ...int64) ([]*Entry, error) {
	rows, err := q.Query(ctx, `SELECT `+entryCols+` FROM merge_queue
		WHERE repo_id=ANY($1) AND state='queued' ORDER BY repo_id, id`, repoIDs)
	if err != nil {
		return nil, err
	}
	return scanEntries(rows)
}

// Recent 返回每个仓库最近结束（合并或出队）的 limit 项，按结束时间新的在前。
func Recent(ctx context.Context, q store.Querier, repoIDs []int64, limit int) ([]*Entry, error) {
	rows, err := q.Query(ctx, `SELECT e.* FROM unnest($1::bigint[]) AS r(rid)
		CROSS JOIN LATERAL (
			SELECT `+entryCols+` FROM merge_queue WHERE repo_id=r.rid AND state<>'queued'
			ORDER BY finished_at DESC, id DESC LIMIT $2
		) e ORDER BY e.repo_id, e.finished_at DESC, e.id DESC`, repoIDs, limit)
	if err != nil {
		return nil, err
	}
	return scanEntries(rows)
}

// Latest 返回 PR 最近的一项（正在排队的优先）；没有时返回 nil。
func Latest(ctx context.Context, q store.Querier, repoID int64, pr int) (*Entry, error) {
	rows, err := q.Query(ctx, `SELECT `+entryCols+` FROM merge_queue WHERE repo_id=$1 AND pr_number=$2
		ORDER BY state='queued' DESC, id DESC LIMIT 1`, repoID, pr)
	if err != nil {
		return nil, err
	}
	es, err := scanEntries(rows)
	if err != nil || len(es) == 0 {
		return nil, err
	}
	return es[0], nil
}

// Enqueue 把 PR 加入队列（PR 已经在队列中时什么也不做），并通知执行者。head 是入队时 PR 的 head（可以为空，
// 第一次处理时记录），baseRef 是 PR 的目标分支，actor 是操作者。返回是否新加入。入队的条件（PR 打开、目标是允许合并
// 的分支、不是 draft）由执行者检查，不满足时出队并评论原因。
func (s *Service) Enqueue(ctx context.Context, repoID int64, pr int, head, baseRef, actor string) (bool, error) {
	var added bool
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO merge_queue (repo_id, pr_number, head_sha, base_ref, enqueued_by) VALUES ($1,$2,$3,$4,$5)
			ON CONFLICT (repo_id, pr_number) WHERE state='queued' DO NOTHING`, repoID, pr, head, baseRef, actor)
		if err != nil {
			return err
		}
		added = tag.RowsAffected() > 0
		if !added {
			return nil
		}
		if err := store.Audit(ctx, tx, actor, "mergequeue.enqueue", map[string]any{"repo_id": repoID, "pr": pr, "head": head, "base_ref": baseRef}); err != nil {
			return err
		}
		return mqevents.EnqueueMergeQueue(ctx, s.outbox, tx, repoID)
	})
	if added && err == nil {
		s.wake()
	}
	return added, err
}

// wake 唤醒 outbox worker 投递刚写入的通知。
func (s *Service) wake() {
	if s.hub != nil {
		s.hub.KickOutbox()
	}
}

// Notify 在 PR pr（0 表示任意 PR）在队列中时通知执行者检查仓库的队列。
func (s *Service) Notify(ctx context.Context, repoID int64, pr int) error {
	if err := mqevents.KickMergeQueue(ctx, s.outbox, s.db, repoID, pr); err != nil {
		return err
	}
	s.wake()
	return nil
}

// ErrNoForge 表示没有配置代码托管平台（GitHub App），不能操作 PR。
var ErrNoForge = errors.New("没有配置 GitHub App，不能操作 PR")

// Add 在 Dashboard 或 CLI 中把 PR 加入队列：给 PR 加上 label（与在平台上加 label 等价）并入队。
func (s *Service) Add(ctx context.Context, repo *store.Repo, pr int, actor string) (bool, error) {
	if s.forge == nil {
		return false, ErrNoForge
	}
	f := s.forge(repo)
	p, err := f.GetPull(ctx, pr)
	if err != nil {
		return false, fmt.Errorf("读取 PR #%d：%w", pr, err)
	}
	if p.State != forge.PullOpen {
		return false, fmt.Errorf("PR #%d 不是打开的", pr)
	}
	if !p.HasLabel(Label) {
		if err := f.AddLabel(ctx, pr, Label); err != nil {
			return false, fmt.Errorf("给 PR #%d 加 %s：%w", pr, Label, err)
		}
	}
	return s.Enqueue(ctx, repo.ID, pr, p.HeadSHA, p.BaseRef, actor)
}

// Remove 在 Dashboard 或 CLI 中把 PR 移出队列：去掉 PR 的 label（与在平台上去掉 label 等价），由执行者出队。
func (s *Service) Remove(ctx context.Context, repo *store.Repo, pr int, actor string) error {
	if s.forge == nil {
		return ErrNoForge
	}
	if err := s.forge(repo).RemoveLabel(ctx, pr, Label); err != nil {
		return fmt.Errorf("去掉 PR #%d 的 %s：%w", pr, Label, err)
	}
	err := s.db.Tx(ctx, func(tx pgx.Tx) error {
		if err := store.Audit(ctx, tx, actor, "mergequeue.remove", map[string]any{"repo_id": repo.ID, "pr": pr}); err != nil {
			return err
		}
		return mqevents.EnqueueMergeQueue(ctx, s.outbox, tx, repo.ID)
	})
	if err == nil {
		s.wake()
	}
	return err
}

// HandleOutbox 投递 outbox 的 mergequeue.repo 记录（注册到 outbox.Worker）。
func (s *Service) HandleOutbox(ctx context.Context, payload []byte) error {
	var p mqevents.RepoPayload
	if err := unmarshal(payload, &p); err != nil {
		return err
	}
	return s.Process(ctx, p.RepoID)
}

// Run 是兜底检查：每 sweepInterval 通知一次队列非空（或有待关闭关联 issue）的仓库，直到 ctx 结束。队列为空的仓库不检查，不请求平台；
// 停用的仓库在处理时出队（removeInactive），之后不再被检查。
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(sweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := s.sweep(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("合并队列兜底检查", "err", err)
		}
	}
}

func (s *Service) sweep(ctx context.Context) error {
	// 已合并、还没关闭关联 issue 的仓库也要检查（关闭失败后重试）
	ids, err := store.QueryIDs(ctx, s.db, `SELECT DISTINCT repo_id FROM merge_queue WHERE state='queued' OR issues_state='pending'
		UNION SELECT repo_id FROM merge_auto_candidates`)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := mqevents.WakeMergeQueue(ctx, s.outbox, s.db, id); err != nil {
			return err
		}
	}
	return nil
}

// Purge 按 C10 清理过期的 pr_plans 记录（至少保留 30 天，并跳过仍在排队中的 PR）。
func (s *Service) Purge(ctx context.Context, cutoff time.Time) (map[string]int64, error) {
	prCutoff := s.now().Add(-prPlanRetention)
	if cutoff.Before(prCutoff) {
		prCutoff = cutoff
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM pr_plans p
		WHERE p.planned_at < $1
		  AND NOT EXISTS (
			  SELECT 1 FROM merge_queue q
			  WHERE q.repo_id = p.repo_id AND q.pr_number = p.pr_number AND q.state = 'queued'
		  )`, prCutoff)
	if err != nil {
		return nil, fmt.Errorf("清理过期 pr_plans：%w", err)
	}
	if n := tag.RowsAffected(); n > 0 {
		return map[string]int64{"pr_plans": n}, nil
	}
	return nil, nil
}
