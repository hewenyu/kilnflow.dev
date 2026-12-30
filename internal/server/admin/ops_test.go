package admin

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

func TestListAuditLogEmptyAndValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	empty, err := e.svc.ListAuditLog(e.ctx, "", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Entries) != 0 || len(empty.Actors) != 0 || empty.HasMore || empty.NextBeforeID != 0 {
		t.Fatalf("空审计日志 = %+v", empty)
	}

	if _, err := e.svc.ListAuditLog(e.ctx, "", -1, 10); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("负 before_id 应返回 InvalidArgument，实际 %v", err)
	}

	// 只有排在字典序靠前的 runner:* 与排在其后的 zoe 时，基线步与递归步都必须跳过 runner:*。
	e.exec(`INSERT INTO audit_log (actor, action, detail) VALUES ('runner:ephemeral-001', 'runner.enroll', '{}'), ('zoe', 'login', '{}')`)
	onlyZoe, err := e.svc.ListAuditLog(e.ctx, "", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(onlyZoe.Actors, []string{"zoe"}) {
		t.Fatalf("操作者候选 = %v，期望仅包含 [zoe]", onlyZoe.Actors)
	}
}

func TestIncludeAuditActorCollationSafe(t *testing.T) {
	t.Parallel()
	// 模拟 en_US.UTF-8 等非 C 排序规则下 PostgreSQL 返回的候选顺序（'a' < 'B'）：
	// 已有大写操作者不能因字节序二分查找失配而重复插入。
	localeOrdered := []string{"alice", "amber", "andrew", "Bob", "zoe"}
	if got := includeAuditActor(slices.Clone(localeOrdered), "Bob"); !slices.Equal(got, localeOrdered) {
		t.Fatalf("非 C 排序规则下已有操作者不应重复插入：got=%v want=%v", got, localeOrdered)
	}
	if got := includeAuditActor(slices.Clone(localeOrdered), "runner:ephemeral-1"); !slices.Equal(got, append(slices.Clone(localeOrdered), "runner:ephemeral-1")) {
		t.Fatalf("非 C 排序规则下缺失操作者应追加：got=%v", got)
	}

	cOrdered := []string{"Bob", "alice", "kiln", "zoe"}
	if got := includeAuditActor(slices.Clone(cOrdered), "runner:ephemeral-1"); !slices.Equal(got, []string{"Bob", "alice", "kiln", "runner:ephemeral-1", "zoe"}) {
		t.Fatalf("C 排序规则下缺失操作者应有序插入：got=%v", got)
	}
	if got := includeAuditActor(slices.Clone(cOrdered), ""); !slices.Equal(got, cOrdered) {
		t.Fatalf("空操作者不应修改候选列表：got=%v", got)
	}
}

