package admin

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/server/autotag"
	"github.com/hewenyu/kilnflow.dev/internal/server/mergequeue"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

// 合并队列（PLAN #28）：Dashboard 和 CLI 共用。入队和移除等同于在平台上给 PR 加上、去掉 label kiln:merge。

// recentMergeQueue 是列出合并队列时附带的最近结束的项数。
const recentMergeQueue = 20

// MergeQueue 是一个仓库的队列概览。CLI 只展示队列，Dashboard 还展示自动打 tag 的记录。
type MergeQueue struct {
	RepoID   int64
	Repo     string
	Queued   []*mergequeue.Entry
	Recent   []*mergequeue.Entry
	AutoTags []*autotag.Record
}

// ListMergeQueue 返回指定仓库的队列，即使尚无排队记录。tagLimit 为零时不读取自动打 tag 的记录。
func (s *Service) ListMergeQueue(ctx context.Context, repo string, tagLimit int) (*MergeQueue, error) {
	r, err := store.FindRepo(ctx, s.db, repo)
	if err != nil {
		return nil, err
	}
	q := &MergeQueue{RepoID: r.ID, Repo: r.FullName()}
	if err := s.fillMergeQueues(ctx, []*MergeQueue{q}, tagLimit); err != nil {
		return nil, err
	}
	return q, nil
}

// ListMergeQueues 按仓库全名列出有合并队列记录或可见自动打 tag 记录的仓库。
// 只有非发版分支跳过记录的仓库不显示（PLAN #29.4）。
func (s *Service) ListMergeQueues(ctx context.Context, tagLimit int) ([]*MergeQueue, error) {
	rows, err := s.db.Query(ctx, `SELECT r.id, r.owner || '/' || r.name FROM repos r WHERE r.active
		AND (EXISTS (SELECT 1 FROM merge_queue q WHERE q.repo_id=r.id)
			OR EXISTS (SELECT 1 FROM auto_tags t WHERE t.repo_id=r.id AND NOT (t.state='skipped' AND t.skip_code=$1)))
		ORDER BY lower(r.owner), lower(r.name)`, autotag.SkipCodeBranchNotRelease)
	if err != nil {
		return nil, err
	}
	queues, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*MergeQueue, error) {
		var q MergeQueue
		err := row.Scan(&q.RepoID, &q.Repo)
		return &q, err
	})
	if err != nil || len(queues) == 0 {
		return queues, err
	}
	if err := s.fillMergeQueues(ctx, queues, tagLimit); err != nil {
		return nil, err
	}
	return queues, nil
}

// fillMergeQueues 分别批量读取排队项、最近结束项和可见标签，刷新时查询次数与仓库数无关。
func (s *Service) fillMergeQueues(ctx context.Context, queues []*MergeQueue, tagLimit int) error {
	ids := make([]int64, len(queues))
	byID := make(map[int64]*MergeQueue, len(queues))
	for i, q := range queues {
		ids[i], byID[q.RepoID] = q.RepoID, q
	}
	queued, err := mergequeue.Queued(ctx, s.db, ids...)
	if err != nil {
		return err
	}
	for _, e := range queued {
		q := byID[e.RepoID]
		q.Queued = append(q.Queued, e)
	}
	recent, err := mergequeue.Recent(ctx, s.db, ids, recentMergeQueue)
	if err != nil {
		return err
	}
	for _, e := range recent {
		q := byID[e.RepoID]
		q.Recent = append(q.Recent, e)
	}
	if tagLimit <= 0 {
		return nil
	}
	tags, err := autotag.ListVisible(ctx, s.db, ids, tagLimit)
	if err != nil {
		return err
	}
	for _, tag := range tags {
		q := byID[tag.RepoID]
		q.AutoTags = append(q.AutoTags, tag)
	}
	return nil
}

// PullMergeQueue 返回 PR 在合并队列中最近的一项（正在排队的优先），以及它在队列中的位置（从 1 开始，不在排队时为 0）。
// 多目标分支时按同一个目标分支算排位（PLAN #28.5）：不同分支各自排队、互不阻塞。旧行的 base_ref 为空（升级前入队），
// 与任何分支一起计数。没有记录时返回 nil。
func (s *Service) PullMergeQueue(ctx context.Context, repoID int64, pr int) (*mergequeue.Entry, int, error) {
	e, err := mergequeue.Latest(ctx, s.db, repoID, pr)
	if err != nil || e == nil || e.State != mergequeue.StateQueued {
		return e, 0, err
	}
	var pos int
	if e.BaseRef == "" {
		err = s.db.QueryRow(ctx, `SELECT count(*) FROM merge_queue WHERE repo_id=$1 AND state='queued' AND id<=$2`, repoID, e.ID).Scan(&pos)
	} else {
		err = s.db.QueryRow(ctx, `SELECT count(*) FROM merge_queue WHERE repo_id=$1 AND state='queued' AND (base_ref=$3 OR base_ref='')
			AND id<=$2`, repoID, e.ID, e.BaseRef).Scan(&pos)
	}
	return e, pos, err
}

// AddToMergeQueue 把仓库 repo 的 PR 加入合并队列，返回是否新加入（false 表示已经在队列中）。
func (s *Service) AddToMergeQueue(ctx context.Context, repo string, pr int, actor string) (bool, error) {
	r, err := s.mergeQueueRepo(ctx, repo, pr)
	if err != nil {
		return false, err
	}
	return s.mergeQueue.Add(ctx, r, pr, actor)
}

