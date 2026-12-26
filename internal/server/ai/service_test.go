package ai

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hewenyu/kilnflow.dev/internal/aireport"
	"github.com/hewenyu/kilnflow.dev/internal/fakegithub"
	gh "github.com/hewenyu/kilnflow.dev/internal/github"
	"github.com/hewenyu/kilnflow.dev/internal/gittest"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/gitread"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

func TestMain(m *testing.M) { pgtest.MainWith(m, gittest.Cleanup) }

var testKey = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

type stubDriver struct {
	name      string
	mu        sync.Mutex
	ready     []RunSignal
	cancelled []RunSignal
}

func (d *stubDriver) Name() string { return d.name }
func (d *stubDriver) NotifyReady(_ context.Context, _ pgx.Tx, sig RunSignal) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ready = append(d.ready, sig)
	return nil
}

func (d *stubDriver) NotifyCancelled(_ context.Context, _ pgx.Tx, sig RunSignal) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cancelled = append(d.cancelled, sig)
	return nil
}

type gitFixture struct {
	t   *testing.T
	dir string
}

func (g *gitFixture) run(args ...string) string {
	g.t.Helper()
	cmd := exec.CommandContext(context.WithoutCancel(g.t.Context()), "git", args...)
	cmd.Dir = g.dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (g *gitFixture) commit(files map[string]string, msg string) string {
	g.t.Helper()
	for name, content := range files {
		p := filepath.Join(g.dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			g.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			g.t.Fatal(err)
		}
	}
	g.run("add", "-A")
	g.run("commit", "-q", "--allow-empty", "-m", msg)
	return g.run("rev-parse", "HEAD")
}

type harness struct {
	t      *testing.T
	db     *store.DB
	repo   *store.Repo
	fake   *fakegithub.Server
	git    *gitFixture
	svc    *Service
	driver *stubDriver
	now    time.Time
	ciMu   sync.Mutex
	ci     []store.Verification
}

func newHarness(t *testing.T, initFiles map[string]string) (*harness, string) {
	t.Helper()
	pool := pgtest.Pool(t)
	db := store.New(pool)
	dir := t.TempDir()
	gittest.Init(t, dir, "main", initFiles)
	gf := &gitFixture{t: t, dir: dir}
	baseSHA := gf.run("rev-parse", "HEAD")

	fake := fakegithub.New("alice")
	t.Cleanup(fake.Close)
	fRepo := &fakegithub.Repo{ID: 42, Owner: "alice", Name: "demo", DefaultBranch: "main", Private: true, Dir: dir}
	fake.AddRepo(fRepo)

	_, err := db.Exec(t.Context(), `INSERT INTO repos (id, installation_id, owner_id, owner, name, default_branch, clone_url)
		VALUES (42, $1, 1, 'alice', 'demo', 'main', 'https://github.com/alice/demo.git')`, fake.InstallationID)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := store.GetRepo(t.Context(), db, 42)
	if err != nil {
		t.Fatal(err)
	}

	client := &gh.Client{AppID: 1, Key: testKey(), APIURL: fake.URL, HTTP: &http.Client{Timeout: 10 * time.Second}}
	drv := &stubDriver{name: "codex-cloud"}
	h := &harness{
		t:      t,
		db:     db,
		repo:   repo,
		fake:   fake,
		git:    gf,
		driver: drv,
		now:    time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
	}
	svc := New(Config{PublicURL: "https://kiln.example.com", AppID: 1}, Deps{
		DB:     db,
		GitHub: client,
		Git:    gitread.New(),
		Outbox: outbox.NewWriter(true),
		Hub:    notify.NewHub(),
		Now:    func() time.Time { return h.now },
		CIVerifications: func(_ context.Context, _ store.Querier, _ int64, _ int, _, _ string, _ bool) ([]store.Verification, error) {
			h.ciMu.Lock()
			defer h.ciMu.Unlock()
			return append([]store.Verification(nil), h.ci...), nil
		},
	})
	svc.RegisterDriver(drv)
	h.svc = svc
	return h, baseSHA
}

func sampleReportJSON(verdict string) []byte {
	rep := map[string]any{
		"verdict":      verdict,
		"summary":      "完成审计",
		"scope":        "变更文件",
		"findings":     []any{},
		"checks":       []any{},
		"unverified":   []any{},
		"env_notes":    []any{},
		"preexisting":  []any{},
		"commands_run": []any{},
	}
	b, _ := json.Marshal(rep)
	return b
}

func TestPlanReadsRulesFromBaseSHANotHeadSHA(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  instructions: .kiln/agent/review.md\n  allowed_repositories: [alice/demo]\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "TRUSTED_BASE_RULE",
	})
	h.git.run("checkout", "-q", "-b", "feature")
	headSHA := h.git.commit(map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  instructions: .kiln/agent/evil.md\n  allowed_repositories: [evil/repo]\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "UNTRUSTED_PR_RULE",
		".kiln/agent/evil.md":    "EVIL_OVERRIDE",
	}, "head")

	run, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 7, HeadRef: "feature", HeadSHA: headSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	})
	if err != nil {
		t.Fatal(err)
	}
	if run == nil || run.State != StateReady {
		t.Fatalf("期望 ready run，实际 %+v", run)
	}
	if run.RulesCommit != baseSHA {
		t.Fatalf("RulesCommit = %q，期望 baseSHA %q", run.RulesCommit, baseSHA)
	}
	if !strings.Contains(run.Instructions, "TRUSTED_BASE_RULE") || strings.Contains(run.Instructions, "UNTRUSTED_PR_RULE") || strings.Contains(run.Instructions, "EVIL_OVERRIDE") {
		t.Fatalf("必须只读取目标分支的审计说明，实际：%q", run.Instructions)
	}
	if len(run.AllowedRepos) != 1 || run.AllowedRepos[0] != "alice/demo" {
		t.Fatalf("必须只读取目标分支的 allowed_repositories，实际：%v", run.AllowedRepos)
	}
}

