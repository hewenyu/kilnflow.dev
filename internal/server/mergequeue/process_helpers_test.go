package mergequeue

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	"github.com/hewenyu/kilnflow.dev/internal/forge"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/gittest"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/mqevents"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/shorten"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

func TestMain(m *testing.M) { pgtest.MainWith(m, gittest.Cleanup) }

var testKey = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

const (
	testAccount = "alice"
	repoID      = 42
)

// harness 是合并队列的测试环境：模拟的 GitHub（本地 git 仓库）、独立的数据库和 Service。
type harness struct {
	t    *testing.T
	ctx  context.Context
	db   *store.DB
	fake *fakegithub.Server
	repo *fakegithub.Repo
	dir  string
	svc  *Service
	now  time.Time
	// failComments 是接下来在 PR 上评论时被限流（请求没有发出，可以重试）的次数。
	failComments atomic.Int32
	// failMerges 是接下来合并时被限流（请求没有发出，平台明确没有执行）的次数。
	failMerges atomic.Int32
	// loseUpdateResponses 是接下来更新 PR 分支时平台完成了更新、但响应丢失（返回暂时错误）的次数。
	loseUpdateResponses atomic.Int32
	// loseMergeResponses 是接下来合并 PR 时平台完成了合并、但响应丢失（返回暂时错误）的次数。
	loseMergeResponses atomic.Int32
	// loseCloseResponses 是接下来关闭 issue 时平台完成了关闭、但响应丢失（返回暂时错误）的次数。
	loseCloseResponses atomic.Int32
	// limitIssues 是接下来读取 PR 关联的 issue 时被平台限流的次数。
	limitIssues atomic.Int32
	// beforeMerge 非空时在请求合并之前执行一次（模拟读完快照后、合并之前 PR 有了新的 commit）。
	beforeMerge func()
	// afterMerge 非空时在合并成功之后执行一次（模拟合并之后、关闭关联的 issue 之前发生的事）。
	afterMerge func()
	// afterComment 非空时在评论成功之后执行一次（例如取消这次处理的 context，模拟评论生效后、记录下一步之前进程中断）。
	afterComment func()
}

// flakyForge 让评论按 harness.failComments 失败、更新分支和合并按 harness.loseUpdateResponses、loseMergeResponses 丢失响应、
// 合并之前执行 harness.beforeMerge，
// 其余操作照常交给模拟的 GitHub。
type flakyForge struct {
	forge.Repo
	h *harness
}

func (f flakyForge) Comment(ctx context.Context, number int, body string) error {
	if f.h.failComments.Add(-1) >= 0 {
		return &gh.RateLimitError{Installation: 1, Kind: gh.RateLimitSecondary, Until: time.Now().Add(time.Minute)}
	}
	err := f.Repo.Comment(ctx, number, body)
	if hook := f.h.afterComment; hook != nil && err == nil {
		f.h.afterComment = nil
		hook()
	}
	return err
}

func (f flakyForge) Merge(ctx context.Context, number int, method, expectedHead string) (string, error) {
	if f.h.failMerges.Add(-1) >= 0 {
		return "", &gh.RateLimitError{Installation: 1, Kind: gh.RateLimitSecondary, Until: time.Now().Add(time.Minute)}
	}
	if hook := f.h.beforeMerge; hook != nil {
		f.h.beforeMerge = nil
		hook()
	}
	sha, err := f.Repo.Merge(ctx, number, method, expectedHead)
	if hook := f.h.afterMerge; hook != nil && err == nil {
		f.h.afterMerge = nil
		hook()
	}
	if err == nil && f.h.loseMergeResponses.Add(-1) >= 0 {
		return "", errors.New("connection reset by peer")
	}
	return sha, err
}

func (f flakyForge) ClosingIssues(ctx context.Context, number int) ([]forge.Issue, error) {
	if f.h.limitIssues.Add(-1) >= 0 {
		return nil, &gh.RateLimitError{Installation: 1, GraphQL: true, Kind: gh.RateLimitPrimary, Until: time.Now().Add(time.Hour)}
	}
	return f.Repo.ClosingIssues(ctx, number)
}

func (f flakyForge) CloseIssue(ctx context.Context, number int) error {
	err := f.Repo.CloseIssue(ctx, number)
	if err == nil && f.h.loseCloseResponses.Add(-1) >= 0 {
		return errors.New("connection reset by peer")
	}
	return err
}

func (f flakyForge) UpdateBranch(ctx context.Context, number int, expectedHead string) error {
	err := f.Repo.UpdateBranch(ctx, number, expectedHead)
	if err == nil && f.h.loseUpdateResponses.Add(-1) >= 0 {
		return errors.New("connection reset by peer")
	}
	return err
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessDB(t, store.New(pgtest.Pool(t)))
}

