package autoscale

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1/runnerv1connect"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/fakecloud"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/retention"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/runnerapi"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/scheduler"
	"github.com/hewenyu/kilnflow.dev/internal/server/logstore"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/outbox"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/workflow"
)

type controllerHarness struct {
	t      *testing.T
	db     *store.DB
	store  *Store
	driver *fakecloud.Driver
	fake   *fakecloud.Provider
	ctrl   *Controller
	hub    *notify.Hub
	cas    *cas.FSStore
	logs   *logstore.Store
	client runnerv1connect.RunnerServiceClient

	mu  sync.Mutex
	now time.Time
	seq atomic.Int64
}

func newControllerHarness(t *testing.T, mutate ...func(*ControllerConfig)) *controllerHarness {
	t.Helper()
	db := store.New(pgtest.Pool(t))
	master := testMasterKey(11)
	asStore := NewStore(db, master)
	drv := fakecloud.NewDriver(cloud.KindGCP)
	hub := notify.NewHub()
	log := slog.New(slog.DiscardHandler)

	casStore := &cas.FSStore{Root: t.TempDir()}
	ls, err := logstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ob := outbox.NewWriter(false)
	eng := engine.New(engine.Config{InfraRetryMax: 2, LeaseTTL: 2 * time.Minute}, engine.Deps{
		DB: db, CAS: casStore, Outbox: ob, Hub: hub, Log: log,
	})
	sched := scheduler.New(scheduler.Config{LeaseTTL: 2 * time.Minute}, scheduler.Deps{
		DB: db, Engine: eng, Outbox: ob, Log: log,
	})
	keys := auth.NewKeys([]byte("test-token-key"), []byte("test-cas-key"), "admin")
	svc := runnerapi.New(runnerapi.Config{
		LeaseTTL:        2 * time.Minute,
		AcquireLongPoll: 50 * time.Millisecond,
		MasterKey:       master,
	}, runnerapi.Deps{
		DB: db, CAS: casStore, Keys: keys, Logs: ls, Engine: eng, Scheduler: sched, Hub: hub, Log: log,
	})
	mux := http.NewServeMux()
	mux.Handle(runnerv1connect.NewRunnerServiceHandler(svc))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	h := &controllerHarness{
		t:      t,
		db:     db,
		store:  asStore,
		driver: drv,
		fake:   drv.Provider(),
		hub:    hub,
		cas:    casStore,
		logs:   ls,
		client: runnerv1connect.NewRunnerServiceClient(srv.Client(), srv.URL),
		now:    time.Now().UTC().Truncate(time.Microsecond),
	}
	h.fake.SetNow(h.Now)

	cfg := ControllerConfig{
		Interval:           30 * time.Second,
		OrphanInterval:     5 * time.Minute,
		BootTimeout:        12 * time.Minute,
		StockoutCooldown:   2 * time.Minute,
		GlobalMaxInstances: 20,
		PublicURL:          srv.URL,
		ClusterTag:         "kiln",
		OrphanGrace:        2 * time.Minute,
		Now:                h.Now,
	}
	for _, fn := range mutate {
		fn(&cfg)
	}
	h.ctrl = NewController(cfg, ControllerDeps{
		DB:       db,
		Store:    asStore,
		Registry: cloud.NewRegistry(drv),
		Hub:      hub,
		Log:      log,
	})
	return h
}

func (h *controllerHarness) Now() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *controllerHarness) Advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

func (h *controllerHarness) exec(sql string, args ...any) {
	h.t.Helper()
	if _, err := h.db.Exec(h.t.Context(), sql, args...); err != nil {
		h.t.Fatalf("%s：%v", sql, err)
	}
}