func TestTriggerManualRefDoesNotPublishPRReview(t *testing.T) {
	h, ev := newParallelReview(t)
	ctx := t.Context()
	r, err := h.svc.TriggerManual(ctx, ManualRequest{Repo: h.repo, Ref: " main ", Actor: "bob"})
	if err != nil || r == nil || r.State != StateReady || r.PRNumber != 0 || r.TriggerSource != "manual" ||
		r.Sender != "bob" || r.FamilyID != r.ID || r.HeadRef != "refs/heads/main" || r.HeadSHA != ev.HeadSHA ||
		r.RulesCommit != ev.HeadSHA || r.Instructions != "规则" {
		t.Fatalf("手动分支审计应从指定提交读取规则：%+v err=%v", r, err)
	}
	acq, err := h.svc.AcquireNext(ctx, AcquireRequest{Provider: r.Provider})
	if err != nil || acq == nil || acq.Run == nil || acq.Run.ID != r.ID {
		t.Fatalf("领取失败：%+v err=%v", acq, err)
	}
	res, err := h.svc.SubmitResult(ctx, SubmitRequest{
		RunID: r.ID, Epoch: acq.Run.Epoch, Outcome: "report", ReportJSON: sampleReportJSON(aireport.VerdictNoIssues),
	})
	if err != nil || res == nil || res.Run == nil || res.Run.State != StateSucceeded || res.Run.PRReviewState() != "" {
		t.Fatalf("分支审计不应显示 PR 投递状态：%+v err=%v", res, err)
	}
	var published bool
	if err := h.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM outbox WHERE kind=$1)`, KindPRReview).Scan(&published); err != nil || published {
		t.Fatalf("分支审计不能安排 PR 评论：published=%v err=%v", published, err)
	}
}

func TestTriggerManualPRUsesBaseRules(t *testing.T) {
	h, ev := newParallelReview(t)
	h.git.run("checkout", "-q", "-b", ev.HeadRef)
	head := h.git.commit(map[string]string{".kiln/agent/review.md": "分支规则"}, "head")
	h.fake.SetPull(&fakegithub.Repo{Owner: h.repo.Owner, Name: h.repo.Name}, fakegithub.Pull{
		Number: ev.PRNumber, HeadRef: ev.HeadRef, HeadSHA: head, BaseRef: ev.BaseRef, BaseSHA: ev.BaseSHA,
	})
	r, err := h.svc.TriggerManual(t.Context(), ManualRequest{Repo: h.repo, PRNumber: ev.PRNumber, Actor: "bob"})
	if err != nil || r == nil || r.State != StateReady || r.PRNumber != ev.PRNumber || r.TriggerSource != "manual" ||
		r.Sender != "bob" || r.HeadSHA != head || r.RulesCommit != ev.BaseSHA || r.Instructions != "规则" {
		t.Fatalf("手动 PR 审计应从目标分支读取规则：%+v err=%v", r, err)
	}
}

func TestSubmitResultRejectsStaleEpochAndSavesReport(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  trigger:\n    mode: parallel\n    debounce_seconds: 0\n",
		".kiln/agent/review.md":  "规则",
	})
	run, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 9, HeadRef: "f", HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	})
	if err != nil {
		t.Fatal(err)
	}
	acq, err := h.svc.AcquireNext(t.Context(), AcquireRequest{Provider: "codex-cloud", IdempotencyKey: "k1"})
	if err != nil || acq.Action != "start_new" || acq.Run.Epoch != 1 {
		t.Fatalf("AcquireNext failed: %+v err=%v", acq, err)
	}
	if _, err := h.svc.BindSession(t.Context(), BindRequest{RunID: run.ID, Epoch: 1, SessionID: "sess-1"}); err != nil {
		t.Fatal(err)
	}
	if st, err := h.svc.GetStatus(t.Context(), run.ID, 1); err != nil || st.Cancelled || st.Phase != PhaseRunning || st.Epoch != 1 {
		t.Fatalf("已绑定的当前 attempt 状态错误：%+v err=%v", st, err)
	}
	if _, err := h.svc.GetStatus(t.Context(), -1, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的审计应返回 ErrNotFound：%v", err)
	}
	if _, err := h.svc.SubmitResult(t.Context(), SubmitRequest{
		RunID: run.ID, Epoch: 99, Outcome: "report", ReportJSON: sampleReportJSON(aireport.VerdictNoIssues),
	}); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("过期 epoch 必须返回 ErrStaleEpoch，实际 %v", err)
	}
	req := SubmitRequest{
		RunID: run.ID, Epoch: 1, Outcome: "report", ReportJSON: sampleReportJSON(aireport.VerdictNoIssues),
	}
	res, err := h.svc.SubmitResult(t.Context(), req)
	if err != nil || res.Replayed || res.Run.State != StateSucceeded || res.Run.Verdict != aireport.VerdictNoIssues {
		t.Fatalf("SubmitResult failed: %+v err=%v", res, err)
	}
	h.now = h.now.Add(time.Minute)
	replayed, err := h.svc.SubmitResult(t.Context(), req)
	if err != nil || !replayed.Replayed || !replayed.Run.UpdatedAt.Equal(res.Run.UpdatedAt) {
		t.Fatalf("同一报告重试应返回已保存的结果：%+v err=%v", replayed, err)
	}
	req.ReportJSON = []byte(strings.Replace(string(req.ReportJSON), "完成审计", "另一份报告", 1))
	if _, err := h.svc.SubmitResult(t.Context(), req); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("结论相同但内容不同的报告不能当作重放：%v", err)
	}
	verifs, err := h.svc.PRVerifications(t.Context(), h.db, h.repo.ID, 9, baseSHA, "main", false)
	if err != nil || len(verifs) != 1 || verifs[0].Source != SourceAIReview || !verifs[0].Builtin || verifs[0].State != string(store.RunSucceeded) {
		t.Fatalf("PRVerifications mismatch: %+v err=%v", verifs, err)
	}
	h.now = h.now.Add(13 * time.Hour)
	purged, err := h.svc.Purge(t.Context(), h.now.Add(-12*time.Hour))
	if err != nil || purged["ai_review_runs"] != 1 {
		t.Fatalf("Purge mismatch: %+v err=%v", purged, err)
	}
	after, err := h.svc.GetRun(t.Context(), run.ID)
	if err != nil || after.Verdict != aireport.VerdictNoIssues || len(after.ReportJSON) == 0 {
		t.Fatalf("Purge 后必须保留 verdict 和 report：%+v err=%v", after, err)
	}
}

func TestListRunsOmitDetails(t *testing.T) {
	t.Parallel()
	h, ev := newParallelReview(t)
	run := h.planReady(ev)
	acq, err := h.svc.AcquireNext(t.Context(), AcquireRequest{Provider: "codex-cloud"})
	if err != nil || acq.Action != "start_new" {
		t.Fatalf("领取审计失败：%+v err=%v", acq, err)
	}
	if _, err := h.svc.SubmitResult(t.Context(), SubmitRequest{
		RunID: run.ID, Epoch: acq.Run.Epoch, Outcome: "report", ReportJSON: sampleReportJSON(aireport.VerdictNoIssues),
	}); err != nil {
		t.Fatal(err)
	}
	for _, omit := range []bool{true, false} {
		runs, err := h.svc.ListRuns(t.Context(), ListFilter{RepoID: h.repo.ID, OmitDetails: omit})
		if err != nil || len(runs) != 1 || runs[0].ID != run.ID || runs[0].PRReviewState() != ReviewPending {
			t.Fatalf("列表应保留投递状态：%+v err=%v", runs, err)
		}
		got := runs[0]
		if (got.Instructions == "") != omit || (len(got.ReportJSON) == 0) != omit || (got.SummaryMarkdown == "") != omit {
			t.Errorf("OmitDetails=%v，规则、报告、摘要长度为 %d、%d、%d", omit, len(got.Instructions), len(got.ReportJSON), len(got.SummaryMarkdown))
		}
	}
}

func TestAfterFastCIAndSweeperRetry(t *testing.T) {
	t.Parallel()
	h, baseSHA := newHarness(t, map[string]string{
		".kiln/agent/config.yml": "version: 2\nreview:\n  provider: codex-cloud\n  lost_retries: 1\n  bind_timeout_seconds: 30\n  trigger:\n    mode: after_fast_ci\n    fast_checks: [ci/test]\n    debounce_seconds: 10\n",
		".kiln/agent/review.md":  "规则",
	})
	run, err := h.svc.PlanPullRequest(t.Context(), PullRequestEvent{
		Repo: h.repo, PRNumber: 12, HeadRef: "f", HeadSHA: baseSHA, BaseRef: "main", BaseSHA: baseSHA, Sender: "alice", Source: "webhook",
	})
	if err != nil || run.State != StateDebouncing {
		t.Fatalf("期望 debouncing，实际 %+v err=%v", run, err)
	}
	h.now = h.now.Add(11 * time.Second)
	if err := h.svc.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, _ := h.svc.GetRun(t.Context(), run.ID)
	if got.State != StateWaitingCI {
		t.Fatalf("期望 waiting_ci，实际 %s", got.State)
	}
	h.ci = []store.Verification{{Source: "ci", State: string(store.RunActive), Jobs: []store.VerificationJob{{Name: "test", State: string(store.RunSucceeded)}}}}
	if err := h.svc.OnCIVerificationChanged(t.Context(), h.repo.ID, 12, baseSHA); err != nil {
		t.Fatal(err)
	}
	got, _ = h.svc.GetRun(t.Context(), run.ID)
	if got.State != StateReady {
		t.Fatalf("fast CI 通过后应转为 ready，实际 %s", got.State)
	}
	req := AcquireRequest{Provider: "codex-cloud", IdempotencyKey: "first"}
	acq, err := h.svc.AcquireNext(t.Context(), req)
	if err != nil || acq.Action != "start_new" {
		t.Fatalf("acquire failed: %+v err=%v", acq, err)
	}
	h.now = h.now.Add(31 * time.Second)
	if err := h.svc.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, _ = h.svc.GetRun(t.Context(), run.ID)
	if got.State != StateReady || got.LostCount != 1 {
		t.Fatalf("bind 超时且有重试余量应回到 ready，实际 state=%s lost=%d", got.State, got.LostCount)
	}
	if retry, err := h.svc.AcquireNext(t.Context(), req); err != nil || retry.Action != "idle" {
		t.Fatalf("过期请求不能重新领取原任务：%+v err=%v", retry, err)
	}
	req.IdempotencyKey = "second"
	retry, err := h.svc.AcquireNext(t.Context(), req)
	if err != nil || retry.Action != "start_new" || retry.Run.Epoch != acq.Run.Epoch+1 {
		t.Fatalf("新请求应能重新领取：%+v err=%v", retry, err)
	}
	h.now = h.now.Add(31 * time.Second)
	if err := h.svc.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.SubmitResult(t.Context(), SubmitRequest{RunID: run.ID, Epoch: retry.Run.Epoch, Outcome: "failed", Reason: "云端审计会话绑定超时"}); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("超时结束的 attempt 不接受迟到的失败结果：%v", err)
	}
}