// newHarnessDB 与 newHarness 相同，数据库用 db（例如带 QueryTracer 的连接池）。
func newHarnessDB(t *testing.T, db *store.DB) *harness {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("没有 git")
	}
	h := &harness{t: t, ctx: t.Context(), db: db, dir: t.TempDir(), now: time.Now()}
	gittest.Init(t, h.dir, "main", map[string]string{"README.md": "demo\n"})
	h.fake = fakegithub.New(testAccount)
	t.Cleanup(h.fake.Close)
	h.repo = &fakegithub.Repo{ID: repoID, Owner: testAccount, Name: "demo", Dir: h.dir, Private: true}
	h.fake.AddRepo(h.repo)
	h.exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, default_branch, clone_url) VALUES ($1,$2,1,$3,'demo','main','')`,
		repoID, h.fake.InstallationID, testAccount)
	client := &gh.Client{AppID: h.fake.AppID, Key: testKey(), APIURL: h.fake.URL, UploadURL: h.fake.URL}
	h.svc = New(Deps{
		DB: h.db,
		Forge: func(r *store.Repo) forge.Repo {
			return flakyForge{Repo: forge.GitHub(client, r.InstallationID, r.FullName()), h: h}
		},
		Outbox: outbox.NewWriter(true), Log: slog.New(slog.DiscardHandler), PublicURL: "https://kiln.example",
		Verifications: []store.VerificationSource{testVerifications},
	})
	h.svc.now = func() time.Time { return h.now }
	return h
}

// testVerifications 是测试用的验证来源：PR head 的 pull_request run（与 CI 的来源相同的条件，在调用方的事务中读取）。
func testVerifications(ctx context.Context, q store.Querier, repo int64, pr int, head, baseRef string, withJobs bool) ([]store.Verification, error) {
	rows, err := q.Query(ctx, `SELECT r.id, r.workflow_name, r.workflow, r.state,
			COALESCE(array_agg(j.job_name ORDER BY j.id) FILTER (WHERE j.id IS NOT NULL), '{}'),
			COALESCE(array_agg(j.state::text ORDER BY j.id) FILTER (WHERE j.id IS NOT NULL), '{}')
		FROM runs r LEFT JOIN jobs j ON $5 AND j.run_id=r.id AND j.rerun=r.current_rerun
		WHERE r.repo_id=$1 AND r.event='pull_request' AND r.pr_number=$2 AND r.sha=$3 AND r.github_ctx->>'base_ref'=$4
		GROUP BY r.id ORDER BY r.id`, repo, pr, head, baseRef, withJobs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.Verification, error) {
		var v store.Verification
		var file string
		var names, states []string
		if err := row.Scan(&v.ID, &v.Name, &file, &v.State, &names, &states); err != nil {
			return v, err
		}
		v.Source = workflow.BaseName(file)
		for i, n := range names {
			v.Jobs = append(v.Jobs, store.VerificationJob{Name: n, State: states[i]})
		}
		return v, nil
	})
}

func (h *harness) git(args ...string) string {
	h.t.Helper()
	cmd := exec.CommandContext(context.WithoutCancel(h.ctx), "git", args...)
	cmd.Dir = h.dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("git %v：%v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit 在当前分支上写入 files 并提交，返回新的 commit。
func (h *harness) commit(files map[string]string, msg string) string {
	h.t.Helper()
	for name, content := range files {
		p := filepath.Join(h.dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			h.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			h.t.Fatal(err)
		}
	}
	h.git("add", "-A")
	h.git("commit", "-q", "--allow-empty", "-m", msg)
	return h.git("rev-parse", "HEAD")
}

// branch 从 main 建分支 name，提交一个文件后切回 main，返回分支的 head。
func (h *harness) branch(name string) string {
	h.t.Helper()
	h.git("checkout", "-q", "-b", name, "main")
	sha := h.commit(map[string]string{name + ".txt": name + "\n"}, name)
	h.git("checkout", "-q", "main")
	return sha
}

func (h *harness) exec(sql string, args ...any) {
	h.t.Helper()
	if _, err := h.db.Exec(h.ctx, sql, args...); err != nil {
		h.t.Fatalf("%s：%v", sql, err)
	}
}

// openPR 登记一个打开的、带 kiln:merge 的 PR，并加入队列。
func (h *harness) openPR(n int, branch, head string) {
	h.t.Helper()
	h.fake.SetPull(h.repo, fakegithub.Pull{Number: n, Title: "PR " + branch, HeadRef: branch, HeadSHA: head, Labels: []string{Label}})
	if _, err := h.svc.Enqueue(h.ctx, repoID, n, head, "main", "github:"+testAccount); err != nil {
		h.t.Fatal(err)
	}
}

// verified 模拟 Kiln 按默认分支规划完 head 的 PR 事件，并且 run 处于 states（每个一个 run）。
func (h *harness) verified(n int, head string, states ...store.RunState) {
	h.t.Helper()
	h.planned(n, head, "main")
	for i, st := range states {
		h.exec(`INSERT INTO runs (repo_id, workflow, workflow_name, event, ref, sha, source, dedupe_key, pr_number, state, github_ctx)
			VALUES ($1,'ci.yml',$2,'pull_request',$3,$4,'webhook',gen_random_uuid()::text,$5,$6,'{"base_ref":"main"}')`,
			repoID, "CI "+string(rune('A'+i)), workflow.PullRef(n), head, n, string(st))
	}
}

// planned 记录 PR 的 head 按目标分支 base 规划完成（pr_plans；base 为空表示没有规划过，例如只记录了基线）。
func (h *harness) planned(n int, head, base string) {
	h.t.Helper()
	if base != "" {
		h.exec(`INSERT INTO pr_plans (repo_id, pr_number, sha, base_ref) VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`, repoID, n, head, base)
	}
}

// setRuns 把 PR head 的全部 run 改为 state。
func (h *harness) setRuns(n int, head string, state store.RunState) {
	h.exec(`UPDATE runs SET state=$3 WHERE repo_id=$1 AND pr_number=$2 AND sha=$4`, repoID, n, string(state), head)
}

// wantAutoTag 检查 PR n 合并后记下的自动打 tag 记录，以及通知了执行者。
func (h *harness) wantAutoTag(n int, sha, mergedBy, source string, labels ...string) {
	h.t.Helper()
	var (
		gotSHA, gotBy, gotSource, gotBase string
		gotLabels                         []string
		gotBot                            bool
		notes                             int
	)
	if err := h.db.QueryRow(h.ctx, `SELECT sha, merged_by, source, labels, base_ref, sender_is_bot
		FROM auto_tags WHERE repo_id=$1 AND pr_number=$2`, repoID, n).
		Scan(&gotSHA, &gotBy, &gotSource, &gotLabels, &gotBase, &gotBot); err != nil {
		h.t.Fatalf("PR #%d 的自动打 tag 记录：%v", n, err)
	}
	if gotSHA != sha || gotBy != mergedBy || gotSource != source || !slices.Equal(gotLabels, labels) {
		h.t.Fatalf("PR #%d 的自动打 tag 记录：%s %s %s %v，想要 %s %s %s %v", n, gotSHA, gotBy, gotSource, gotLabels, sha, mergedBy, source, labels)
	}
	if gotBase != "main" || gotBot {
		h.t.Fatalf("PR #%d 的自动打 tag 记录：base=%q sender_is_bot=%v", n, gotBase, gotBot)
	}
	if err := h.db.QueryRow(h.ctx, `SELECT count(*) FROM outbox WHERE kind=$1`, mqevents.KindAutoTag).Scan(&notes); err != nil || notes == 0 {
		h.t.Fatalf("应通知自动打 tag 的执行者：%d（%v）", notes, err)
	}
}

func (h *harness) process() {
	h.t.Helper()
	if err := h.svc.Process(h.ctx, repoID); err != nil {
		h.t.Fatalf("Process：%v", err)
	}
}

func (h *harness) entry(n int) *Entry {
	h.t.Helper()
	e, err := Latest(h.ctx, h.db, repoID, n)
	if err != nil || e == nil {
		h.t.Fatalf("读取 PR #%d 的队列项：%v，%v", n, e, err)
	}
	wantNote(h.t, "状态", e.Status, e.StatusNote)
	wantNote(h.t, "原因", e.Reason, e.ReasonNote)
	return e
}

// wantNote 断言执行者写下的中文说明都带着原因码（Dashboard 按语言显示），并且就是原因码的说明（同一个判断）。
func wantNote(t *testing.T, what, text string, n Note) {
	t.Helper()
	if (text == "") != (n.Code == "") {
		t.Fatalf("%s %q 的原因码是 %q：说明和原因码应一起写入、一起清空", what, text, n.Code)
	}
	if n.Code != "" && shorten.Text(n.Text(), maxReasonLen) != text {
		t.Fatalf("%s的原因码 %s（%+v）的说明是 %q，记下的是 %q", what, n.Code, n.Params, n.Text(), text)
	}
}

func (h *harness) pull(n int) fakegithub.Pull {
	h.t.Helper()
	p, ok := h.fake.GetPull(h.repo, n)
	if !ok {
		h.t.Fatalf("没有 PR #%d", n)
	}
	return p
}

func (h *harness) wantState(n int, state, reason string) *Entry {
	h.t.Helper()
	e := h.entry(n)
	if e.State != state || !strings.Contains(e.Reason, reason) {
		h.t.Fatalf("PR #%d：state=%s reason=%q status=%q，想要 %s、原因包含 %q", n, e.State, e.Reason, e.Status, state, reason)
	}
	return e
}

func (h *harness) wantStatus(n int, status string) {
	h.t.Helper()
	if e := h.entry(n); e.State != StateQueued || !strings.Contains(e.Status, status) {
		h.t.Fatalf("PR #%d：state=%s status=%q，想要排队中、状态包含 %q", n, e.State, e.Status, status)
	}
}