func (h *controllerHarness) addProvider(name string, enabled bool, maxInst int) *CloudProvider {
	h.t.Helper()
	p, err := h.store.CreateProvider(h.t.Context(), ProviderInput{
		Name:            name,
		Kind:            string(cloud.KindGCP),
		Enabled:         enabled,
		MaxInstances:    maxInst,
		Config:          json.RawMessage(`{"project_id":"demo","cluster_tag":"kiln"}`),
		Credentials:     []byte(`{"client_email":"sa@demo.iam.gserviceaccount.com"}`),
		CredentialsHint: "sa@demo",
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return p
}

func (h *controllerHarness) addTemplate(in TemplateInput) *CloudTemplate {
	h.t.Helper()
	tpl, err := h.store.CreateTemplate(h.t.Context(), in)
	if err != nil {
		h.t.Fatal(err)
	}
	return tpl
}

func (h *controllerHarness) addPendingJob(platform string, exec workflow.ExecutorKind, cpu float64, memGiB int64, effects bool) int64 {
	h.t.Helper()
	n := h.seq.Add(1)
	repoID := 2000 + n
	h.exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency)
		VALUES ($1, 1, 1, 'org', $2, 'https://example.com/r.git', 8)`, repoID, fmt.Sprintf("repo-%d", n))
	var runID int64
	if err := h.db.QueryRow(h.t.Context(), `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'deadbeef', 'webhook', $2, 'active') RETURNING id`,
		repoID, fmt.Sprintf("run-%d", n)).Scan(&runID); err != nil {
		h.t.Fatal(err)
	}
	h.exec(`INSERT INTO run_reruns (run_id, rerun, state) VALUES ($1, 0, 'active')`, runID)
	spec := workflow.Spec{
		Platform:       platform,
		Executor:       exec,
		Container:      "alpine",
		CPU:            cpu,
		MemoryBytes:    memGiB * testGiB,
		Effects:        effects,
		Steps:          []workflow.StepSpec{{Name: "test", Run: "echo ok", Shell: "sh"}},
		TimeoutMinutes: 10,
	}
	var jobID int64
	if err := h.db.QueryRow(h.t.Context(), `INSERT INTO jobs (
		kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, effects, state, priority, queued_at
	) VALUES ('normal', $1, $2, $2, $2, $3, $4, $5, $6, 'pending', 1, now()) RETURNING id`,
		runID, fmt.Sprintf("job-%d", n), store.MustJSON(spec), platform, exec, effects).Scan(&jobID); err != nil {
		h.t.Fatal(err)
	}
	return jobID
}

func (h *controllerHarness) addPermanentRunner(name, platform string, cpu float64, memGiB int64, maxJobs int) int64 {
	h.t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		h.t.Fatal(err)
	}
	var id int64
	if err := h.db.QueryRow(h.t.Context(), `INSERT INTO runners (name, kind, public_key, state, last_seen_at)
		VALUES ($1, 'ci', $2, 'active', now()) RETURNING id`, name, pub).Scan(&id); err != nil {
		h.t.Fatal(err)
	}
	capVal := store.RunnerCapacity{
		Machine: store.Resources{CPU: cpu, Memory: memGiB * testGiB},
		MaxJobs: maxJobs,
	}
	h.exec(`INSERT INTO ci_runners (runner_id, pool, platforms, executors, capacity)
		VALUES ($1, 'default', $2, '{oci,host}', $3)`, id, []string{platform}, store.MustJSON(capVal))
	return id
}

type simRunner struct {
	h      *controllerHarness
	id     int64
	name   string
	token  string
	state  *runnerv1.RunnerState
	enroll *runnerv1.EnrollResponse
}

func (h *controllerHarness) enrollSimulatedRunner(spec cloud.CreateSpec, cpu float64, memGiB int64, maxJobs int) *simRunner {
	h.t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		h.t.Fatal(err)
	}
	st := &runnerv1.RunnerState{
		Version:   "v1",
		Platforms: []string{spec.Platform},
		Executors: []string{"oci", "host"},
		Capacity: &runnerv1.Capacity{
			Machine: &runnerv1.Resources{Cpu: cpu, MemoryBytes: memGiB * testGiB},
			MaxJobs: int32(maxJobs),
		},
	}
	enr, err := h.client.Enroll(h.t.Context(), connect.NewRequest(&runnerv1.EnrollRequest{
		Token:     spec.EnrollToken,
		Name:      spec.RunnerName,
		PublicKey: pub,
		State:     st,
	}))
	if err != nil {
		h.t.Fatalf("Enroll 模拟 Runner 失败：%v", err)
	}
	nonceBytes := make([]byte, 16)
	_, _ = rand.Read(nonceBytes)
	nonce := hex.EncodeToString(nonceBytes)
	ts := time.Now().Unix()
	msg := fmt.Sprintf("kiln-runner-auth:%d:%d:%s", enr.Msg.RunnerId, ts, nonce)
	authResp, err := h.client.Authenticate(h.t.Context(), connect.NewRequest(&runnerv1.AuthenticateRequest{
		RunnerId:  enr.Msg.RunnerId,
		Timestamp: ts,
		Nonce:     nonce,
		Signature: ed25519.Sign(priv, []byte(msg)),
	}))
	if err != nil {
		h.t.Fatalf("Authenticate 失败：%v", err)
	}
	return &simRunner{
		h:      h,
		id:     enr.Msg.RunnerId,
		name:   spec.RunnerName,
		token:  authResp.Msg.AccessToken,
		state:  st,
		enroll: enr.Msg,
	}
}

func (r *simRunner) acquire() []*runnerv1.JobSpec {
	r.h.t.Helper()
	req := connect.NewRequest(&runnerv1.AcquireRequest{
		State:     r.state,
		MaxJobs:   1,
		RequestId: fmt.Sprintf("acq-%d", r.h.seq.Add(1)),
	})
	req.Header().Set("Authorization", "Bearer "+r.token)
	resp, err := r.h.client.Acquire(r.h.t.Context(), req)
	if err != nil {
		r.h.t.Fatalf("Acquire：%v", err)
	}
	return resp.Msg.Jobs
}

func (r *simRunner) completeSuccess(ref *runnerv1.AttemptRef) {
	r.h.t.Helper()
	omBytes := store.MustJSON(cas.OutputManifest{Schema: cas.OutputSchema})
	omDigest := cas.Digest(omBytes)
	if _, err := r.h.cas.Put(r.h.t.Context(), omDigest, bytes.NewReader(omBytes)); err != nil {
		r.h.t.Fatal(err)
	}
	rmBytes := store.MustJSON(cas.ResultManifest{Schema: cas.ResultSchema, Outputs: map[string]string{"out": omDigest}})
	rmDigest := cas.Digest(rmBytes)
	if _, err := r.h.cas.Put(r.h.t.Context(), rmDigest, bytes.NewReader(rmBytes)); err != nil {
		r.h.t.Fatal(err)
	}
	req := connect.NewRequest(&runnerv1.CompleteRequest{
		Ref:                  ref,
		Outcome:              runnerv1.Outcome_OUTCOME_SUCCEEDED,
		ResultManifestDigest: rmDigest,
	})
	req.Header().Set("Authorization", "Bearer "+r.token)
	if _, err := r.h.client.Complete(r.h.t.Context(), req); err != nil {
		r.h.t.Fatalf("Complete(succeeded)：%v", err)
	}
}

func (r *simRunner) completePreempted(ref *runnerv1.AttemptRef) {
	r.h.t.Helper()
	req := connect.NewRequest(&runnerv1.CompleteRequest{
		Ref:        ref,
		Outcome:    runnerv1.Outcome_OUTCOME_INFRA_ERROR,
		ErrorClass: "infra.preempted",
		Message:    "实例收到云厂商 Spot 抢占通知",
	})
	req.Header().Set("Authorization", "Bearer "+r.token)
	if _, err := r.h.client.Complete(r.h.t.Context(), req); err != nil {
		r.h.t.Fatalf("Complete(preempted)：%v", err)
	}
}

func (r *simRunner) retire(reason string) {
	r.h.t.Helper()
	req := connect.NewRequest(&runnerv1.RetireRequest{Reason: reason})
	req.Header().Set("Authorization", "Bearer "+r.token)
	resp, err := r.h.client.Retire(r.h.t.Context(), req)
	if err != nil {
		r.h.t.Fatalf("Retire(%s)：%v", reason, err)
	}
	if !resp.Msg.Accepted {
		r.h.t.Fatalf("Retire(%s) 应返回 accepted=true", reason)
	}
}

func assertRunnerRevokedAndArchived(t *testing.T, db *store.DB, runnerID int64) {
	t.Helper()
	var rState string
	var rDrain bool
	var archivedAt *time.Time
	if err := db.QueryRow(t.Context(), `SELECT r.state, r.drain, c.archived_at
		FROM runners r JOIN ci_runners c ON c.runner_id=r.id WHERE r.id=$1`, runnerID).
		Scan(&rState, &rDrain, &archivedAt); err != nil {
		t.Fatal(err)
	}
	if rState != store.RunnerRevoked || !rDrain || archivedAt == nil {
		t.Fatalf("临时 Runner 应被吊销并归档：state=%s drain=%v archived=%v", rState, rDrain, archivedAt)
	}
}

func assertRetentionPurgesEphemeral(t *testing.T, h *controllerHarness, instID, runnerID, attID int64, runnerName string) {
	t.Helper()
	ctx := t.Context()
	h.exec(`UPDATE cloud_instances SET terminated_at = now() - interval '13 hours' WHERE id=$1`, instID)
	h.exec(`UPDATE ci_runners SET archived_at = now() - interval '13 hours' WHERE runner_id=$1`, runnerID)
	collector := retention.New(retention.Config{Retention: 12 * time.Hour}, retention.Deps{
		DB:      h.db,
		CAS:     h.cas,
		Logs:    h.logs,
		Log:     slog.New(slog.DiscardHandler),
		Purgers: []retention.Purger{h.store},
	})
	res, err := collector.Collect(ctx)
	if err != nil {
		t.Fatalf("retention.Collect 失败：%v", err)
	}
	if res.Domains["cloud_instances"] != 1 || res.Domains["ephemeral_runners"] != 1 {
		t.Fatalf("retention 应清理 1 条云实例与 1 条临时 Runner，实际 %+v", res.Domains)
	}
	if _, err := h.store.GetInstance(ctx, instID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("过期云实例应已清理，实际 err=%v", err)
	}
	var attRunnerID *int64
	var attRunnerName *string
	if err := h.db.QueryRow(ctx, `SELECT runner_id, runner_name FROM attempts WHERE id=$1`, attID).
		Scan(&attRunnerID, &attRunnerName); err != nil {
		t.Fatal(err)
	}
	if attRunnerID != nil || attRunnerName == nil || *attRunnerName != runnerName {
		t.Fatalf("历史 attempt 应保留回填后的 runner_name=%q，实际 id=%v name=%v", runnerName, attRunnerID, attRunnerName)
	}
	if afterUsage, err := h.store.ListMonthlyUsage(ctx, ""); err != nil || len(afterUsage) != 1 || afterUsage[0].Launches != 1 {
		t.Fatalf("retention 清理后月度用量表必须长期保留：%+v err=%v", afterUsage, err)
	}
}

func assertHardGapSpec(t *testing.T, spec cloud.CreateSpec) {
	t.Helper()
	if spec.EnrollToken == "" || spec.ServerURL == "" || !spec.Spot {
		t.Fatalf("CreateSpec 基本字段异常：%+v", spec)
	}
	if spec.IdleTimeoutSeconds != 600 || spec.FirstIdleTimeoutSeconds != 300 || spec.MaxLifetimeSeconds != 21600 {
		t.Fatalf("CreateSpec 超时参数异常：%+v", spec)
	}
}

func assertHardGapEnrollResp(t *testing.T, resp *runnerv1.EnrollResponse) {
	t.Helper()
	if !resp.Ephemeral || !resp.Spot {
		t.Fatalf("EnrollResponse 标记异常：%+v", resp)
	}
	if resp.IdleTimeoutSeconds != 600 || resp.FirstIdleTimeoutSeconds != 300 || resp.MaxLifetimeSeconds != 21600 {
		t.Fatalf("EnrollResponse 超时参数异常：%+v", resp)
	}
}

func assertMonthlyUsageIdempotent(t *testing.T, h *controllerHarness, instID int64, prov *CloudProvider, tpl *CloudTemplate) {
	t.Helper()
	ctx := t.Context()
	repAgain, err := h.store.RecordMonthlyUsage(ctx, UsageReportInput{
		InstanceID:   instID,
		ProviderKind: prov.Kind,
		ProviderName: prov.Name,
		TemplateName: tpl.Name,
	})
	if err != nil || repAgain {
		t.Fatalf("重复结算应返回 reported=false：rep=%v err=%v", repAgain, err)
	}
	usage, err := h.store.ListMonthlyUsage(ctx, "")
	if err != nil || len(usage) != 1 {
		t.Fatalf("月度用量记录异常：usage=%+v err=%v", usage, err)
	}
	u := usage[0]
	if u.Launches != 1 || u.JobsExecuted != 1 || u.Failures != 0 || u.Preemptions != 0 {
		t.Fatalf("月度用量计数不符：%+v", u)
	}
	if u.RuntimeSeconds < 500 || u.EstimatedCostUSD <= 0 {
		t.Fatalf("月度用量时长或费用异常：%+v", u)
	}
}

func TestController_HardGapLifecycleAndRetentionPurge(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-main", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-8c16g-spot",
		ScaleMode:               ScaleModeMissingOnly,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci", "host"},
		CPU:                     8,
		MemoryBytes:             16 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		HourlyCostUSD:           0.36,
		MaxInstances:            3,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		MaxLifetimeSeconds:      21600,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	// 常驻机只有 4C8G，无法满足 8C16G 任务（构成硬缺口，零宽限立即扩容）。
	h.addPermanentRunner("perm-4c", "linux/amd64", 4, 8, 2)
	jobID := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 8, 16, false)

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce 扩容失败：%v", err)
	}
	created := h.fake.Created()
	if len(created) != 1 {
		t.Fatalf("应创建 1 台 8C16G 实例，实际 %d 台", len(created))
	}
	spec := created[0].Spec
	assertHardGapSpec(t, spec)

	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil || inst.State != InstanceBooting || inst.TriggerReason != TriggerMissing || inst.Zone != "us-central1-a" {
		t.Fatalf("实例创建后状态异常：inst=%+v err=%v", inst, err)
	}

	sr := h.enrollSimulatedRunner(spec, 8, 16, 1)
	assertHardGapEnrollResp(t, sr.enroll)
	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceOnline || inst.RunnerID == nil || *inst.RunnerID != sr.id {
		t.Fatalf("Enroll 后实例应转为 online：inst=%+v err=%v", inst, err)
	}

	jobs := sr.acquire()
	if len(jobs) != 1 || jobs[0].JobId != jobID {
		t.Fatalf("临时 Runner 应领取 8C16G job %d，实际 %+v", jobID, jobs)
	}
	attID := jobs[0].Ref.AttemptId
	sr.completeSuccess(jobs[0].Ref)
	sr.retire("idle")

	h.Advance(10 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce 回收失败：%v", err)
	}
	if got := h.fake.Instances(); len(got) != 0 {
		t.Fatalf("远端云实例应已销毁，残留 %+v", got)
	}
	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceTerminated || !inst.BilledReported || inst.JobsExecuted != 1 || inst.TerminationReason != "idle" {
		t.Fatalf("回收后实例状态异常：inst=%+v err=%v", inst, err)
	}
	assertRunnerRevokedAndArchived(t, h.db, sr.id)
	assertMonthlyUsageIdempotent(t, h, inst.ID, prov, tpl)
	assertRetentionPurgesEphemeral(t, h, inst.ID, sr.id, attID, sr.name)
}

func TestController_DrainingWaitsForRunningJobAndRetriesDelete(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-retry", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-retry",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		MaxInstances:   3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}

	// 仍在执行非抢占 job 时进入 draining，控制器不应提前删除 VM。
	sr.retire("max_lifetime")
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.fake.Instances()) != 1 {
		t.Fatalf("仍有运行中 job 时不应销毁 draining 实例，当前远端实例数=%d", len(h.fake.Instances()))
	}

	// job 完成后遇到一次云端删除失败：实例保持 deleting 并记录错误，下一轮重试成功并结算。
	sr.completeSuccess(jobs[0].Ref)
	h.fake.SetFailDelete(&cloud.CloudError{Kind: cloud.ErrTransient, Message: "临时网络故障"})
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil || inst.State != InstanceDeleting || inst.LastError == "" {
		t.Fatalf("删除失败后应保留 deleting 并记录 last_error：%+v err=%v", inst, err)
	}

	h.fake.SetFailDelete(nil)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceTerminated || !inst.BilledReported {
		t.Fatalf("重试删除后应完成终态结算：%+v err=%v", inst, err)
	}
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("远端实例应已删除，残留 %+v", h.fake.Instances())
	}

	// 从未在云端创建的 creating 实例超时后应直接终态结算，不调用 DeleteInstance。
	delBefore := h.fake.Counts().Delete
	stuck, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-never-created", Spot: true, HourlyCostUSD: 0.2, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE cloud_instances SET created_at = now() - interval '15 minutes' WHERE id=$1`, stuck.ID)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if h.fake.Counts().Delete != delBefore {
		t.Fatalf("无 zone/provider_ref 的 creating 实例不应调用 DeleteInstance：before=%d after=%d", delBefore, h.fake.Counts().Delete)
	}
	gotStuck, err := h.store.GetInstance(ctx, stuck.ID)
	if err != nil || gotStuck.State != InstanceTerminated || gotStuck.TerminationReason != "boot_timeout" || !gotStuck.BilledReported {
		t.Fatalf("超时 creating 实例状态异常：%+v err=%v", gotStuck, err)
	}
}