// RemoveFromMergeQueue 把仓库 repo 的 PR 移出合并队列。
func (s *Service) RemoveFromMergeQueue(ctx context.Context, repo string, pr int, actor string) error {
	r, err := s.mergeQueueRepo(ctx, repo, pr)
	if err != nil {
		return err
	}
	return s.mergeQueue.Remove(ctx, r, pr, actor)
}

func (s *Service) ResolveMergeQueueIssues(ctx context.Context, repo string, pr int, dismiss bool, actor string) error {
	r, err := s.mergeQueueRepo(ctx, repo, pr)
	if err != nil {
		return err
	}
	return s.mergeQueue.ResolveIssues(ctx, r, pr, dismiss, actor)
}

func (s *Service) mergeQueueRepo(ctx context.Context, repo string, pr int) (*store.Repo, error) {
	if s.mergeQueue == nil {
		return nil, mergequeue.ErrNoForge
	}
	if pr <= 0 {
		return nil, invalid(fmt.Errorf("PR 号 %d 无效", pr))
	}
	return store.FindRepo(ctx, s.db, repo)
}

func mergeQueueEntryMsg(e *mergequeue.Entry) *apiv1.MergeQueueEntry {
	m := &apiv1.MergeQueueEntry{
		Id: e.ID, Pr: int32(e.PR), State: e.State, HeadSha: e.HeadSHA, EnqueuedBy: e.EnqueuedBy, //nolint:gosec // PR 号不会超过 int32
		Status: e.Status, Reason: e.Reason, MergeSha: e.MergeSHA, EnqueuedAt: e.EnqueuedAt.Unix(), Removal: e.Removal, BaseRef: e.BaseRef,
		IssuesState: e.IssuesState,
	}
	if e.FinishedAt != nil {
		m.FinishedAt = e.FinishedAt.Unix()
	}
	return m
}

// mergeQueueErr 把合并队列操作的错误转换成 RPC 错误：仓库不存在为 NotFound，平台拒绝等为 FailedPrecondition，
// 内部错误原样返回（见 rpcError）。
func mergeQueueErr(err error) error {
	if errors.Is(err, store.ErrRepoNotFound) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	return rpcError(connect.CodeFailedPrecondition, err)
}

func (a *rpcAPI) ListMergeQueue(ctx context.Context, req *connect.Request[apiv1.ListMergeQueueRequest]) (*connect.Response[apiv1.ListMergeQueueResponse], error) {
	if req.Msg.Repo == "" {
		qs, err := a.s.ListMergeQueues(ctx, 0)
		if err != nil {
			return nil, mergeQueueErr(err)
		}
		resp := &apiv1.ListMergeQueueResponse{}
		for _, q := range qs {
			item := &apiv1.RepoMergeQueue{Repo: q.Repo}
			for _, e := range q.Queued {
				item.Queued = append(item.Queued, mergeQueueEntryMsg(e))
			}
			for _, e := range q.Recent {
				item.Recent = append(item.Recent, mergeQueueEntryMsg(e))
			}
			resp.Queues = append(resp.Queues, item)
		}
		return connect.NewResponse(resp), nil
	}
	q, err := a.s.ListMergeQueue(ctx, req.Msg.Repo, 0)
	if err != nil {
		return nil, mergeQueueErr(err)
	}
	resp := &apiv1.ListMergeQueueResponse{}
	for _, e := range q.Queued {
		resp.Queued = append(resp.Queued, mergeQueueEntryMsg(e))
	}
	for _, e := range q.Recent {
		resp.Recent = append(resp.Recent, mergeQueueEntryMsg(e))
	}
	return connect.NewResponse(resp), nil
}

func (a *rpcAPI) AddToMergeQueue(ctx context.Context, req *connect.Request[apiv1.AddToMergeQueueRequest]) (*connect.Response[apiv1.AddToMergeQueueResponse], error) {
	added, err := a.s.AddToMergeQueue(ctx, req.Msg.Repo, int(req.Msg.Pr), rpcActor(ctx))
	if err != nil {
		return nil, mergeQueueErr(err)
	}
	return connect.NewResponse(&apiv1.AddToMergeQueueResponse{Added: added}), nil
}

func (a *rpcAPI) RemoveFromMergeQueue(ctx context.Context, req *connect.Request[apiv1.RemoveFromMergeQueueRequest]) (*connect.Response[apiv1.RemoveFromMergeQueueResponse], error) {
	if err := a.s.RemoveFromMergeQueue(ctx, req.Msg.Repo, int(req.Msg.Pr), rpcActor(ctx)); err != nil {
		return nil, mergeQueueErr(err)
	}
	return connect.NewResponse(&apiv1.RemoveFromMergeQueueResponse{}), nil
}

func (a *rpcAPI) ResolveMergeQueueIssues(ctx context.Context, req *connect.Request[apiv1.ResolveMergeQueueIssuesRequest]) (*connect.Response[apiv1.ResolveMergeQueueIssuesResponse], error) {
	var dismiss bool
	switch req.Msg.Action {
	case "", "retry":
	case "dismiss":
		dismiss = true
	default:
		return nil, invalid(errors.New("未知的 action（支持 retry 或 dismiss）"))
	}
	if err := a.s.ResolveMergeQueueIssues(ctx, req.Msg.Repo, int(req.Msg.Pr), dismiss, rpcActor(ctx)); err != nil {
		return nil, mergeQueueErr(err)
	}
	return connect.NewResponse(&apiv1.ResolveMergeQueueIssuesResponse{}), nil
}
