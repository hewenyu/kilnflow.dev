package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/buildinfo"
	"github.com/hewenyu/kilnflow.dev/internal/secretbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

const (
	overviewActiveLimit  = 10
	overviewFailureLimit = 5
	overviewWindow       = 24 * time.Hour

	defaultAuditLogLimit = 50
	maxAuditLogLimit     = 200
	maxAuditLogActors    = 200

	// MemberRoleAdmin、MemberRoleUser 是成员的角色标识。
	MemberRoleAdmin = "admin"
	MemberRoleUser  = "user"

	// MemberSourceBound 等表示成员权限来源。
	MemberSourceBound      = "bound"
	MemberSourceKilnAdmins = "KILN_ADMINS"
	MemberSourceKilnUsers  = "KILN_USERS"
)

// MemberInfo 是一个有权限访问 Dashboard 的成员。
type MemberInfo struct {
	Login     string
	Role      string
	Bound     bool
	Source    string
	LastLogin time.Time
}

// MembersResult 是成员列表查询结果。
type MembersResult struct {
	Members []MemberInfo
	Admins  int
	Users   int
	Bound   bool
}

// AuditEntryRecord 是一条审计日志记录。
type AuditEntryRecord struct {
	ID        int64
	Actor     string
	Action    string
	Detail    map[string]any
	CreatedAt time.Time
}

// AuditLogPage 是审计日志分页查询结果。
type AuditLogPage struct {
	Entries      []AuditEntryRecord
	Actors       []string
	NextBeforeID int64
	HasMore      bool
}

func scanAPIAuditEntry(row pgx.CollectableRow) (*apiv1.AuditEntry, error) {
	var e apiv1.AuditEntry
	var detail []byte
	var createdAt time.Time
	if err := row.Scan(&e.Id, &e.Actor, &e.Action, &detail, &createdAt); err != nil {
		return nil, err
	}
	e.DetailJson = string(detail)
	e.CreatedAt = createdAt.Unix()
	return &e, nil
}

// ListMembers 返回管理员绑定账号、KILN_ADMINS 与 KILN_USERS 的去重成员列表及最近登录时间。
func (s *Service) ListMembers(ctx context.Context) (*MembersResult, error) {
	bind, err := s.AdminBinding(ctx)
	if err != nil {
		return nil, err
	}
	last, err := s.lastLogins(ctx)
	if err != nil {
		return nil, err
	}
	res := &MembersResult{Bound: bind != nil}
	seen := map[string]bool{}
	add := func(login, role, source string, bound bool) {
		key := strings.ToLower(login)
		if seen[key] {
			return
		}
		seen[key] = true
		res.Members = append(res.Members, MemberInfo{
			Login: login, Role: role, Bound: bound, Source: source, LastLogin: last[key],
		})
		if role == MemberRoleAdmin {
			res.Admins++
		} else {
			res.Users++
		}
	}
	if bind != nil {
		add(bind.GitHubLogin, MemberRoleAdmin, MemberSourceBound, true)
	}
	for _, l := range sortedTrueKeys(s.cfg.Admins) {
		add(l, MemberRoleAdmin, MemberSourceKilnAdmins, false)
	}
	for _, l := range sortedTrueKeys(s.cfg.Users) {
		add(l, MemberRoleUser, MemberSourceKilnUsers, false)
	}
	return res, nil
}

func sortedTrueKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k, ok := range m {
		if ok && k != "" {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Service) lastLogins(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.db.Query(ctx, `SELECT lower(actor), max(created_at) FROM audit_log WHERE action='login' GROUP BY lower(actor)`)
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	var login string
	var at time.Time
	_, err = pgx.ForEachRow(rows, []any{&login, &at}, func() error {
		out[login] = at
		return nil
	})
	return out, err
}

// ListAuditLog 按操作者筛选、按 beforeID 游标倒序翻页返回审计日志与去重操作者候选项。
func (s *Service) ListAuditLog(ctx context.Context, actor string, beforeID int64, limit int) (*AuditLogPage, error) {
	if beforeID < 0 {
		return nil, invalid(errors.New("before_id 不能为负数"))
	}
	if limit <= 0 {
		limit = defaultAuditLogLimit
	}
	limit = min(limit, maxAuditLogLimit)
	actor = strings.TrimSpace(actor)
	entries, err := s.queryAuditEntries(ctx, actor, beforeID, limit+1)
	if err != nil {
		return nil, err
	}
	page := &AuditLogPage{}
	if len(entries) > limit {
		page.HasMore = true
		entries = entries[:limit]
		page.NextBeforeID = entries[len(entries)-1].ID
	}
	page.Entries = entries
	page.Actors, err = s.listAuditActors(ctx)
	if err != nil {
		return nil, err
	}
	if actor != "" && len(entries) > 0 {
		page.Actors = includeAuditActor(page.Actors, entries[0].Actor)
	}
	return page, nil
}

func includeAuditActor(actors []string, actor string) []string {
	if actor == "" || slices.Contains(actors, actor) {
		return actors
	}
	if slices.IsSorted(actors) {
		idx, _ := slices.BinarySearch(actors, actor)
		return slices.Insert(actors, idx, actor)
	}
	return append(actors, actor)
}

func (s *Service) queryAuditEntries(ctx context.Context, actor string, beforeID int64, limit int) ([]AuditEntryRecord, error) {
	var (
		rows pgx.Rows
		err  error
	)
	switch {
	case actor == "" && beforeID == 0:
		rows, err = s.db.Query(ctx, `SELECT id, actor, action, detail, created_at FROM audit_log
			ORDER BY id DESC LIMIT $1`, limit)
	case actor == "":
		rows, err = s.db.Query(ctx, `SELECT id, actor, action, detail, created_at FROM audit_log
			WHERE id < $1 ORDER BY id DESC LIMIT $2`, beforeID, limit)
	case beforeID == 0:
		rows, err = s.db.Query(ctx, `SELECT id, actor, action, detail, created_at FROM audit_log
			WHERE lower(actor) = lower($1) ORDER BY id DESC LIMIT $2`, actor, limit)
	default:
		rows, err = s.db.Query(ctx, `SELECT id, actor, action, detail, created_at FROM audit_log
			WHERE lower(actor) = lower($1) AND id < $2 ORDER BY id DESC LIMIT $3`, actor, beforeID, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("读取审计日志：%w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (AuditEntryRecord, error) {
		var e AuditEntryRecord
		err := row.Scan(&e.ID, &e.Actor, &e.Action, &e.Detail, &e.CreatedAt)
		return e, err
	})
}

func (s *Service) listAuditActors(ctx context.Context) ([]string, error) {
	rows, err := s.db.Query(ctx, `WITH RECURSIVE a AS (
			(SELECT actor FROM audit_log
			 WHERE NOT starts_with(lower(actor), 'runner:')
			 ORDER BY actor LIMIT 1)
			UNION ALL
			SELECT next_a.actor FROM a
			CROSS JOIN LATERAL (
				SELECT al.actor FROM audit_log al
				WHERE NOT starts_with(lower(al.actor), 'runner:') AND al.actor > a.actor
				ORDER BY al.actor LIMIT 1
			) next_a
		)
		SELECT actor FROM a LIMIT $1`, maxAuditLogActors)
	if err != nil {
		return nil, fmt.Errorf("读取审计日志操作者：%w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (a *rpcAPI) ListMembers(ctx context.Context, _ *connect.Request[apiv1.ListMembersRequest]) (*connect.Response[apiv1.ListMembersResponse], error) {
	res, err := a.s.ListMembers(ctx)
	if err != nil {
		return nil, err
	}
	resp := &apiv1.ListMembersResponse{
		Admins: clampInt32(res.Admins),
		Users:  clampInt32(res.Users),
		Bound:  res.Bound,
	}
	for _, m := range res.Members {
		item := &apiv1.Member{
			Login:  m.Login,
			Role:   m.Role,
			Bound:  m.Bound,
			Source: m.Source,
		}
		if !m.LastLogin.IsZero() {
			item.LastLoginAt = m.LastLogin.Unix()
		}
		resp.Members = append(resp.Members, item)
	}
	return connect.NewResponse(resp), nil
}

func (a *rpcAPI) ListAuditLog(ctx context.Context, req *connect.Request[apiv1.ListAuditLogRequest]) (*connect.Response[apiv1.ListAuditLogResponse], error) {
	page, err := a.s.ListAuditLog(ctx, req.Msg.Actor, req.Msg.BeforeId, int(req.Msg.Limit))
	if err != nil {
		return nil, err
	}
	resp := &apiv1.ListAuditLogResponse{
		Actors:       page.Actors,
		NextBeforeId: page.NextBeforeID,
		HasMore:      page.HasMore,
	}
	for _, e := range page.Entries {
		detailBytes, err := json.Marshal(e.Detail)
		if err != nil {
			return nil, err
		}
		resp.Entries = append(resp.Entries, &apiv1.AuditEntry{
			Id:         e.ID,
			Actor:      e.Actor,
			Action:     e.Action,
			DetailJson: string(detailBytes),
			CreatedAt:  e.CreatedAt.Unix(),
		})
	}
	return connect.NewResponse(resp), nil
}

func (a *rpcAPI) GetOverview(ctx context.Context, _ *connect.Request[apiv1.GetOverviewRequest]) (*connect.Response[apiv1.GetOverviewResponse], error) {
	s := a.s
	resp := &apiv1.GetOverviewResponse{
		Stats_24H:    &apiv1.OverviewStats{},
		RunnerCounts: &apiv1.OverviewRunnerCounts{},
	}
	loadRuns := func(state store.RunState, limit int) ([]*apiv1.Run, error) {
		runs, names, err := cistore.QueryRuns(ctx, s.db, &cistore.RunFilter{State: state, Limit: limit})
		if err != nil {
			return nil, err
		}
		out := make([]*apiv1.Run, 0, len(runs))
		for i, r := range runs {
			out = append(out, toAPIRun(r, names[i]))
		}
		return out, nil
	}
	var err error
	if resp.Running, err = loadRuns(store.RunActive, overviewActiveLimit); err != nil {
		return nil, err
	}
	if resp.Queued, err = loadRuns(store.RunQueued, overviewActiveLimit); err != nil {
		return nil, err
	}
	if resp.Failures, err = loadRuns(store.RunFailed, overviewFailureLimit); err != nil {
		return nil, err
	}
	counts, err := cistore.RunCounts(ctx, s.db, time.Now().Add(-overviewWindow))
	if err != nil {
		return nil, err
	}
	for state, n := range counts {
		n32 := clampInt32(n)
		resp.Stats_24H.Total += n32
		switch state {
		case store.RunSucceeded:
			resp.Stats_24H.Succeeded += n32
		case store.RunFailed:
			resp.Stats_24H.Failed += n32
		case store.RunCancelled:
			resp.Stats_24H.Cancelled += n32
		case store.RunQueued, store.RunActive:
			resp.Stats_24H.Active += n32
		}
	}
	runners, err := cistore.ListCIRunners(ctx, s.db, store.RunnerFilter{})
	if err != nil {
		return nil, err
	}
	if len(runners) > 0 {
		ids := make([]int64, len(runners))
		for i, r := range runners {
			ids[i] = r.ID
		}
		jobs, err := cistore.RunningJobs(ctx, s.db, ids)
		if err != nil {
			return nil, err
		}
		now := time.Now()
		rc := resp.RunnerCounts
		rc.RunningJobs = clampInt32(len(jobs))
		for _, r := range runners {
			rc.Total++
			switch {
			case r.Revoked():
				rc.Revoked++
			case !RunnerOnline(&r.Runner, now):
				rc.Offline++
			default:
				rc.Online++
				if r.Drain {
					rc.Paused++
				} else {
					rc.Accepting++
				}
			}
		}
	}
	var dead int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE state='dead'`).Scan(&dead); err != nil {
		return nil, err
	}
	resp.OutboxDead = clampInt32(dead)

	bind, err := s.AdminBinding(ctx)
	if err != nil {
		return nil, err
	}
	var activeRepos int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM repos WHERE active`).Scan(&activeRepos); err != nil {
		return nil, err
	}
	items := []*apiv1.OverviewSetupItem{
		{Key: "repos", Done: activeRepos > 0},
		{Key: "runner", Done: resp.RunnerCounts.Total > resp.RunnerCounts.Revoked},
		{Key: "bind", Done: bind != nil},
		{Key: "token", Done: bind != nil && !bind.TokenLogin},
	}
	var done int32
	for _, it := range items {
		if it.Done {
			done++
		}
	}
	resp.SetupDone = done
	if int(done) < len(items) {
		resp.Setup = items
	}
	return connect.NewResponse(resp), nil
}

func (a *rpcAPI) GetOpsInfo(ctx context.Context, _ *connect.Request[apiv1.GetOpsInfoRequest]) (*connect.Response[apiv1.GetOpsInfoResponse], error) {
	s := a.s
	var pending, dead int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FILTER (WHERE state='pending'), count(*) FILTER (WHERE state='dead')
		FROM outbox WHERE state IN ('pending', 'dead')`).Scan(&pending, &dead); err != nil {
		return nil, err
	}
	st, err := store.LoadSyncStatus(ctx, s.db)
	if err != nil {
		return nil, err
	}
	slug := ""
	if s.appSlug != nil {
		slug = s.appSlug()
	}
	return connect.NewResponse(&apiv1.GetOpsInfoResponse{
		Version:             buildinfo.Version(),
		PublicUrl:           s.cfg.PublicURL,
		AppSlug:             slug,
		OauthEnabled:        s.cfg.OAuthEnabled,
		MasterKeyConfigured: len(s.cfg.MasterKey) == secretbox.KeySize,
		OutboxPending:       clampInt32(pending),
		OutboxDead:          clampInt32(dead),
		LastSync:            toAPISyncStatus(st),
	}), nil
}