func TestController_FirstIdleAndPreemptionAccounting(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-spot", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-4c-spot",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		HourlyCostUSD:           0.18,
		MaxInstances:            4,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		MaxLifetimeSeconds:      21600,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	// 场景 1：白跑退役（first_idle，未执行任何 job）。
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	spec1 := h.fake.Created()[0].Spec
	sr1 := h.enrollSimulatedRunner(spec1, 4, 8, 1)
	sr1.retire("first_idle")
	h.Advance(5 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	inst1, err := h.store.GetInstanceByName(ctx, spec1.Name)
	if err != nil || inst1.State != InstanceTerminated || inst1.TerminationReason != "first_idle" || inst1.JobsExecuted != 0 {
		t.Fatalf("白跑实例终态异常：%+v err=%v", inst1, err)
	}

	// 场景 2：Spot 抢占（Complete 上报 infra.preempted 后即使 Retire 传 idle 也保留 preempted 并计入抢占次数）。
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	spec2 := h.fake.Created()[1].Spec
	sr2 := h.enrollSimulatedRunner(spec2, 4, 8, 1)
	jobs := sr2.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}
	sr2.completePreempted(jobs[0].Ref)
	sr2.retire("idle")
	h.Advance(2 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	inst2, err := h.store.GetInstanceByName(ctx, spec2.Name)
	if err != nil || inst2.State != InstanceTerminated || inst2.TerminationReason != "preempted" || inst2.JobsExecuted != 1 {
		t.Fatalf("抢占实例终态异常：%+v err=%v", inst2, err)
	}

	usage, err := h.store.ListMonthlyUsage(ctx, "")
	if err != nil || len(usage) != 1 {
		t.Fatalf("月度用量记录异常：%+v err=%v", usage, err)
	}
	if usage[0].TemplateName != tpl.Name || usage[0].Launches != 2 || usage[0].Preemptions != 1 || usage[0].JobsExecuted != 1 {
		t.Fatalf("白跑+抢占月度统计不符：%+v", usage[0])
	}
}

func TestController_MultiZoneStockoutFallbackAndCooldown(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-multi", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-fallback",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		Spot:           true,
		HourlyCostUSD:  0.20,
		MaxInstances:   4,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a","us-central1-b"]}`),
	})

	// 可用区 a 缺货时自动回退至可用区 b 成功创建。
	h.fake.SetStockoutZones("us-central1-a")
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := h.fake.Created(); len(got) != 1 || got[0].Result.Zone != "us-central1-b" {
		t.Fatalf("应回退到 us-central1-b 创建实例，实际 %+v", got)
	}

	// 所有可用区均缺货时：实例记为 failed，记录失败统计并触发冷却期，冷却期内不再重复请求云端。
	h.fake.SetStockoutZones("us-central1-a", "us-central1-b")
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotTpl, err := h.store.GetTemplate(ctx, tpl.ID)
	if err != nil || gotTpl.CooldownUntil == nil || gotTpl.LastError == "" {
		t.Fatalf("全区缺货后模板应进入冷却期并记录 last_error：tpl=%+v err=%v", gotTpl, err)
	}
	countsAfterFail := h.fake.Counts().Create

	// 冷却期内再次协调，不应继续调用 CreateInstance。
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if h.fake.Counts().Create != countsAfterFail {
		t.Fatalf("冷却期内不应重试 CreateInstance：before=%d after=%d", countsAfterFail, h.fake.Counts().Create)
	}

	usage, err := h.store.ListMonthlyUsage(ctx, "")
	if err != nil || len(usage) != 1 || usage[0].Launches != 1 || usage[0].Failures != 1 {
		t.Fatalf("全区缺货失败应计入月度失败统计：%+v err=%v", usage, err)
	}

	// 冷却期结束后恢复库存，再次协调应成功创建并清空冷却和错误。
	h.fake.SetStockoutZones()
	h.Advance(3 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.fake.Created()) != 2 {
		t.Fatalf("冷却期满并恢复库存后应成功创建第 2 台实例，实际 %d", len(h.fake.Created()))
	}
	gotTpl, err = h.store.GetTemplate(ctx, tpl.ID)
	if err != nil || gotTpl.CooldownUntil != nil || gotTpl.LastError != "" {
		t.Fatalf("恢复创建成功后应清空冷却期与 last_error：%+v err=%v", gotTpl, err)
	}
}