func TestListAuditLogFilteringAndBoundedActors(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	// 写入大量临时 runner:* 审计与普通操作者（含大小写差异和排在 runner: 之后的 zoe）。
	e.exec(`INSERT INTO audit_log (actor, action, detail)
		SELECT 'runner:ephemeral-' || lpad(g::text, 3, '0'), 'runner.enroll', '{}'
		FROM generate_series(1, 250) AS g`)
	e.exec(`INSERT INTO audit_log (actor, action, detail) VALUES
		('Runner:Mac-1', 'runner.git_token', '{}'),
		('alice', 'run.cancel', '{"run_id":1}'),
		('Bob', 'runner.drain', '{"name":"m1"}'),
		('Bob', 'runner.resume', '{"name":"m1"}'),
		('zoe', 'login', '{}'),
		('kiln', 'retention.collect', '{}')`)

	t.Run("不按操作者筛选并排除 runner 噪声", func(t *testing.T) {
		p1, err := e.svc.ListAuditLog(e.ctx, "", 0, 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(p1.Entries) != 3 || !p1.HasMore || p1.NextBeforeID == 0 {
			t.Fatalf("首页分页异常：%+v", p1)
		}
		if wantActors := []string{"Bob", "alice", "kiln", "zoe"}; !slices.Equal(p1.Actors, wantActors) {
			t.Fatalf("操作者候选 = %v，期望 %v（应排除 runner:*）", p1.Actors, wantActors)
		}
		p2, err := e.svc.ListAuditLog(e.ctx, "", p1.NextBeforeID, 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(p2.Entries) != 3 || p2.Entries[0].ID >= p1.NextBeforeID {
			t.Fatalf("翻页结果异常：%+v", p2)
		}
	})

	t.Run("按操作者大小写不敏感筛选与翻页", func(t *testing.T) {
		bob1, err := e.svc.ListAuditLog(e.ctx, "  bob ", 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(bob1.Entries) != 1 || bob1.Entries[0].Actor != "Bob" || bob1.Entries[0].Action != "runner.resume" || !bob1.HasMore {
			t.Fatalf("按 bob 筛选首页 = %+v", bob1)
		}
		bob2, err := e.svc.ListAuditLog(e.ctx, "bob", bob1.NextBeforeID, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(bob2.Entries) != 1 || bob2.Entries[0].Action != "runner.drain" || bob2.HasMore {
			t.Fatalf("按 bob 筛选次页 = %+v", bob2)
		}
	})

	t.Run("显式筛选 runner 与不存在的操作者", func(t *testing.T) {
		rp, err := e.svc.ListAuditLog(e.ctx, "runner:ephemeral-001", 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(rp.Entries) != 1 || rp.Entries[0].Actor != "runner:ephemeral-001" {
			t.Fatalf("按 runner:* 筛选日志 = %+v", rp.Entries)
		}
		if !slices.Contains(rp.Actors, "runner:ephemeral-001") || !slices.IsSorted(rp.Actors) {
			t.Fatalf("按 runner:* 筛选后候选列表应有序且包含当前操作者：%v", rp.Actors)
		}

		none, err := e.svc.ListAuditLog(e.ctx, "nobody", 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(none.Entries) != 0 || slices.Contains(none.Actors, "nobody") {
			t.Fatalf("不存在的操作者筛选结果 = %+v", none)
		}
	})
}

func TestListAuditLogCapsDistinctActors(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	e.exec(`INSERT INTO audit_log (actor, action, detail)
		SELECT 'user-' || lpad(g::text, 3, '0'), 'run.cancel', '{}'
		FROM generate_series(1, $1::int) AS g`, maxAuditLogActors+25)

	page, err := e.svc.ListAuditLog(e.ctx, "", 0, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Actors) != maxAuditLogActors {
		t.Fatalf("操作者候选数 = %d，期望上限 %d", len(page.Actors), maxAuditLogActors)
	}
	if !slices.IsSorted(page.Actors) || page.Actors[0] != "user-001" || page.Actors[len(page.Actors)-1] != fmt.Sprintf("user-%03d", maxAuditLogActors) {
		t.Fatalf("操作者候选顺序或边界不符：first=%q last=%q", page.Actors[0], page.Actors[len(page.Actors)-1])
	}
}

func TestLastLoginsUsesLoginActionOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.svc.cfg.Admins = map[string]bool{"Alice": true}
	e.svc.cfg.Users = map[string]bool{"bob": true}

	t1 := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Microsecond)
	t2 := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	t3 := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Microsecond)

	e.exec(`INSERT INTO audit_log (actor, action, detail, created_at) VALUES
		('alice', 'login', '{}', $1),
		('Alice', 'login', '{}', $2),
		('alice', 'run.cancel', '{}', $3),
		('bob', 'runner.drain', '{}', $3)`, t1, t2, t3)

	res, err := e.svc.ListMembers(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]time.Time{}
	for _, m := range res.Members {
		got[m.Login] = m.LastLogin
	}
	if !got["Alice"].UTC().Equal(t2) {
		t.Errorf("Alice 最近登录 = %v，期望 %v（不应受非 login 事件影响）", got["Alice"], t2)
	}
	if !got["bob"].IsZero() {
		t.Errorf("bob 从未登录，最近登录应为零值，实际 %v", got["bob"])
	}
}

func TestGetOpsInfoCountsPendingAndDeadIgnoringDone(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.exec(`INSERT INTO outbox (kind, state)
		SELECT 'checkrun.job', 'done' FROM generate_series(1, 50)`)
	e.addOutbox("p1", "pending", 0)
	e.addOutbox("p2", "pending", 1)
	e.addOutbox("d1", "dead", 20)
	e.addOutbox("d2", "dead", 20)
	e.addOutbox("d3", "dead", 20)

	cl := e.rpcClient(testAdminToken)
	resp, err := cl.GetOpsInfo(e.ctx, connect.NewRequest(&apiv1.GetOpsInfoRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.OutboxPending != 2 || resp.Msg.OutboxDead != 3 {
		t.Fatalf("GetOpsInfo outbox 统计 = pending:%d dead:%d，期望 2/3", resp.Msg.OutboxPending, resp.Msg.OutboxDead)
	}
}