func TestController_SwitchesOffStillReclaimExistingVMs(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-toggle", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:         prov.ID,
		Name:               "linux-toggle",
		ScaleMode:          ScaleModeAuto,
		Platforms:          []string{"linux/amd64"},
		Executors:          []string{"oci"},
		CPU:                4,
		MemoryBytes:        8 * testGiB,
		MaxJobs:            1,
		Spot:               true,
		HourlyCostUSD:      0.20,
		MaxInstances:       5,
		IdleTimeoutSeconds: 600,
		MaxLifetimeSeconds: 1800,
		ProviderConfig:     json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	// 准备 4 台需要回收的实例：draining、boot_timeout、max_lifetime、offline>15m。
	seedVM := func(name string, state InstanceState) *CloudInstance {
		inst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
			ProviderID: prov.ID, TemplateID: tpl.ID, Name: name, Spot: true, HourlyCostUSD: 0.2, TriggerReason: TriggerMissing,
		})
		if err != nil {
			t.Fatal(err)
		}
		h.fake.SeedInstance(cloud.RemoteInstance{Name: name, Zone: "us-central1-a"})
		if err := h.store.MarkInstanceBooting(ctx, inst.ID, "us-central1-a", "fake://gcp/zones/us-central1-a/instances/"+name); err != nil {
			t.Fatal(err)
		}
		switch state {
		case InstanceDraining:
			if err := h.store.DrainInstanceAndRunner(ctx, inst.ID, "idle"); err != nil {
				t.Fatal(err)
			}
		case InstanceOnline:
			var runnerID int64
			if err := h.db.QueryRow(ctx, `INSERT INTO runners (name, kind, public_key, state, last_seen_at)
				VALUES ($1, 'ci', '\x01', 'active', now()) RETURNING id`, name).Scan(&runnerID); err != nil {
				t.Fatal(err)
			}
			h.exec(`INSERT INTO ci_runners (runner_id, ephemeral, spot, cloud_instance_id) VALUES ($1, true, true, $2)`, runnerID, inst.ID)
			h.exec(`UPDATE cloud_instances SET state='online', runner_id=$2, booted_at=coalesce(booted_at, now()) WHERE id=$1`, inst.ID, runnerID)
		}
		return inst
	}

	drainingInst := seedVM("vm-draining", InstanceDraining)
	bootTimeoutInst := seedVM("vm-boot-timeout", InstanceBooting)
	maxLifeInst := seedVM("vm-max-life", InstanceOnline)
	offlineInst := seedVM("vm-offline", InstanceOnline)

	// 让 bootTimeoutInst 超时 15m、maxLifeInst 超出 max_lifetime(30m)、offlineInst 失联 20m。
	h.exec(`UPDATE cloud_instances SET created_at = now() - interval '15 minutes' WHERE id=$1`, bootTimeoutInst.ID)
	h.exec(`UPDATE cloud_instances SET created_at = now() - interval '40 minutes', booted_at = now() - interval '40 minutes' WHERE id=$1`, maxLifeInst.ID)
	h.exec(`UPDATE runners SET last_seen_at = now() - interval '20 minutes' WHERE name='vm-offline'`)

	// 全局开关关闭 + 存在排队任务：绝不扩容，但 4 台实例全部回收销毁。
	if err := h.store.SetGlobalEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.fake.Created()) != 0 {
		t.Fatalf("全局开关关闭时不应创建新实例，实际 %d", len(h.fake.Created()))
	}
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("全局开关关闭时仍应销毁全部过期/draining 实例，残留 %+v", h.fake.Instances())
	}
	for id, wantReason := range map[int64]string{
		drainingInst.ID:    "idle",
		bootTimeoutInst.ID: "boot_timeout",
		maxLifeInst.ID:     "max_lifetime",
		offlineInst.ID:     "idle",
	} {
		got, err := h.store.GetInstance(ctx, id)
		if err != nil || got.State != InstanceTerminated || got.TerminationReason != wantReason {
			t.Fatalf("实例 %d 终态异常：got=%+v wantReason=%q err=%v", id, got, wantReason, err)
		}
	}

	// 全局开关开启但 Provider 停用：仍不扩容，且能继续销毁该 Provider 下的 draining 实例。
	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetProviderEnabled(ctx, prov.ID, false); err != nil {
		t.Fatal(err)
	}
	disabledProvInst := seedVM("vm-disabled-prov", InstanceDraining)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.fake.Created()) != 0 {
		t.Fatalf("Provider 停用时不应创建新实例，实际 %d", len(h.fake.Created()))
	}
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("Provider 停用时仍应销毁既有 draining 实例，残留 %+v", h.fake.Instances())
	}
	got, err := h.store.GetInstance(ctx, disabledProvInst.ID)
	if err != nil || got.State != InstanceTerminated {
		t.Fatalf("停用 Provider 的实例应已销毁：%+v err=%v", got, err)
	}
}

func TestController_OrphanReconciliationAndGrace(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-orphan", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-orphan",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		MaxInstances:   4,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	// 活跃在册实例：不应被孤儿对账删除。
	tracked, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-tracked", Spot: true, HourlyCostUSD: 0.2, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkInstanceBooting(ctx, tracked.ID, "us-central1-a", "fake://gcp/zones/us-central1-a/instances/vm-tracked"); err != nil {
		t.Fatal(err)
	}

	now := h.Now()
	h.fake.SeedInstances(
		cloud.RemoteInstance{Name: "vm-tracked", Zone: "us-central1-a", CreatedAt: now.Add(-10 * time.Minute)},
		cloud.RemoteInstance{Name: "vm-orphan-fresh", Zone: "us-central1-a", CreatedAt: now.Add(-30 * time.Second)},
		cloud.RemoteInstance{Name: "vm-orphan-stale", Zone: "us-central1-a", CreatedAt: now.Add(-5 * time.Minute)},
		cloud.RemoteInstance{
			Name:      "vm-other-cluster",
			Zone:      "us-central1-a",
			CreatedAt: now.Add(-10 * time.Minute),
			Labels:    map[string]string{"managed-by": "kiln", "kiln-cluster": "other"},
		},
	)

	if err := h.ctrl.ReconcileOrphansOnce(ctx); err != nil {
		t.Fatal(err)
	}
	remaining := map[string]bool{}
	for _, inst := range h.fake.Instances() {
		remaining[inst.Name] = true
	}
	if remaining["vm-orphan-stale"] {
		t.Fatal("超过宽限期的孤儿 VM 应被清理")
	}
	for _, keep := range []string{"vm-tracked", "vm-orphan-fresh", "vm-other-cluster"} {
		if !remaining[keep] {
			t.Errorf("实例 %s 不应被清理，当前存活 %+v", keep, remaining)
		}
	}

	// 推进时钟超过 OrphanInterval（5m）和 OrphanGrace（2m），通过 ReconcileOnce 周期对账清理先前的新生孤儿。
	h.Advance(6 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	remaining = map[string]bool{}
	for _, inst := range h.fake.Instances() {
		remaining[inst.Name] = true
	}
	if remaining["vm-orphan-fresh"] {
		t.Fatal("宽限期过后周期对账应清理孤儿 VM vm-orphan-fresh")
	}
	if !remaining["vm-tracked"] || !remaining["vm-other-cluster"] {
		t.Fatalf("在册实例与其他集群实例应继续保留，当前 %+v", remaining)
	}
}

func TestController_AdvisoryLockAndRunLoop(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t, func(cfg *ControllerConfig) {
		cfg.Interval = time.Hour
	})
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-lock", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-lock",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		MaxInstances:   2,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	// 另一连接持有同名 advisory lock 时，ReconcileOnce 应直接跳过且不报错。
	conn, err := h.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	unlock, locked, err := store.TryAdvisoryLock(ctx, conn, autoscaleLockKey)
	if err != nil || !locked {
		t.Fatalf("测试获取 advisory lock 失败：locked=%v err=%v", locked, err)
	}
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("锁被占用时 ReconcileOnce 不应报错：%v", err)
	}
	if len(h.fake.Created()) != 0 {
		t.Fatal("锁被占用时不应执行扩容")
	}
	if err := unlock(ctx); err != nil {
		t.Fatal(err)
	}

	// 启动事件驱动 Run 循环，由 hub.All() 唤醒并完成扩容，ctx 取消后干净退出。
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ctrl.Run(runCtx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for len(h.fake.Created()) == 0 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("Run 循环未在 5 秒内完成扩容")
		}
		h.hub.All()
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 取消后 Run 未退出")
	}
}

func TestController_MaxLifetimeDrainsRunningJobBeforeDelete(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-maxlife", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:         prov.ID,
		Name:               "linux-maxlife",
		ScaleMode:          ScaleModeAuto,
		Platforms:          []string{"linux/amd64"},
		Executors:          []string{"oci"},
		CPU:                4,
		MemoryBytes:        8 * testGiB,
		MaxJobs:            1,
		MaxInstances:       2,
		MaxLifetimeSeconds: 1800,
		ProviderConfig:     json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}

	// 运行中达到 max_lifetime：应先转 draining 并通知 Runner 排空，绝不能直接销毁运行中 VM。
	h.exec(`UPDATE cloud_instances SET created_at = now() - interval '40 minutes', booted_at = now() - interval '40 minutes' WHERE name=$1`, spec.Name)
	woke := h.hub.JobsChanged()
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-woke:
	default:
		t.Fatal("max_lifetime 触发排空时应调用 hub.All 唤醒 Acquire")
	}
	if len(h.fake.Instances()) != 1 {
		t.Fatalf("存在运行中任务时不应强杀 VM，当前远端实例数=%d", len(h.fake.Instances()))
	}
	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil || inst.State != InstanceDraining || inst.TerminationReason != "max_lifetime" {
		t.Fatalf("应先转为 draining/max_lifetime，实际 %+v err=%v", inst, err)
	}
	var drain bool
	if err := h.db.QueryRow(ctx, `SELECT drain FROM runners WHERE id=$1`, sr.id).Scan(&drain); err != nil || !drain {
		t.Fatalf("排空时应同步置 runners.drain=true：drain=%v err=%v", drain, err)
	}

	// 下发 Terminate 指令后 Runner 完成任务并上报 Retire("idle")：不应覆盖原有 max_lifetime 原因。
	sr.completeSuccess(jobs[0].Ref)
	sr.retire("idle")
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("任务结束后应销毁排空完成的 VM，残留 %+v", h.fake.Instances())
	}
	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceTerminated || inst.TerminationReason != "max_lifetime" || !inst.BilledReported {
		t.Fatalf("排空销毁后应保留 max_lifetime 原因并完成结算：%+v err=%v", inst, err)
	}
}

func TestController_FailedAndTerminatedInvalidateEnrollToken(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-token", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-token",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		MaxInstances:   3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	// 场景 1：CreateInstance 返回瞬时错误 -> 实例置 failed 且绑定注册令牌立即作废，防止僵尸 VM 事后注册。
	h.fake.SetFailCreate(&cloud.CloudError{Kind: cloud.ErrTransient, Message: "请求超时"})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	recent, err := h.store.ListRecentInstances(ctx, 10)
	if err != nil || len(recent) != 1 || recent[0].State != InstanceFailed {
		t.Fatalf("应记录 1 条 failed 实例：%+v err=%v", recent, err)
	}
	var unusedCount int
	if err := h.db.QueryRow(ctx, `SELECT count(*) FROM enrollment_tokens WHERE cloud_instance_id=$1 AND used_at IS NULL`, recent[0].ID).Scan(&unusedCount); err != nil || unusedCount != 0 {
		t.Fatalf("failed 实例的绑定令牌应已作废，未用数=%d err=%v", unusedCount, err)
	}

	// 场景 2：boot_timeout 经 FinalizeTerminatedInstance 终止时同步作废绑定令牌，事后 Enroll 被拒绝。
	h.fake.SetFailCreate(nil)
	stuck, rawTok, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-timeout-tok", Spot: true, HourlyCostUSD: 0.2, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE cloud_instances SET created_at = now() - interval '15 minutes' WHERE id=$1`, stuck.ID)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.Enroll(ctx, connect.NewRequest(&runnerv1.EnrollRequest{
		Token: rawTok, Name: "vm-timeout-tok", PublicKey: pub,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("已终止实例的令牌应无法再 Enroll，实际 err=%v", err)
	}
}

func TestController_DelayedBackfillUsesTerminatedAtAndZeroForCreateFailed(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-bill", true, 5)
	tplTerm := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-term-bill",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		Spot:           true,
		HourlyCostUSD:  0.36,
		MaxInstances:   3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	tplFail := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-fail-bill",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		Spot:           true,
		HourlyCostUSD:  0.36,
		MaxInstances:   3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	t0 := h.Now()
	termAt := t0.Add(10 * time.Minute)
	failAt := t0.Add(2 * time.Minute)
	h.exec(`INSERT INTO cloud_instances (provider_id, template_id, name, state, spot, hourly_cost_usd, created_at, booted_at, terminated_at, billed_reported)
		VALUES ($1,$2,'inst-delayed-term','terminated',true,0.36,$3,$3,$4,false)`, prov.ID, tplTerm.ID, t0, termAt)
	h.exec(`INSERT INTO cloud_instances (provider_id, template_id, name, state, spot, hourly_cost_usd, termination_reason, created_at, terminated_at, billed_reported)
		VALUES ($1,$2,'inst-delayed-fail','failed',true,0.36,'create_failed',$3,$4,false)`, prov.ID, tplFail.ID, t0, failAt)

	// 时钟远晚于 terminated_at（5 小时后补账）：必须按 terminated_at - created_at 计费，且未上线 failed 实例时长费用为 0。
	h.Advance(5 * time.Hour)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	usage, err := h.store.ListMonthlyUsage(ctx, "")
	if err != nil || len(usage) != 2 {
		t.Fatalf("应产出 2 条月度用量记录：%+v err=%v", usage, err)
	}
	byTpl := map[string]MonthlyUsage{}
	for _, u := range usage {
		byTpl[u.TemplateName] = u
	}
	if u := byTpl[tplTerm.Name]; u.RuntimeSeconds != 600 || u.EstimatedCostUSD < 0.059 || u.EstimatedCostUSD > 0.061 {
		t.Fatalf("延迟补账应按 terminated_at 计算 600s / $0.06，实际 %+v", u)
	}
	if u := byTpl[tplFail.Name]; u.Failures != 1 || u.RuntimeSeconds != 0 || u.EstimatedCostUSD != 0 {
		t.Fatalf("未上线 create_failed 实例时长与费用必须为 0，实际 %+v", u)
	}
}

func TestController_OnlinePreemptedWithoutRetireReclaimsImmediately(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-preempt", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-preempt-2j",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        2,
		Spot:           true,
		HourlyCostUSD:  0.20,
		MaxInstances:   2,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 2, 4, false)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 2, 4, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 2)

	req := connect.NewRequest(&runnerv1.AcquireRequest{State: sr.state, MaxJobs: 2, RequestId: "acq-two"})
	req.Header().Set("Authorization", "Bearer "+sr.token)
	resp, err := h.client.Acquire(ctx, req)
	if err != nil || len(resp.Msg.Jobs) != 2 {
		t.Fatalf("应领到 2 个并发 job：len=%d err=%v", len(resp.Msg.Jobs), err)
	}

	hasRemote := func(name string) bool {
		for _, inst := range h.fake.Instances() {
			if inst.Name == name {
				return true
			}
		}
		return false
	}

	// 第 1 个 job 上报 infra.preempted，第 2 个仍在刷盘：Runner 置 drain 且不提前销毁。
	sr.completePreempted(resp.Msg.Jobs[0].Ref)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !hasRemote(spec.Name) {
		t.Fatalf("仍有第 2 个运行中 job 时不应销毁 online 实例 %s", spec.Name)
	}

	// 第 2 个 job 也完成上报 infra.preempted，但 VM 断电未能调用 Retire：控制器应立即回收（无需等 15 分钟）。
	sr.completePreempted(resp.Msg.Jobs[1].Ref)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if hasRemote(spec.Name) {
		t.Fatalf("所有任务结束后 online+preempted 实例 %s 应立即销毁", spec.Name)
	}
	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil || inst.State != InstanceTerminated || inst.TerminationReason != "preempted" || inst.JobsExecuted != 2 {
		t.Fatalf("抢占回收终态异常：%+v err=%v", inst, err)
	}
	usage, err := h.store.ListMonthlyUsage(ctx, "")
	if err != nil || len(usage) != 1 || usage[0].Preemptions != 1 || usage[0].JobsExecuted != 2 {
		t.Fatalf("抢占统计异常：%+v err=%v", usage, err)
	}
}

func TestStore_MarkInstanceDeletingProtectsExistingReason(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ctx := t.Context()
	p, tpl := mustCreateProviderAndTemplate(t, s)

	inst, _, _, err := s.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: p.ID, TemplateID: tpl.ID, Name: "inst-reason-guard", Spot: true, HourlyCostUSD: 0.2, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceBooting(ctx, inst.ID, "us-central1-a", "ref"); err != nil {
		t.Fatal(err)
	}
	if err := s.DrainInstanceAndRunner(ctx, inst.ID, "max_lifetime"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceDeleting(ctx, inst.ID, "idle"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetInstance(ctx, inst.ID)
	if err != nil || got.TerminationReason != "max_lifetime" {
		t.Fatalf("MarkInstanceDeleting 不应以 idle 覆盖已有 max_lifetime：%+v err=%v", got, err)
	}
	if err := s.MarkInstanceDeleting(ctx, inst.ID, "preempted"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkInstanceDeleting(ctx, inst.ID, "idle"); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetInstance(ctx, inst.ID)
	if err != nil || got.TerminationReason != "preempted" {
		t.Fatalf("MarkInstanceDeleting 应保护 preempted 不被后续原因覆盖：%+v err=%v", got, err)
	}
}

func TestController_WIFProviderOrphanReconciliation(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov, err := h.store.CreateProvider(ctx, ProviderInput{
		Name:            "gcp-wif-orphan",
		Kind:            "gcp",
		Enabled:         true,
		MaxInstances:    5,
		Config:          json.RawMessage(`{"project_id":"wif-proj","auth_mode":"wif_oidc","cluster_tag":"wif-ci"}`),
		CredentialsHint: "wif:ctl@wif-proj.iam.gserviceaccount.com (sub:kiln:cloud:gcp:gcp-wif-orphan)",
	})
	if err != nil {
		t.Fatal(err)
	}
	if prov.HasCredentials {
		t.Fatal("WIF 云账号 HasCredentials 应为 false")
	}

	h.fake.SeedInstance(cloud.RemoteInstance{
		Name:      "vm-wif-orphan",
		Zone:      "us-central1-a",
		CreatedAt: h.Now().Add(-5 * time.Minute),
		Labels:    map[string]string{"managed-by": "kiln", "kiln-cluster": "wif-ci"},
	})

	if err := h.ctrl.ReconcileOrphansOnce(ctx); err != nil {
		t.Fatalf("WIF 孤儿对账失败：%v", err)
	}
	if got := h.fake.Instances(); len(got) != 0 {
		t.Fatalf("HasCredentials=false 的 WIF 云账号孤儿 VM 必须被清理，残留 %+v", got)
	}
}

func TestController_SingleConnectionPool(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)

	cfg := h.db.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	singleDB := store.New(pool)
	singleStore := NewStore(singleDB, testMasterKey(11))
	ctrl := NewController(ControllerConfig{
		Interval:           30 * time.Second,
		OrphanInterval:     5 * time.Minute,
		BootTimeout:        12 * time.Minute,
		StockoutCooldown:   2 * time.Minute,
		GlobalMaxInstances: 10,
		PublicURL:          "https://ci.example.com",
		ClusterTag:         "kiln",
		OrphanGrace:        2 * time.Minute,
		Now:                h.Now,
	}, ControllerDeps{
		DB:       singleDB,
		Store:    singleStore,
		Registry: cloud.NewRegistry(h.driver),
		Hub:      h.hub,
		Log:      slog.New(slog.DiscardHandler),
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	if err := singleStore.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov, err := singleStore.CreateProvider(ctx, ProviderInput{
		Name: "gcp-single-conn", Kind: "gcp", Enabled: true, MaxInstances: 5,
		Config: json.RawMessage(`{"cluster_tag":"kiln"}`), Credentials: []byte(`{"type":"service_account"}`), CredentialsHint: "hint",
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := singleStore.CreateTemplate(ctx, TemplateInput{
		ProviderID: prov.ID, Name: "linux-single", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1, Spot: true, MaxInstances: 3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 准备：1 台超时待回收实例 + 1 台云端孤儿 + 1 个排队待扩容 job，验证单连接池下 ReconcileOnce 不死锁。
	stale, _, _, err := singleStore.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-stale-single", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := singleDB.Exec(ctx, `UPDATE cloud_instances SET created_at = now() - interval '20 minutes' WHERE id=$1`, stale.ID); err != nil {
		t.Fatal(err)
	}
	h.fake.SeedInstance(cloud.RemoteInstance{
		Name: "vm-orphan-single", Zone: "us-central1-a", CreatedAt: h.Now().Add(-10 * time.Minute),
	})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.Advance(6 * time.Minute)

	if err := ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("MaxConns=1 下 ReconcileOnce 失败或死锁：%v", err)
	}
	if len(h.fake.Created()) != 1 {
		t.Fatalf("单连接池下应成功扩容 1 台实例，实际 %d", len(h.fake.Created()))
	}
	for _, rem := range h.fake.Instances() {
		if rem.Name == "vm-orphan-single" {
			t.Fatal("单连接池下孤儿实例应已被清理")
		}
	}
	gotStale, err := singleStore.GetInstance(ctx, stale.ID)
	if err != nil || gotStale.State != InstanceTerminated {
		t.Fatalf("单连接池下超时实例应已回收：%+v err=%v", gotStale, err)
	}
}

func TestController_ConsecutiveFailureBackoffAndTransientAdoption(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-backoff", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-backoff",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		Spot:           true,
		MaxInstances:   4,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	// 1. openProvider 失败必须写入冷却，避免每轮重试风暴。
	h.driver.SetFailOpen(errors.New("oidc unavailable"))
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotTpl, err := h.store.GetTemplate(ctx, tpl.ID)
	if err != nil || gotTpl.CooldownUntil == nil || gotTpl.CooldownUntil.Sub(h.Now()) < 4*time.Minute {
		t.Fatalf("openProvider 失败应设置约 5m 冷却，实际 %+v err=%v", gotTpl, err)
	}
	h.driver.SetFailOpen(nil)
	h.Advance(6 * time.Minute)

	// 2. ErrAuth 连续失败指数退避（第 2 次 10m，第 3 次封顶 15m），冷却期内不发 CreateInstance。
	h.fake.SetFailCreate(&cloud.CloudError{Kind: cloud.ErrAuth, Message: "permission denied"})
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotTpl, _ = h.store.GetTemplate(ctx, tpl.ID)
	if gotTpl.CooldownUntil == nil || gotTpl.CooldownUntil.Sub(h.Now()) < 9*time.Minute {
		t.Fatalf("第 2 次连续失败应指数退避到 10m，实际 %v", gotTpl.CooldownUntil)
	}
	before := h.fake.Counts().Create
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if h.fake.Counts().Create != before {
		t.Fatalf("冷却期内不应重试 CreateInstance：before=%d after=%d", before, h.fake.Counts().Create)
	}

	h.Advance(11 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotTpl, _ = h.store.GetTemplate(ctx, tpl.ID)
	if gotTpl.CooldownUntil == nil || gotTpl.CooldownUntil.Sub(h.Now()) != maxTemplateCooldown {
		t.Fatalf("连续失败冷却应封顶 %s，实际 %v（now=%s）", maxTemplateCooldown, gotTpl.CooldownUntil, h.Now())
	}

	// 3. 恢复后成功创建：清空退避与冷却。
	h.fake.SetFailCreate(nil)
	h.Advance(16 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotTpl, _ = h.store.GetTemplate(ctx, tpl.ID)
	if gotTpl.CooldownUntil != nil || gotTpl.LastError != "" || len(h.fake.Created()) != 1 {
		t.Fatalf("成功后应清空冷却与错误：tpl=%+v created=%d", gotTpl, len(h.fake.Created()))
	}

	// 4. ErrTransient 响应丢失但远端 VM 已实际创建：通过 ListInstances 复查接管而非盲目重开。
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.fake.SetFailCreate(&cloud.CloudError{Kind: cloud.ErrTransient, Message: "connection reset"})
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotTpl, _ = h.store.GetTemplate(ctx, tpl.ID)
	if gotTpl.CooldownUntil == nil || gotTpl.CooldownUntil.Sub(h.Now()) != defaultTransientCooldown {
		t.Fatalf("成功重置后的首次 ErrTransient 应回落至 1m 退避，实际 %v", gotTpl.CooldownUntil)
	}
}

func TestController_TransientLostResponseAdoptsExistingRemote(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	adoptDrv := &lostResponseDriver{base: h.driver.Provider()}
	h.ctrl = NewController(ControllerConfig{
		Interval:           30 * time.Second,
		OrphanInterval:     5 * time.Minute,
		BootTimeout:        12 * time.Minute,
		StockoutCooldown:   2 * time.Minute,
		GlobalMaxInstances: 10,
		PublicURL:          "https://ci.example.com",
		ClusterTag:         "kiln",
		OrphanGrace:        2 * time.Minute,
		Now:                h.Now,
	}, ControllerDeps{
		DB:       h.db,
		Store:    h.store,
		Registry: cloud.NewRegistry(adoptDrv),
		Hub:      h.hub,
		Log:      slog.New(slog.DiscardHandler),
	})

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-lost-resp", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "linux-adopt",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"linux/amd64"},
		Executors:      []string{"oci"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		Spot:           true,
		MaxInstances:   3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	active, err := h.store.ListActiveInstances(ctx)
	if err != nil || len(active) != 1 || active[0].State != InstanceBooting || active[0].Zone != "us-central1-a" {
		t.Fatalf("响应丢失但远端已创建时应复查并接管为 booting，实际 %+v err=%v", active, err)
	}
}

type lostResponseDriver struct {
	base *fakecloud.Provider
}

func (d *lostResponseDriver) Kind() cloud.Kind { return cloud.KindGCP }

func (d *lostResponseDriver) ValidateProviderConfig(_, _ []byte) (string, error) { return "hint", nil }
func (d *lostResponseDriver) ValidateTemplateConfig(_ []byte) error              { return nil }
func (d *lostResponseDriver) Open(_, _ []byte) (cloud.Provider, error)           { return d, nil }
func (d *lostResponseDriver) TestConnection(ctx context.Context) error {
	return d.base.TestConnection(ctx)
}

func (d *lostResponseDriver) DeleteInstance(ctx context.Context, spec cloud.DeleteSpec) error {
	return d.base.DeleteInstance(ctx, spec)
}

func (d *lostResponseDriver) ListInstances(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteInstance, error) {
	return d.base.ListInstances(ctx, filter)
}

func (d *lostResponseDriver) CreateInstance(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
	_, err := d.base.CreateInstance(ctx, spec)
	if err != nil {
		return cloud.CreateResult{}, err
	}
	return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "response EOF after create"}
}

func TestController_EnrollTokenTTLMatchesBootTimeout(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t, func(c *ControllerConfig) {
		c.BootTimeout = 20 * time.Minute
	})
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-ttl", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:     prov.ID,
		Name:           "win-slow-boot",
		ScaleMode:      ScaleModeAuto,
		Platforms:      []string{"windows/amd64"},
		Executors:      []string{"host"},
		CPU:            4,
		MemoryBytes:    8 * testGiB,
		MaxJobs:        1,
		Spot:           true,
		MaxInstances:   2,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	h.addPendingJob("windows/amd64", workflow.ExecutorHost, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}

	var exp time.Time
	if err := h.db.QueryRow(ctx, `SELECT expires_at FROM enrollment_tokens ORDER BY id DESC LIMIT 1`).Scan(&exp); err != nil {
		t.Fatal(err)
	}
	remain := time.Until(exp)
	if remain < 22*time.Minute {
		t.Fatalf("注册令牌有效期应 >= BootTimeout(20m)+3m，实际剩余 %s", remain)
	}
}

func TestController_FirstIdleOfflineFallbackReclaim(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-first-idle", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-short-first-idle",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		MaxInstances:            4,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 60,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	seedOnline := func(name string, jobsExecuted int, silentAgo string) *CloudInstance {
		inst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
			ProviderID: prov.ID, TemplateID: tpl.ID, Name: name, Spot: true, TriggerReason: TriggerMissing,
		})
		if err != nil {
			t.Fatal(err)
		}
		h.fake.SeedInstance(cloud.RemoteInstance{Name: name, Zone: "us-central1-a"})
		if err := h.store.MarkInstanceBooting(ctx, inst.ID, "us-central1-a", "fake://gcp/zones/us-central1-a/instances/"+name); err != nil {
			t.Fatal(err)
		}
		var runnerID int64
		if err := h.db.QueryRow(ctx, `INSERT INTO runners (name, kind, public_key, state, last_seen_at)
			VALUES ($1, 'ci', '\x01', 'active', now() - $2::interval) RETURNING id`, name, silentAgo).Scan(&runnerID); err != nil {
			t.Fatal(err)
		}
		h.exec(`INSERT INTO ci_runners (runner_id, ephemeral, spot, cloud_instance_id) VALUES ($1, true, true, $2)`, runnerID, inst.ID)
		h.exec(`UPDATE cloud_instances SET state='online', runner_id=$2, jobs_executed=$3, booted_at=now() - $4::interval WHERE id=$1`,
			inst.ID, runnerID, jobsExecuted, silentAgo)
		return inst
	}

	// first_idle=60s -> 兜底上限 max(60s+2m, 5m) = 5m：未接单且失联 6m 应回收（不必干等 15m）；
	// 已执行过 job 且失联 6m 走 idle_timeout 兜底（15m），不应提前回收。
	firstIdleStale := seedOnline("vm-first-idle-stale", 0, "6 minutes")
	afterJobAlive := seedOnline("vm-after-job-alive", 1, "6 minutes")

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotFirst, err := h.store.GetInstance(ctx, firstIdleStale.ID)
	if err != nil || gotFirst.State != InstanceTerminated {
		t.Fatalf("未接单失联 6m 应按 first_idle_timeout_seconds 兜底回收，实际 %+v err=%v", gotFirst, err)
	}
	gotAfter, err := h.store.GetInstance(ctx, afterJobAlive.ID)
	if err != nil || gotAfter.State != InstanceOnline {
		t.Fatalf("已执行过 job 且仅失联 6m 不应被提前回收，实际 %+v err=%v", gotAfter, err)
	}
}
