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
	"slices"
	"strings"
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
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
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

const testGCPDiskType = "pd-balanced"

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
	return h.addJobWithState(store.RunActive, store.JobPending, platform, exec, cpu, memGiB, effects)
}

func (h *controllerHarness) addJobWithState(runState store.RunState, jobState store.JobState, platform string, exec workflow.ExecutorKind, cpu float64, memGiB int64, effects bool) int64 {
	h.t.Helper()
	n := h.seq.Add(1)
	repoID := 2000 + n
	h.exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency)
		VALUES ($1, 1, 1, 'org', $2, 'https://example.com/r.git', 8)`, repoID, fmt.Sprintf("repo-%d", n))
	var runID int64
	if err := h.db.QueryRow(h.t.Context(), `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'deadbeef', 'webhook', $2, $3) RETURNING id`,
		repoID, fmt.Sprintf("run-%d", n), runState).Scan(&runID); err != nil {
		h.t.Fatal(err)
	}
	h.exec(`INSERT INTO run_reruns (run_id, rerun, state) VALUES ($1, 0, $2)`, runID, runState)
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
	) VALUES ('normal', $1, $2, $2, $2, $3, $4, $5, $6, $7, 1, now()) RETURNING id`,
		runID, fmt.Sprintf("job-%d", n), store.MustJSON(spec), platform, exec, effects, jobState).Scan(&jobID); err != nil {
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

func (r *simRunner) acquireResp() *runnerv1.AcquireResponse {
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
	return resp.Msg
}

func (r *simRunner) acquire() []*runnerv1.JobSpec {
	r.h.t.Helper()
	return r.acquireResp().Jobs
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

	// 全局开关开启但 Provider 停用：仍不扩容，且能继续销毁该 Provider 下的既有 draining 实例。
	disabledProvInst := seedVM("vm-disabled-prov", InstanceDraining)
	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetProviderEnabled(ctx, prov.ID, false); err != nil {
		t.Fatal(err)
	}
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
		FastIdleTimeoutSeconds:  0,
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

func (h *controllerHarness) addCacheDiskTemplate(provID int64, name string, maxInst int, sizeGB int, provCfg string) *CloudTemplate {
	h.t.Helper()
	return h.addTemplate(TemplateInput{
		ProviderID:              provID,
		Name:                    name,
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci", "host"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		HourlyCostUSD:           0.20,
		MaxInstances:            maxInst,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		MaxLifetimeSeconds:      21600,
		CacheDiskEnabled:        true,
		CacheDiskSizeGB:         sizeGB,
		ProviderConfig:          json.RawMessage(provCfg),
	})
}

func (h *controllerHarness) seedIdleCacheDisk(provID, tplID int64, name, zone string, sizeGB int, diskType string, lastUsedAt time.Time) *CloudCacheDisk {
	h.t.Helper()
	ctx := h.t.Context()
	ref := fmt.Sprintf("fake://gcp/zones/%s/disks/%s", zone, name)
	h.fake.SeedDisk(cloud.RemoteDisk{
		Name:        name,
		Zone:        zone,
		ProviderRef: ref,
		CreatedAt:   lastUsedAt,
	})
	var diskID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, arch_key, state, last_used_at, created_at
	) VALUES ($1,$2,$3,$4,$5,$6,$7,coalesce((SELECT platforms[1] FROM cloud_templates WHERE id=$2), ''),'idle',$8,$8) RETURNING id`,
		provID, tplID, name, zone, ref, sizeGB, diskType, lastUsedAt).Scan(&diskID); err != nil {
		h.t.Fatalf("预置 idle 缓存盘失败：%v", err)
	}
	disk, err := h.store.GetCacheDisk(ctx, diskID)
	if err != nil {
		h.t.Fatal(err)
	}
	return disk
}

func assertNewCacheDiskSpec(t *testing.T, cd *cloud.CacheDiskAttachment, wantSize int64, wantType string) {
	t.Helper()
	if cd == nil || cd.ProviderRef != "" {
		t.Fatalf("新建盘 CreateSpec.CacheDisk 应非空且 ProviderRef 为空：%+v", cd)
	}
	if !strings.HasPrefix(cd.Name, cacheDiskNamePrefix) || len(cd.Name) > maxInstanceNameLen {
		t.Fatalf("新建盘名称格式异常：%q", cd.Name)
	}
	if cd.DeviceName != cloud.DefaultCacheDiskDeviceName || cd.SizeGB != wantSize || cd.DiskType != wantType {
		t.Fatalf("新建盘规格异常：%+v", cd)
	}
}

func assertDiskAttachedTo(t *testing.T, disk *CloudCacheDisk, instID int64, zone, diskType string) {
	t.Helper()
	if disk.State != CacheDiskAttached || disk.Zone != zone || disk.ProviderRef == "" || disk.DiskType != diskType {
		t.Fatalf("盘挂载状态或引用异常：%+v", disk)
	}
	if disk.AttachedInstanceID == nil || *disk.AttachedInstanceID != instID {
		t.Fatalf("盘应绑定实例 %d：%+v", instID, disk)
	}
}

func assertReuseCacheDiskSpec(t *testing.T, spec cloud.CreateSpec, wantDisk *CloudCacheDisk) {
	t.Helper()
	if spec.CacheDisk == nil || spec.CacheDisk.Name != wantDisk.Name || spec.CacheDisk.ProviderRef != wantDisk.ProviderRef {
		t.Fatalf("第二次扩容应复用既有盘：spec=%+v", spec)
	}
	if spec.CacheDisk.Zone != wantDisk.Zone || !slices.Equal(spec.CandidateZones, []string{wantDisk.Zone}) {
		t.Fatalf("复用盘应锁定盘所在可用区：spec=%+v", spec)
	}
}

func TestController_CacheDiskAtomicCreateUnbindAndReuse(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-cache-reuse", true, 5)
	// 故意省略 disk_type，验证 GCP 历史配置自动回退为 pd-balanced。
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-cache-reuse", 3, 60, `{"zones":["us-central1-a"]}`)

	// 第 1 次扩容：无空闲盘 -> 原子新建盘并绑定挂载。
	job1 := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	created := h.fake.Created()
	if len(created) != 1 {
		t.Fatalf("应创建 1 台实例，实际 %d", len(created))
	}
	spec1 := created[0].Spec
	assertNewCacheDiskSpec(t, spec1.CacheDisk, 60, testGCPDiskType)

	inst1, err := h.store.GetInstanceByName(ctx, spec1.Name)
	if err != nil || inst1.State != InstanceBooting || inst1.CacheDiskID == nil || inst1.CacheDiskName != spec1.CacheDisk.Name {
		t.Fatalf("首次扩容实例状态异常：%+v err=%v", inst1, err)
	}
	disk, err := h.store.GetCacheDisk(ctx, *inst1.CacheDiskID)
	if err != nil {
		t.Fatal(err)
	}
	assertDiskAttachedTo(t, disk, inst1.ID, "us-central1-a", testGCPDiskType)

	// Runner 上线完成任务后空闲退役 -> 销毁 VM，盘保留并解绑回 idle。
	sr1 := h.enrollSimulatedRunner(spec1, 4, 8, 1)
	jobs := sr1.acquire()
	if len(jobs) != 1 || jobs[0].JobId != job1 {
		t.Fatalf("应领取 job1=%d，实际 %+v", job1, jobs)
	}
	sr1.completeSuccess(jobs[0].Ref)
	sr1.retire("idle")
	h.Advance(10 * time.Minute)
	mustReconcile(t, h)

	diskAfter1 := assertDiskStateAndFailures(t, h, disk.ID, CacheDiskIdle, 0)
	if diskAfter1.AttachedInstanceID != nil || !diskAfter1.LastUsedAt.Equal(h.Now()) {
		t.Fatalf("上线实例解绑应清空绑定并刷新 last_used_at=%s：%+v", h.Now(), diskAfter1)
	}
	if remoteDisks := h.fake.Disks(); len(remoteDisks) != 1 || len(remoteDisks[0].Users) != 0 {
		t.Fatalf("云端缓存盘应保留且无挂载用户：%+v", remoteDisks)
	}

	// 第 2 次扩容：复用同一块 idle 盘，不新建盘。
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	created = h.fake.Created()
	if len(created) != 2 {
		t.Fatalf("应累计创建 2 台实例，实际 %d", len(created))
	}
	spec2 := created[1].Spec
	assertReuseCacheDiskSpec(t, spec2, disk)
	inst2, err := h.store.GetInstanceByName(ctx, spec2.Name)
	if err != nil || inst2.State != InstanceBooting || inst2.CacheDiskID == nil || *inst2.CacheDiskID != disk.ID {
		t.Fatalf("第二次实例应绑定同一缓存盘：%+v err=%v", inst2, err)
	}
	if remoteDisks := h.fake.Disks(); len(remoteDisks) != 1 || len(remoteDisks[0].Users) != 1 {
		t.Fatalf("复用后云端应仍只有 1 块盘且挂在 VM2 上：%+v", remoteDisks)
	}
	allDisks, err := h.store.ListCacheDisks(ctx, true, 10)
	if err != nil || len(allDisks) != 1 || allDisks[0].State != CacheDiskAttached || allDisks[0].TemplateID != tpl.ID {
		t.Fatalf("数据库中应只有 1 块 attached 缓存盘：%+v err=%v", allDisks, err)
	}
}

func assertIdleDiskUnchanged(t *testing.T, h *controllerHarness, diskID int64, wantLastUsed time.Time) {
	t.Helper()
	got, err := h.store.GetCacheDisk(h.t.Context(), diskID)
	if err != nil || got.State != CacheDiskIdle || got.AttachedInstanceID != nil || got.CooldownUntil != nil {
		t.Fatalf("缺货回退后盘应保持 idle 且无冷却：%+v err=%v", got, err)
	}
	if !got.LastUsedAt.Equal(wantLastUsed) {
		t.Fatalf("缺货回退绝不能刷新 last_used_at：want=%s got=%s", wantLastUsed, got.LastUsedAt)
	}
}

func TestController_CacheDiskZoneStockoutFallbackSingleIntentNoFalseFailure(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-cache-zone-fallback", true, 5)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-multi-zone", 4, 80, `{"disk_type":"hyperdisk-balanced","zones":["us-central1-a","us-central1-b"]}`)

	oldUsed := h.Now().Add(-2 * time.Hour)
	diskA := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-zone-a-11111111", "us-central1-a", 80, "hyperdisk-balanced", oldUsed)

	// A 区 Spot 缺货：放回 idle（不刷 last_used_at），复用同一实例意图行在 B 区原子新建盘成功。
	h.fake.SetStockoutZones("us-central1-a")
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("跨区回退扩容失败：%v", err)
	}
	assertIdleDiskUnchanged(t, h, diskA.ID, oldUsed)

	recentInsts, err := h.store.ListRecentInstances(ctx, 10)
	if err != nil || len(recentInsts) != 1 {
		t.Fatalf("跨区回退应复用同一实例意图行，不应制造假失败行：%+v err=%v", recentInsts, err)
	}
	inst := recentInsts[0]
	if inst.State != InstanceBooting || inst.Zone != "us-central1-b" || inst.CacheDiskID == nil || *inst.CacheDiskID == diskA.ID {
		t.Fatalf("实例应在 B 区启动并挂载新建盘：%+v", inst)
	}
	diskB, err := h.store.GetCacheDisk(ctx, *inst.CacheDiskID)
	if err != nil {
		t.Fatal(err)
	}
	assertDiskAttachedTo(t, diskB, inst.ID, "us-central1-b", "hyperdisk-balanced")
	if usage, err := h.store.ListMonthlyUsage(ctx, ""); err != nil || len(usage) != 0 {
		t.Fatalf("跨区回退成功不应产生月度 failures：%+v err=%v", usage, err)
	}
	if gotTpl, err := h.store.GetTemplate(ctx, tpl.ID); err != nil || gotTpl.CooldownUntil != nil || gotTpl.LastError != "" {
		t.Fatalf("跨区回退成功不应触发模板冷却：%+v err=%v", gotTpl, err)
	}

	// 全区缺货：两个区均缺货时释放已选盘、实例记 failed、计入 1 次失败并触发模板冷却。
	h.fake.SetStockoutZones("us-central1-a", "us-central1-b")
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if usage, err := h.store.ListMonthlyUsage(ctx, ""); err != nil || len(usage) != 1 || usage[0].Failures != 1 {
		t.Fatalf("全区缺货应计入 1 次月度失败：%+v err=%v", usage, err)
	}
	if gotTpl, err := h.store.GetTemplate(ctx, tpl.ID); err != nil || gotTpl.CooldownUntil == nil {
		t.Fatalf("全区缺货后模板应进入冷却期：%+v err=%v", gotTpl, err)
	}
	assertIdleDiskUnchanged(t, h, diskA.ID, oldUsed)
}

func TestController_CacheDiskInUseCooldownAndNotFoundFallback(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-cache-races", true, 5)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-races", 5, 60, `{"zones":["us-central1-a"]}`)

	// 场景 1：ErrDiskInUse -> 放回 idle + 15s 短冷却、不惩罚模板冷却，换 request_id 无缝建新盘成功。
	oldUsed := h.Now().Add(-time.Hour)
	busyDisk := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-busy-11111111", "us-central1-a", 60, testGCPDiskType, oldUsed)
	h.fake.SetBusyDisks(busyDisk.Name)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ErrDiskInUse 回退扩容失败：%v", err)
	}
	gotBusy, err := h.store.GetCacheDisk(ctx, busyDisk.ID)
	if err != nil || gotBusy.State != CacheDiskIdle || gotBusy.CooldownUntil == nil || !gotBusy.CooldownUntil.Equal(h.Now().Add(diskInUseCooldown)) {
		t.Fatalf("占用盘应放回 idle 并设置 15s 短冷却：%+v err=%v", gotBusy, err)
	}
	if !gotBusy.LastUsedAt.Equal(oldUsed) {
		t.Fatalf("ErrDiskInUse 回退不应刷新 last_used_at：want=%s got=%s", oldUsed, gotBusy.LastUsedAt)
	}
	gotTpl, err := h.store.GetTemplate(ctx, tpl.ID)
	if err != nil || gotTpl.CooldownUntil != nil {
		t.Fatalf("ErrDiskInUse 不应让模板进入冷却期：%+v err=%v", gotTpl, err)
	}
	recent, err := h.store.ListRecentInstances(ctx, 10)
	if err != nil || len(recent) != 1 || recent[0].State != InstanceBooting || recent[0].CacheDiskID == nil || *recent[0].CacheDiskID == busyDisk.ID {
		t.Fatalf("应复用唯一实例行并无缝建新盘成功：%+v err=%v", recent, err)
	}

	// 场景 2：云端盘被手工删除（ErrNotFound）-> 原子标 deleted 并无缝建新盘成功。
	goneDisk := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-gone-22222222", "us-central1-a", 60, testGCPDiskType, h.Now())
	h.fake.RemoveDisk(goneDisk.Name)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ErrNotFound 回退扩容失败：%v", err)
	}
	gotGone, err := h.store.GetCacheDisk(ctx, goneDisk.ID)
	if err != nil || gotGone.State != CacheDiskDeleted || gotGone.AttachedInstanceID != nil || gotGone.DeletedAt == nil {
		t.Fatalf("云端 404 的盘应立即标为 deleted 终态：%+v err=%v", gotGone, err)
	}
	gotTpl, _ = h.store.GetTemplate(ctx, tpl.ID)
	if gotTpl.CooldownUntil != nil {
		t.Fatalf("ErrNotFound 回退建新盘成功不应触发模板冷却：%+v", gotTpl)
	}
	if len(h.fake.Created()) != 2 {
		t.Fatalf("两次回退均应成功创建实例，实际 %d", len(h.fake.Created()))
	}

	// 场景 3：连续多块盘全部 ErrDiskInUse 耗尽重试上限 -> 实例失败但绝不惩罚模板冷却。
	tplExhaust := h.addCacheDiskTemplate(prov.ID, "linux-busy-exhaust", 5, 60, `{"zones":["us-central1-a"]}`)
	var busyNames []string
	for i := range 5 {
		d := h.seedIdleCacheDisk(prov.ID, tplExhaust.ID, fmt.Sprintf("kiln-cache-exhaust-%08d", i), "us-central1-a", 60, testGCPDiskType, h.Now().Add(time.Duration(i)*time.Second))
		busyNames = append(busyNames, d.Name)
	}
	h.fake.SetBusyDisks(busyNames...)
	// 停用前一个模板，确保新 job 命中 tplExhaust。
	if err := h.store.SetTemplateScaleMode(ctx, tpl.ID, ScaleModeOff); err != nil {
		t.Fatal(err)
	}
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotExhaustTpl, err := h.store.GetTemplate(ctx, tplExhaust.ID)
	if err != nil || gotExhaustTpl.CooldownUntil != nil {
		t.Fatalf("ErrDiskInUse 重试耗尽绝不能惩罚模板进入冷却期：%+v err=%v", gotExhaustTpl, err)
	}
}

func mustReconcile(t *testing.T, h *controllerHarness) {
	t.Helper()
	if err := h.ctrl.ReconcileOnce(h.t.Context()); err != nil {
		t.Fatalf("ReconcileOnce：%v", err)
	}
}

func assertDiskStateAndFailures(t *testing.T, h *controllerHarness, diskID int64, wantState CacheDiskState, wantFailures int) *CloudCacheDisk {
	t.Helper()
	got, err := h.store.GetCacheDisk(h.t.Context(), diskID)
	if err != nil || got.State != wantState || got.BootFailures != wantFailures {
		t.Fatalf("盘 %d 期望 state=%s failures=%d，实际 %+v err=%v", diskID, wantState, wantFailures, got, err)
	}
	return got
}

func TestController_CacheDiskToxicCircuitBreakerAndEnrollReset(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-toxic", true, 5)
	h.addCacheDiskTemplate(prov.ID, "linux-toxic", 2, 60, `{"zones":["us-central1-a"]}`)

	// 第 1 台 VM 原子建盘，但不 Enroll，直接 boot_timeout -> boot_failures=1，同轮由第 2 台 VM 复用。
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	spec1 := h.fake.Created()[0].Spec
	disk, err := h.store.GetCacheDiskByName(ctx, spec1.CacheDisk.Name)
	if err != nil {
		t.Fatal(err)
	}
	origLastUsed := disk.LastUsedAt

	h.Advance(13 * time.Minute)
	mustReconcile(t, h)
	created := h.fake.Created()
	if len(created) != 2 || created[1].Spec.CacheDisk == nil || created[1].Spec.CacheDisk.Name != disk.Name {
		t.Fatalf("第 1 次 boot_timeout 后盘仍健康，应立即被第 2 台 VM 复用：%+v", created)
	}
	got1 := assertDiskStateAndFailures(t, h, disk.ID, CacheDiskAttached, 1)
	if !got1.LastUsedAt.Equal(origLastUsed) {
		t.Fatalf("未上线 boot_timeout 不应刷新 last_used_at：orig=%s got=%s", origLastUsed, got1.LastUsedAt)
	}

	// 第 2 台 VM 成功 Enroll -> 立即清零 boot_failures=0；随后退役解绑回 idle。
	sr2 := h.enrollSimulatedRunner(created[1].Spec, 4, 8, 1)
	assertDiskStateAndFailures(t, h, disk.ID, CacheDiskAttached, 0)
	jobs := sr2.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}
	sr2.completeSuccess(jobs[0].Ref)
	sr2.retire("idle")
	h.Advance(1 * time.Minute)
	mustReconcile(t, h)
	assertDiskStateAndFailures(t, h, disk.ID, CacheDiskIdle, 0)

	// 连续 2 次 boot_timeout（中间无 Enroll）：触发毒盘熔断 -> deleting -> DeleteDisk -> deleted。
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	h.Advance(13 * time.Minute)
	mustReconcile(t, h)
	if err := h.store.SetGlobalEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	inst4, err := h.store.GetInstanceByName(ctx, h.fake.Created()[3].Spec.Name)
	if err != nil || inst4.CacheDiskID == nil || *inst4.CacheDiskID != disk.ID {
		t.Fatalf("第 4 台 VM 应复用同一块盘：%+v err=%v", inst4, err)
	}
	h.exec(`UPDATE cloud_instances SET created_at = $2 WHERE id=$1`, inst4.ID, h.Now().Add(-15*time.Minute))
	mustReconcile(t, h)
	melted := assertDiskStateAndFailures(t, h, disk.ID, CacheDiskDeleted, ToxicCacheDiskBootFailureThreshold)
	if melted.DeletedAt == nil || len(h.fake.Disks()) != 0 {
		t.Fatalf("毒盘应在云端彻底删除并记录 deleted_at：disk=%+v remote=%+v", melted, h.fake.Disks())
	}
}

func TestController_CacheDiskPolicyEvictionAndCap(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-policy", true, 10)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-policy", 2, 60, `{"disk_type":"pd-balanced","zones":["us-central1-a","us-central1-b"]}`)
	now := h.Now()

	// 1. 超过 max_instances=2：1 块 attached + 3 块 idle -> 绝不动 attached，按 last_used_at ASC 淘汰最老的 2 块 idle，保留最新 1 块 idle。
	attInst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-hold-disk", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.fake.SeedInstance(cloud.RemoteInstance{Name: "vm-hold-disk", Zone: "us-central1-a"})
	if err := h.store.MarkInstanceBooting(ctx, attInst.ID, "us-central1-a", "fake://gcp/zones/us-central1-a/instances/vm-hold-disk"); err != nil {
		t.Fatal(err)
	}
	attDisk, err := h.store.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, InstanceID: attInst.ID, Name: "kiln-cache-att-00000001", SizeGB: 60, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	h.fake.SeedDisk(cloud.RemoteDisk{
		Name: attDisk.Name, Zone: "us-central1-a",
		Users: []string{"fake://gcp/zones/us-central1-a/instances/vm-hold-disk"},
	})
	if err := h.store.ConfirmCacheDiskAttached(ctx, attDisk.ID, "us-central1-a", "fake://gcp/zones/us-central1-a/disks/"+attDisk.Name); err != nil {
		t.Fatal(err)
	}

	dOld1 := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-old1-00000001", "us-central1-a", 60, "pd-balanced", now.Add(-3*time.Hour))
	dOld2 := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-old2-00000002", "us-central1-b", 60, "pd-balanced", now.Add(-2*time.Hour))
	dKeep := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-keep-00000003", "us-central1-a", 60, "pd-balanced", now.Add(-1*time.Hour))

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{dOld1.ID, dOld2.ID} {
		got, err := h.store.GetCacheDisk(ctx, id)
		if err != nil || got.State != CacheDiskDeleted {
			t.Fatalf("超上限最老 idle 盘 %d 应已被删为 deleted：%+v err=%v", id, got, err)
		}
	}
	if got, _ := h.store.GetCacheDisk(ctx, dKeep.ID); got.State != CacheDiskIdle {
		t.Fatalf("最新 idle 盘应保留：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, attDisk.ID); got.State != CacheDiskAttached {
		t.Fatalf("attached 盘绝不可被上限裁剪误伤：%+v", got)
	}

	// 2. 移除 zone -> 不在模板 zones 内的 idle 盘淘汰，在 zones 内的保留。
	dZoneB := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-zoneb-00000004", "us-central1-b", 60, "pd-balanced", now)
	updateTpl := func(mutate func(*TemplateInput)) {
		t.Helper()
		in := TemplateInput{
			ProviderID: prov.ID, Name: tpl.Name, ScaleMode: tpl.ScaleMode,
			Platforms: tpl.Platforms, Executors: tpl.Executors, CPU: tpl.CPU, MemoryBytes: tpl.MemoryBytes,
			MaxJobs: tpl.MaxJobs, Spot: tpl.Spot, MaxInstances: 5,
			CacheDiskEnabled: true, CacheDiskSizeGB: 60,
			ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a","us-central1-b"]}`),
		}
		mutate(&in)
		updated, err := h.store.UpdateTemplateGuarded(ctx, tpl.ID, in, false)
		if err != nil {
			t.Fatal(err)
		}
		tpl = updated
	}
	updateTpl(func(in *TemplateInput) {
		in.ProviderConfig = json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-b"]}`)
	})
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dKeep.ID); got.State != CacheDiskDeleted {
		t.Fatalf("移出 zone 的 idle 盘应被删除：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dZoneB.ID); got.State != CacheDiskIdle {
		t.Fatalf("仍在模板 zone 内的 idle 盘应保留：%+v", got)
	}

	// 3. 改 cache_disk_type -> 盘型不匹配的 idle 盘淘汰。
	updateTpl(func(in *TemplateInput) {
		in.ProviderConfig = json.RawMessage(`{"disk_type":"pd-balanced","cache_disk_type":"pd-ssd","zones":["us-central1-b"]}`)
	})
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dZoneB.ID); got.State != CacheDiskDeleted {
		t.Fatalf("盘型不匹配的 idle 盘应被删除：%+v", got)
	}

	// 4. 改 cache_disk_size_gb -> 容量不匹配的 idle 盘淘汰。
	dSSD := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-ssd-00000005", "us-central1-b", 60, "pd-ssd", now)
	updateTpl(func(in *TemplateInput) {
		in.CacheDiskSizeGB = 120
		in.ProviderConfig = json.RawMessage(`{"disk_type":"pd-balanced","cache_disk_type":"pd-ssd","zones":["us-central1-b"]}`)
	})
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dSSD.ID); got.State != CacheDiskDeleted {
		t.Fatalf("容量变更后旧 idle 盘应被删除：%+v", got)
	}

	// 5. 关闭 cache_disk_enabled -> 所有 idle 盘淘汰，且在用 VM 销毁解绑时也因不兼容直接转 deleting 并被删除。
	d120 := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-120-00000006", "us-central1-b", 120, "pd-ssd", now)
	updateTpl(func(in *TemplateInput) {
		in.CacheDiskEnabled = false
		in.CacheDiskSizeGB = 0
		in.ProviderConfig = json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-b"]}`)
	})
	if err := h.store.DrainInstanceAndRunner(ctx, attInst.ID, "idle"); err != nil {
		t.Fatal(err)
	}
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.GetCacheDisk(ctx, d120.ID); got.State != CacheDiskDeleted {
		t.Fatalf("关闭缓存盘后 idle 盘应被删除：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, attDisk.ID); got.State != CacheDiskDeleted {
		t.Fatalf("关闭缓存盘后原挂载盘在 VM 销毁时应直接转 deleting 并被删除：%+v", got)
	}
	if len(h.fake.Disks()) != 0 {
		t.Fatalf("云端应无任何残留磁盘：%+v", h.fake.Disks())
	}
}

func TestController_ReclaimDisksRetryAndMissingRefBackfill(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-del-retry", true, 5)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-del-retry", 3, 60, `{"zones":["us-central1-a"]}`)

	// 1. DeleteDisk 遇 ErrDiskInUse / 瞬态错：保持 deleting、记录 last_error，下轮重试成功。
	dBusy := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-delbusy-00000001", "us-central1-a", 60, testGCPDiskType, h.Now())
	if err := h.store.MarkCacheDiskDeleting(ctx, dBusy.ID, "管理员手动删除"); err != nil {
		t.Fatal(err)
	}
	h.fake.SetBusyDisks(dBusy.Name)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	gotBusy, err := h.store.GetCacheDisk(ctx, dBusy.ID)
	if err != nil || gotBusy.State != CacheDiskDeleting || !strings.Contains(gotBusy.LastError, string(cloud.ErrDiskInUse)) {
		t.Fatalf("ErrDiskInUse 应保持 deleting 并更新 last_error：%+v err=%v", gotBusy, err)
	}
	h.fake.SetBusyDisks()
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.GetCacheDisk(ctx, dBusy.ID); got.State != CacheDiskDeleted {
		t.Fatalf("解除占用后下轮应删除成功：%+v", got)
	}

	// 2. deleting 盘缺少 zone/provider_ref：通过 ListDisks 反查补全并删除；云端不存在的直接标 deleted。
	var idWithRemote, idMissingRemote int64
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state
	) VALUES ($1,$2,'kiln-cache-noref-found','','',60,'pd-balanced','deleting') RETURNING id`, prov.ID, tpl.ID).Scan(&idWithRemote); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state
	) VALUES ($1,$2,'kiln-cache-noref-gone','','',60,'pd-balanced','deleting') RETURNING id`, prov.ID, tpl.ID).Scan(&idMissingRemote); err != nil {
		t.Fatal(err)
	}
	h.fake.SeedDisk(cloud.RemoteDisk{Name: "kiln-cache-noref-found", Zone: "us-central1-a"})

	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.store.GetCacheDisk(ctx, idWithRemote); got.State != CacheDiskDeleted || got.Zone != "us-central1-a" || got.ProviderRef == "" {
		t.Fatalf("缺引用盘应经 ListDisks 反查补全并删除：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, idMissingRemote); got.State != CacheDiskDeleted {
		t.Fatalf("云端不存在的缺引用 deleting 盘应等价 404 标为 deleted：%+v", got)
	}
	if len(h.fake.Disks()) != 0 {
		t.Fatalf("远端缓存盘应已清空，残留 %+v", h.fake.Disks())
	}
}

func TestController_RetentionExpiresIdleDiskAndWakesController(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t, func(cfg *ControllerConfig) {
		cfg.Interval = time.Hour
	})
	ctx := t.Context()

	prov := h.addProvider("gcp-ret-disk", true, 5)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-ret-disk", 3, 60, `{"zones":["us-central1-a"]}`)

	expiredDisk := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-expired-00000001", "us-central1-a", 60, testGCPDiskType, time.Now().Add(-13*time.Hour))
	freshDisk := h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-fresh-00000002", "us-central1-a", 60, testGCPDiskType, time.Now())

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ctrl.Run(runCtx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	collector := retention.New(retention.Config{Retention: 12 * time.Hour}, retention.Deps{
		DB:   h.db,
		CAS:  h.cas,
		Logs: h.logs,
		Log:  slog.New(slog.DiscardHandler),
		Purgers: []retention.Purger{
			purgerFunc(func(ctx context.Context, cutoff time.Time) (map[string]int64, error) {
				res, err := h.store.Purge(ctx, cutoff)
				if res["cloud_cache_disks_expired"] > 0 {
					h.hub.All()
				}
				return res, err
			}),
		},
	})
	res, err := collector.Collect(ctx)
	if err != nil {
		t.Fatalf("retention.Collect：%v", err)
	}
	if res.Domains["cloud_cache_disks_expired"] != 1 {
		t.Fatalf("retention 应标记 1 块过期缓存盘，实际 %+v", res.Domains)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := h.store.GetCacheDisk(ctx, expiredDisk.ID)
		if err == nil && got.State == CacheDiskDeleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("唤醒后控制器未在 5s 内删除过期缓存盘：%+v err=%v", got, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if gotFresh, _ := h.store.GetCacheDisk(ctx, freshDisk.ID); gotFresh.State != CacheDiskIdle {
		t.Fatalf("未过期的 idle 盘不应被删除：%+v", gotFresh)
	}
	if disks := h.fake.Disks(); len(disks) != 1 || disks[0].Name != freshDisk.Name {
		t.Fatalf("云端应仅保留未过期盘 %s，实际 %+v", freshDisk.Name, disks)
	}
}

type purgerFunc func(ctx context.Context, cutoff time.Time) (map[string]int64, error)

func (f purgerFunc) Purge(ctx context.Context, cutoff time.Time) (map[string]int64, error) {
	return f(ctx, cutoff)
}

func TestController_OrphanCacheDiskReconciliation(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-orphan-disk", true, 5)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-orphan-disk", 3, 60, `{"zones":["us-central1-a"]}`)
	now := h.Now()

	// 在册非终态盘：绝不清理。
	h.seedIdleCacheDisk(prov.ID, tpl.ID, "kiln-cache-tracked-00000001", "us-central1-a", 60, testGCPDiskType, now.Add(-10*time.Minute))
	// 其余 4 块远端盘不在 DB 非终态集合中：
	h.fake.SeedDisks(
		cloud.RemoteDisk{
			Name:      "kiln-cache-orphan-stale",
			Zone:      "us-central1-a",
			CreatedAt: now.Add(-5 * time.Minute),
		},
		cloud.RemoteDisk{
			Name:      "kiln-cache-orphan-in-use",
			Zone:      "us-central1-a",
			Users:     []string{"fake://gcp/zones/us-central1-a/instances/vm-using"},
			CreatedAt: now.Add(-10 * time.Minute),
		},
		cloud.RemoteDisk{
			Name:      "kiln-cache-orphan-fresh",
			Zone:      "us-central1-a",
			CreatedAt: now.Add(-30 * time.Second),
		},
		cloud.RemoteDisk{
			Name:      "kiln-cache-other-cluster",
			Zone:      "us-central1-a",
			CreatedAt: now.Add(-10 * time.Minute),
			Labels:    map[string]string{"managed-by": "kiln", "kiln-cluster": "other", "kiln-disk-role": "cache"},
		},
	)

	if err := h.ctrl.ReconcileOrphansOnce(ctx); err != nil {
		t.Fatal(err)
	}
	remaining := map[string]bool{}
	for _, d := range h.fake.Disks() {
		remaining[d.Name] = true
	}
	if remaining["kiln-cache-orphan-stale"] {
		t.Fatal("超过宽限期且无用户的孤儿缓存盘应被清理")
	}
	for _, keep := range []string{"kiln-cache-tracked-00000001", "kiln-cache-orphan-in-use", "kiln-cache-orphan-fresh", "kiln-cache-other-cluster"} {
		if !remaining[keep] {
			t.Errorf("盘 %s 不应被清理，当前存活 %+v", keep, remaining)
		}
	}

	// 推进时钟越过 OrphanInterval 与 OrphanGrace：新生孤儿盘现应被周期对账清理，挂机盘仍被跳过。
	h.Advance(6 * time.Minute)
	if err := h.ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	remaining = map[string]bool{}
	for _, d := range h.fake.Disks() {
		remaining[d.Name] = true
	}
	if remaining["kiln-cache-orphan-fresh"] {
		t.Fatal("宽限期过后孤儿盘 kiln-cache-orphan-fresh 应被清理")
	}
	for _, keep := range []string{"kiln-cache-tracked-00000001", "kiln-cache-orphan-in-use", "kiln-cache-other-cluster"} {
		if !remaining[keep] {
			t.Errorf("盘 %s 仍应保留，当前存活 %+v", keep, remaining)
		}
	}
	for _, del := range h.fake.DeletedDisks() {
		if del.Name == "kiln-cache-orphan-in-use" || del.Name == "kiln-cache-tracked-00000001" || del.Name == "kiln-cache-other-cluster" {
			t.Fatalf("不应向保留盘发起 DeleteDisk 请求：%+v", del)
		}
	}
}

type transientCreateMode int

const (
	transientNormal transientCreateMode = iota
	transientLostBothVMAndDisk
	transientLostOnlyDiskCreated
	transientNothingCreated
)

type cacheDiskFaultDriver struct {
	driver *fakecloud.Driver
	base   *fakecloud.Provider
	mu     sync.Mutex
	mode   transientCreateMode
}

func (d *cacheDiskFaultDriver) setMode(m transientCreateMode) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.mode = m
}

func (d *cacheDiskFaultDriver) Kind() cloud.Kind { return cloud.KindGCP }
func (d *cacheDiskFaultDriver) ParseTemplateCacheConfig(cfgJSON []byte) cloud.TemplateCacheConfig {
	return d.driver.ParseTemplateCacheConfig(cfgJSON)
}

func (d *cacheDiskFaultDriver) ValidateProviderConfig(_, _ []byte) (string, error) {
	return "hint", nil
}
func (d *cacheDiskFaultDriver) ValidateTemplateConfig(_ []byte) error    { return nil }
func (d *cacheDiskFaultDriver) Open(_, _ []byte) (cloud.Provider, error) { return d, nil }
func (d *cacheDiskFaultDriver) TestConnection(ctx context.Context) error {
	return d.base.TestConnection(ctx)
}

func (d *cacheDiskFaultDriver) CreateInstance(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
	d.mu.Lock()
	mode := d.mode
	d.mu.Unlock()

	switch mode {
	case transientLostBothVMAndDisk:
		if _, err := d.base.CreateInstance(ctx, spec); err != nil {
			return cloud.CreateResult{}, err
		}
		return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "response EOF after VM+disk create"}
	case transientLostOnlyDiskCreated:
		if spec.CacheDisk != nil {
			zone := "us-central1-a"
			if len(spec.CandidateZones) > 0 {
				zone = spec.CandidateZones[0]
			}
			d.base.SeedDisk(cloud.RemoteDisk{
				Name: spec.CacheDisk.Name,
				Zone: zone,
			})
		}
		return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "timeout after partial disk creation"}
	case transientNothingCreated:
		return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "network timeout before create"}
	default:
		return d.base.CreateInstance(ctx, spec)
	}
}

func (d *cacheDiskFaultDriver) DeleteInstance(ctx context.Context, spec cloud.DeleteSpec) error {
	return d.base.DeleteInstance(ctx, spec)
}

func (d *cacheDiskFaultDriver) ListInstances(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteInstance, error) {
	return d.base.ListInstances(ctx, filter)
}

func (d *cacheDiskFaultDriver) DeleteDisk(ctx context.Context, spec cloud.DeleteDiskSpec) error {
	return d.base.DeleteDisk(ctx, spec)
}

func (d *cacheDiskFaultDriver) ListDisks(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteDisk, error) {
	return d.base.ListDisks(ctx, filter)
}

var (
	_ cloud.Provider          = (*cacheDiskFaultDriver)(nil)
	_ cloud.CacheDiskProvider = (*cacheDiskFaultDriver)(nil)
)

func newFaultControllerHarness(t *testing.T) (*controllerHarness, *cacheDiskFaultDriver) {
	t.Helper()
	h := newControllerHarness(t)
	faultDrv := &cacheDiskFaultDriver{driver: h.driver, base: h.fake}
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
		Registry: cloud.NewRegistry(faultDrv),
		Hub:      h.hub,
		Log:      slog.New(slog.DiscardHandler),
	})
	return h, faultDrv
}

func TestController_CacheDiskTransientAdoptionAndPartialCreate(t *testing.T) {
	t.Parallel()
	h, faultDrv := newFaultControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-transient-disk", true, 10)
	h.addCacheDiskTemplate(prov.ID, "linux-transient", 5, 60, `{"zones":["us-central1-a"]}`)

	// 场景 1：CreateInstance 瞬态超时但云端已建出 VM 与盘 -> 反查认领 VM 并经 ListDisks 补全盘引用确认 attached。
	faultDrv.setMode(transientLostBothVMAndDisk)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	active, err := h.store.ListActiveInstances(ctx)
	if err != nil || len(active) != 1 || active[0].State != InstanceBooting || active[0].Zone != "us-central1-a" || active[0].CacheDiskID == nil {
		t.Fatalf("应认领远端已建出的 VM：%+v err=%v", active, err)
	}
	adoptedDisk, err := h.store.GetCacheDisk(ctx, *active[0].CacheDiskID)
	if err != nil {
		t.Fatal(err)
	}
	assertDiskAttachedTo(t, adoptedDisk, active[0].ID, "us-central1-a", testGCPDiskType)

	// 场景 2：CreateInstance 瞬态超时且仅建出云盘（无 VM）-> DetachCacheDiskForDeleting -> 下轮删云盘进入 deleted。
	faultDrv.setMode(transientLostOnlyDiskCreated)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	deletingDisks, err := h.store.ListDeletingCacheDisks(ctx)
	if err != nil || len(deletingDisks) != 1 || deletingDisks[0].Zone != "us-central1-a" || deletingDisks[0].ProviderRef == "" {
		t.Fatalf("仅建出盘的瞬态超时应转为 deleting 并补全引用：%+v err=%v", deletingDisks, err)
	}
	partialDiskID := deletingDisks[0].ID

	// 场景 3：CreateInstance 瞬态超时且云端无 VM 也无盘 -> MarkCacheDiskFailed（failed 终态）。
	faultDrv.setMode(transientNothingCreated)
	h.Advance(2 * time.Minute)
	mustReconcile(t, h)
	if got, _ := h.store.GetCacheDisk(ctx, partialDiskID); got.State != CacheDiskDeleted {
		t.Fatalf("partialDisk 应在下轮 reclaimDisks 被删除为 deleted：%+v", got)
	}
	allDisks, err := h.store.ListCacheDisks(ctx, true, 20)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(allDisks, func(d CloudCacheDisk) bool { return d.State == CacheDiskFailed && d.DeletedAt != nil }) {
		t.Fatalf("云端无盘的瞬态失败应记为 failed 终态：%+v", allDisks)
	}
}

func TestController_CacheDiskCrashRecoveryReclaim(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	prov := h.addProvider("gcp-crash-rec", true, 10)
	tpl := h.addCacheDiskTemplate(prov.ID, "linux-crash", 5, 60, `{"zones":["us-central1-a"]}`)

	// 1. 进程在 CreateInstance 后、写库前崩溃（inst.Zone=="" 且盘为 creating），超时回收必须反查删 VM 与删盘。
	crashInst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-crashed-before-db", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	crashDisk, err := h.store.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, InstanceID: crashInst.ID,
		Name: "kiln-cache-crashed-00000001", SizeGB: 60, DiskType: testGCPDiskType,
	})
	if err != nil {
		t.Fatal(err)
	}
	crashVMRef := "fake://gcp/zones/us-central1-a/instances/vm-crashed-before-db"
	h.fake.SeedInstance(cloud.RemoteInstance{Name: crashInst.Name, Zone: "us-central1-a", ProviderRef: crashVMRef})
	h.fake.SeedDisk(cloud.RemoteDisk{Name: crashDisk.Name, Zone: "us-central1-a", Users: []string{crashVMRef}})
	h.exec(`UPDATE cloud_instances SET created_at = $2 WHERE id=$1`, crashInst.ID, h.Now().Add(-15*time.Minute))

	// 2. 两块挂在已终态实例上的孤立 creating 盘：一块云端存在（转 deleting -> deleted），一块云端不存在（转 failed）。
	seedOrphanCreating := func(vmName, diskName string, seedRemote bool) *CloudCacheDisk {
		t.Helper()
		inst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
			ProviderID: prov.ID, TemplateID: tpl.ID, Name: vmName, Spot: true, TriggerReason: TriggerMissing,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.store.MarkInstanceFailedAt(ctx, inst.ID, reasonCreateFailed, "crash", h.Now()); err != nil {
			t.Fatal(err)
		}
		d, err := h.store.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
			ProviderID: prov.ID, TemplateID: tpl.ID, InstanceID: inst.ID,
			Name: diskName, SizeGB: 60, DiskType: testGCPDiskType,
		})
		if err != nil {
			t.Fatal(err)
		}
		if seedRemote {
			h.fake.SeedDisk(cloud.RemoteDisk{Name: diskName, Zone: "us-central1-a"})
		}
		return d
	}
	orphanExists := seedOrphanCreating("vm-term-orphan-exists", "kiln-cache-orphan-creating-1", true)
	orphanMissing := seedOrphanCreating("vm-term-orphan-missing", "kiln-cache-orphan-creating-2", false)

	mustReconcile(t, h)
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("无 zone 的崩溃实例必须经反查删除，残留 %+v", h.fake.Instances())
	}
	if got, _ := h.store.GetInstance(ctx, crashInst.ID); got.State != InstanceTerminated || got.Zone != "us-central1-a" {
		t.Fatalf("崩溃实例应补全 zone 并终结：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, crashDisk.ID); got.State != CacheDiskDeleted {
		t.Fatalf("崩溃实例的 creating 盘在云端存在，应在同轮删为 deleted：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, orphanExists.ID); got.State != CacheDiskDeleted {
		t.Fatalf("已终态实例的云端存在孤立 creating 盘应删为 deleted：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, orphanMissing.ID); got.State != CacheDiskFailed || got.DeletedAt == nil {
		t.Fatalf("已终态实例的云端不存在孤立 creating 盘应标为 failed：%+v", got)
	}
}

func TestParseTemplateCacheConfigAndDiskNaming(t *testing.T) {
	t.Parallel()
	gcpDrv := fakecloud.NewDriver(cloud.KindGCP)
	awsDrv := fakecloud.NewDriver(cloud.Kind("aws"))
	awsDrv.DefaultDiskType = "gp3"
	ctrl := &Controller{registry: cloud.NewRegistry(gcpDrv, awsDrv)}

	cfg1 := ctrl.parseTemplateCacheConfig("gcp", json.RawMessage(`{"zones":[" us-central1-a ","us-central1-a","us-central1-b"]}`))
	if cfg1.DiskType != testGCPDiskType || !slices.Equal(cfg1.Zones, []string{"us-central1-a", "us-central1-b"}) {
		t.Fatalf("GCP 历史空 disk_type 应经驱动回退 pd-balanced 且去重 zones：%+v", cfg1)
	}
	cfg2 := ctrl.parseTemplateCacheConfig("gcp", json.RawMessage(`{"disk_type":"hyperdisk-balanced","zones":["us-central1-a"]}`))
	if cfg2.DiskType != "hyperdisk-balanced" {
		t.Fatalf("未填 cache_disk_type 时应继承 disk_type：%+v", cfg2)
	}
	cfg3 := ctrl.parseTemplateCacheConfig("gcp", json.RawMessage(`{"disk_type":"pd-balanced","cache_disk_type":"pd-ssd","zones":["us-central1-a"]}`))
	if cfg3.DiskType != "pd-ssd" {
		t.Fatalf("显式 cache_disk_type 应覆盖 disk_type：%+v", cfg3)
	}
	cfg4 := ctrl.parseTemplateCacheConfig("aws", json.RawMessage(`{"zones":["us-east-1a"]}`))
	if cfg4.DiskType != "gp3" || !slices.Equal(cfg4.Zones, []string{"us-east-1a"}) {
		t.Fatalf("自定义 AWS 驱动应回退其默认盘型 gp3：%+v", cfg4)
	}
	cfg5 := ctrl.parseTemplateCacheConfig("other", json.RawMessage(`{"zones":["z1"]}`))
	if cfg5.DiskType != "" || !slices.Equal(cfg5.Zones, []string{"z1"}) {
		t.Fatalf("未注册驱动空 disk_type 不应套用任何厂商默认值：%+v", cfg5)
	}

	for _, tplName := range []string{
		"Linux_C4A_Spot",
		strings.Repeat("very-long-template-name-", 5),
		"---中文---",
	} {
		got := generateCacheDiskName(tplName)
		if !strings.HasPrefix(got, cacheDiskNamePrefix) || len(got) > maxInstanceNameLen {
			t.Fatalf("generateCacheDiskName(%q) = %q（len=%d）不符合前缀或 63 字节上限", tplName, got, len(got))
		}
	}
}

type multiProjectFakeDriver struct {
	providers map[string]*fakecloud.Provider
}

func (d *multiProjectFakeDriver) Kind() cloud.Kind { return cloud.KindGCP }
func (d *multiProjectFakeDriver) ValidateProviderConfig(_, _ []byte) (string, error) {
	return "hint", nil
}
func (d *multiProjectFakeDriver) ValidateTemplateConfig(_ []byte) error { return nil }

func (d *multiProjectFakeDriver) Open(cfgJSON, _ []byte) (cloud.Provider, error) {
	var cfg struct {
		ProjectID string `json:"project_id"`
	}
	if err := json.Unmarshal(cfgJSON, &cfg); err != nil {
		return nil, err
	}
	p, ok := d.providers[cfg.ProjectID]
	if !ok {
		return nil, fmt.Errorf("unknown project %q", cfg.ProjectID)
	}
	return p, nil
}

func TestController_CacheDiskCrossProviderMigrationReclaimsOnOldProvider(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	fakeP1 := fakecloud.NewProvider(cloud.KindGCP)
	fakeP1.SetClusterTag("cluster-p1")
	fakeP1.SetNow(h.Now)
	fakeP2 := fakecloud.NewProvider(cloud.KindGCP)
	fakeP2.SetClusterTag("cluster-p2")
	fakeP2.SetNow(h.Now)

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
		Registry: cloud.NewRegistry(&multiProjectFakeDriver{providers: map[string]*fakecloud.Provider{"proj-a": fakeP1, "proj-b": fakeP2}}),
		Hub:      h.hub,
		Log:      slog.New(slog.DiscardHandler),
	})

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov1, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-proj-a", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 5,
		Config:          json.RawMessage(`{"project_id":"proj-a","cluster_tag":"cluster-p1"}`),
		Credentials:     []byte(`{"client_email":"a@proj-a.iam.gserviceaccount.com"}`),
		CredentialsHint: "a@proj-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	prov2, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-proj-b", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 5,
		Config:          json.RawMessage(`{"project_id":"proj-b","cluster_tag":"cluster-p2"}`),
		Credentials:     []byte(`{"client_email":"b@proj-b.iam.gserviceaccount.com"}`),
		CredentialsHint: "b@proj-b",
	})
	if err != nil {
		t.Fatal(err)
	}

	tpl := h.addCacheDiskTemplate(prov1.ID, "linux-migrate", 4, 60, `{"disk_type":"pd-balanced","zones":["us-central1-a"]}`)

	// 在旧账号 prov1 下预置：1 块 idle 盘 + 1 台 draining 实例及其 attached 盘。
	idleRef := "fake://gcp/zones/us-central1-a/disks/kiln-cache-p1-idle"
	fakeP1.SeedDisk(cloud.RemoteDisk{Name: "kiln-cache-p1-idle", Zone: "us-central1-a", ProviderRef: idleRef, CreatedAt: h.Now()})
	var idleDiskID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state, last_used_at
	) VALUES ($1,$2,'kiln-cache-p1-idle','us-central1-a',$3,60,'pd-balanced','idle',$4) RETURNING id`,
		prov1.ID, tpl.ID, idleRef, h.Now()).Scan(&idleDiskID); err != nil {
		t.Fatal(err)
	}

	oldInst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov1.ID, TemplateID: tpl.ID, Name: "vm-p1-old", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	oldVMRef := "fake://gcp/zones/us-central1-a/instances/vm-p1-old"
	fakeP1.SeedInstance(cloud.RemoteInstance{Name: "vm-p1-old", Zone: "us-central1-a", ProviderRef: oldVMRef})
	if err := h.store.MarkInstanceBooting(ctx, oldInst.ID, "us-central1-a", oldVMRef); err != nil {
		t.Fatal(err)
	}
	attDisk, err := h.store.CreateCacheDiskForInstance(ctx, CreateCacheDiskInput{
		ProviderID: prov1.ID, TemplateID: tpl.ID, InstanceID: oldInst.ID,
		Name: "kiln-cache-p1-att", SizeGB: 60, DiskType: "pd-balanced",
	})
	if err != nil {
		t.Fatal(err)
	}
	attRef := "fake://gcp/zones/us-central1-a/disks/kiln-cache-p1-att"
	fakeP1.SeedDisk(cloud.RemoteDisk{Name: attDisk.Name, Zone: "us-central1-a", ProviderRef: attRef, Users: []string{oldVMRef}})
	if err := h.store.ConfirmCacheDiskAttached(ctx, attDisk.ID, "us-central1-a", attRef); err != nil {
		t.Fatal(err)
	}
	if err := h.store.DrainInstanceAndRunner(ctx, oldInst.ID, "idle"); err != nil {
		t.Fatal(err)
	}

	// 将模板归属切换到新账号 prov2（模拟历史或异常跨账号迁移），并入队 1 个待扩容任务。
	if _, err := h.store.updateTemplateOn(ctx, h.db, tpl.ID, TemplateInput{
		ProviderID: prov2.ID, Name: tpl.Name, ScaleMode: ScaleModeAuto,
		Platforms: tpl.Platforms, Executors: tpl.Executors, CPU: tpl.CPU, MemoryBytes: tpl.MemoryBytes,
		MaxJobs: tpl.MaxJobs, Spot: tpl.Spot, MaxInstances: tpl.MaxInstances,
		CacheDiskEnabled: true, CacheDiskSizeGB: 60,
		ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a"]}`),
	}); err != nil {
		t.Fatal(err)
	}
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	mustReconcile(t, h)

	// 旧账号的 idle 盘与刚解绑盘均应经旧账号 prov1 删除进入 deleted，新账号 prov2 不得收到删盘或跨账号复用请求。
	for _, id := range []int64{idleDiskID, attDisk.ID} {
		got, err := h.store.GetCacheDisk(ctx, id)
		if err != nil || got.State != CacheDiskDeleted {
			t.Fatalf("旧账号盘 %d 应在同轮转为 deleted：%+v err=%v", id, got, err)
		}
	}
	if len(fakeP1.Disks()) != 0 || len(fakeP1.Instances()) != 0 {
		t.Fatalf("旧账号 prov1 的 VM 与两块旧盘均应被清理：insts=%+v disks=%+v", fakeP1.Instances(), fakeP1.Disks())
	}
	if len(fakeP1.DeletedDisks()) != 2 || len(fakeP2.DeletedDisks()) != 0 {
		t.Fatalf("删盘必须走旧账号 prov1 且不触碰 prov2：p1=%+v p2=%+v", fakeP1.DeletedDisks(), fakeP2.DeletedDisks())
	}
	createdP2 := fakeP2.Created()
	if len(createdP2) != 1 || createdP2[0].Spec.CacheDisk == nil || createdP2[0].Spec.CacheDisk.ProviderRef != "" {
		t.Fatalf("新账号 prov2 应原子新建专属缓存盘，绝不跨账号挂载旧盘：%+v", createdP2)
	}
	newInst, err := h.store.GetInstanceByName(ctx, createdP2[0].Spec.Name)
	if err != nil || newInst.ProviderID != prov2.ID || newInst.CacheDiskID == nil {
		t.Fatalf("新实例应归属 prov2 并绑定新盘：%+v err=%v", newInst, err)
	}
	newDisk, err := h.store.GetCacheDisk(ctx, *newInst.CacheDiskID)
	if err != nil || newDisk.ProviderID != prov2.ID || newDisk.State != CacheDiskAttached {
		t.Fatalf("新缓存盘应归属 prov2 且为 attached：%+v err=%v", newDisk, err)
	}
}

type hookCloudDriver struct {
	base       *fakecloud.Driver
	onOpen     func(cfgJSON []byte, base cloud.Provider) cloud.Provider
	openedCfgs []string
}

func (d *hookCloudDriver) Kind() cloud.Kind { return d.base.Kind() }
func (d *hookCloudDriver) ParseTemplateCacheConfig(cfgJSON []byte) cloud.TemplateCacheConfig {
	return d.base.ParseTemplateCacheConfig(cfgJSON)
}

func (d *hookCloudDriver) ValidateProviderConfig(cfg, creds []byte) (string, error) {
	return d.base.ValidateProviderConfig(cfg, creds)
}

func (d *hookCloudDriver) ValidateTemplateConfig(cfg []byte) error {
	return d.base.ValidateTemplateConfig(cfg)
}

func (d *hookCloudDriver) Open(cfg, creds []byte) (cloud.Provider, error) {
	p, err := d.base.Open(cfg, creds)
	if err != nil {
		return nil, err
	}
	d.openedCfgs = append(d.openedCfgs, string(cfg))
	if d.onOpen != nil {
		return d.onOpen(cfg, p), nil
	}
	return p, nil
}

type hookCloudProvider struct {
	cloud.Provider
	diskProv cloud.CacheDiskProvider
	onCreate func(context.Context, cloud.CreateSpec) (cloud.CreateResult, error)
	onDelete func(context.Context, cloud.DeleteSpec) error
}

func (p *hookCloudProvider) CreateInstance(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
	if p.onCreate != nil {
		return p.onCreate(ctx, spec)
	}
	return p.Provider.CreateInstance(ctx, spec)
}

func (p *hookCloudProvider) DeleteInstance(ctx context.Context, spec cloud.DeleteSpec) error {
	if p.onDelete != nil {
		return p.onDelete(ctx, spec)
	}
	return p.Provider.DeleteInstance(ctx, spec)
}

func (p *hookCloudProvider) ListDisks(ctx context.Context, filter cloud.ListFilter) ([]cloud.RemoteDisk, error) {
	return p.diskProv.ListDisks(ctx, filter)
}

func (p *hookCloudProvider) DeleteDisk(ctx context.Context, spec cloud.DeleteDiskSpec) error {
	return p.diskProv.DeleteDisk(ctx, spec)
}

func TestController_MultiInstanceScaleActionNotHurtByCooldown(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-multi-count", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-multi", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1, Spot: true, MaxInstances: 5,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	mustReconcile(t, h)
	if got := len(h.fake.Created()); got != 2 {
		t.Fatalf("act.Count=2 应在同一轮成功建出 2 台实例（首台 SetTemplateCooldown 不得触发假 ErrConfigChanged），实际 %d", got)
	}
	gotTpl, err := h.store.GetTemplate(ctx, tpl.ID)
	if err != nil || gotTpl.ConfigRevision != 1 {
		t.Fatalf("SetTemplateCooldown 不应递增模板 config_revision：%+v err=%v", gotTpl, err)
	}
}

func TestController_ReconcilePassCacheInvalidatedOnProviderRevisionChange(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov, err := h.store.CreateProvider(ctx, ProviderInput{
		Name: "gcp-pass-cache", Kind: string(cloud.KindGCP), Enabled: true, MaxInstances: 5,
		Config:          json.RawMessage(`{"project_id":"proj-old","cluster_tag":"tag-old"}`),
		Credentials:     []byte(`{"client_email":"sa@demo.iam.gserviceaccount.com"}`),
		CredentialsHint: "sa@demo",
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-pass-cache", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1, Spot: true, MaxInstances: 5,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	oldInst, _, _, err := h.store.CreateInstanceIntent(ctx, CreateInstanceIntentInput{
		ProviderID: prov.ID, TemplateID: tpl.ID, Name: "vm-old-before-edit", Spot: true, TriggerReason: TriggerMissing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkInstanceBooting(ctx, oldInst.ID, "us-central1-a", "fake://old"); err != nil {
		t.Fatal(err)
	}
	if err := h.store.DrainInstanceAndRunner(ctx, oldInst.ID, "idle"); err != nil {
		t.Fatal(err)
	}

	var (
		mu              sync.Mutex
		createdProjects []string
		mutated         bool
	)
	baseDrv := fakecloud.NewDriver(cloud.KindGCP)
	baseDrv.Provider().SeedInstance(cloud.RemoteInstance{
		Name: oldInst.Name, Zone: "us-central1-a",
		Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "tag-old"},
	})
	hookDrv := &hookCloudDriver{
		base: baseDrv,
		onOpen: func(cfgJSON []byte, base cloud.Provider) cloud.Provider {
			var cfg struct {
				ProjectID string `json:"project_id"`
			}
			_ = json.Unmarshal(cfgJSON, &cfg)
			dp, _ := base.(cloud.CacheDiskProvider)
			return &hookCloudProvider{
				Provider: base,
				diskProv: dp,
				onDelete: func(ctx context.Context, spec cloud.DeleteSpec) error {
					if derr := base.DeleteInstance(ctx, spec); derr != nil {
						return derr
					}
					mu.Lock()
					doMutate := !mutated
					mutated = true
					mu.Unlock()
					if doMutate {
						_, _ = h.store.UpdateProviderGuarded(ctx, prov.ID, ProviderInput{
							Name: prov.Name, Kind: prov.Kind, Enabled: true, MaxInstances: 5,
							Config: json.RawMessage(`{"project_id":"proj-new","cluster_tag":"tag-new"}`),
						}, false)
					}
					return nil
				},
				onCreate: func(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
					mu.Lock()
					createdProjects = append(createdProjects, cfg.ProjectID)
					mu.Unlock()
					return base.CreateInstance(ctx, spec)
				},
			}
		},
	}
	h.ctrl.registry = cloud.NewRegistry(hookDrv)
	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)

	mustReconcile(t, h)
	mu.Lock()
	defer mu.Unlock()
	if len(createdProjects) != 1 || createdProjects[0] != "proj-new" {
		t.Fatalf("同一 pass 中配置变更后 scaleUp 必须使用新版本客户端，实际创建目标项目=%v opened=%v", createdProjects, hookDrv.openedCfgs)
	}
	created := baseDrv.Provider().Created()
	if len(created) != 1 || created[0].Spec.ClusterTag != "tag-new" {
		t.Fatalf("新实例必须使用新 cluster_tag=tag-new，实际 %+v", created)
	}
}

func TestController_ConfirmPendingCacheDisksAfterTransientAdoption(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-f15", true, 5)
	_ = h.addCacheDiskTemplate(prov.ID, "linux-f15", 5, 80, `{"zones":["us-central1-a"]}`)

	var (
		mu          sync.Mutex
		injectOnce  = true
		seenSizesGB []int64
	)
	baseDrv := fakecloud.NewDriver(cloud.KindGCP)
	fp := baseDrv.Provider()
	fp.SetNow(h.Now)
	hookDrv := &hookCloudDriver{
		base: baseDrv,
		onOpen: func(_ []byte, base cloud.Provider) cloud.Provider {
			dp, _ := base.(cloud.CacheDiskProvider)
			return &hookCloudProvider{
				Provider: base,
				diskProv: dp,
				onCreate: func(ctx context.Context, spec cloud.CreateSpec) (cloud.CreateResult, error) {
					if spec.CacheDisk != nil {
						mu.Lock()
						seenSizesGB = append(seenSizesGB, spec.CacheDisk.SizeGB)
						mu.Unlock()
					}
					res, err := base.CreateInstance(ctx, spec)
					if err != nil {
						return res, err
					}
					mu.Lock()
					shouldInject := injectOnce
					injectOnce = false
					mu.Unlock()
					if shouldInject {
						fp.SetFailListDisks(&cloud.CloudError{Kind: cloud.ErrTransient, Message: "disks api timeout"})
						return cloud.CreateResult{}, &cloud.CloudError{Kind: cloud.ErrTransient, Message: "create timeout"}
					}
					return res, nil
				},
			}
		},
	}
	h.ctrl.registry = cloud.NewRegistry(hookDrv)

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)

	created := fp.Created()
	if len(created) != 1 {
		t.Fatalf("期望创建 1 台实例，实际 %d", len(created))
	}
	inst1, err := h.store.GetInstanceByName(ctx, created[0].Spec.Name)
	if err != nil || inst1.State != InstanceBooting || inst1.CacheDiskID == nil {
		t.Fatalf("收养后实例应为 booting 且绑定缓存盘：%+v err=%v", inst1, err)
	}
	disk1, err := h.store.GetCacheDisk(ctx, *inst1.CacheDiskID)
	if err != nil || disk1.State != CacheDiskCreating {
		t.Fatalf("ListDisks 失败时缓存盘应暂留 creating：%+v err=%v", disk1, err)
	}

	runner := h.enrollSimulatedRunner(created[0].Spec, 4, 8, 1)
	jobs := runner.acquire()
	if len(jobs) != 1 {
		t.Fatalf("期望领取 1 个任务，实际 %d", len(jobs))
	}
	runner.completeSuccess(jobs[0].Ref)
	runner.retire("idle")

	fp.SetFailListDisks(nil)
	mustReconcile(t, h)

	diskAfterRetire, err := h.store.GetCacheDisk(ctx, disk1.ID)
	if err != nil || diskAfterRetire.State != CacheDiskIdle || diskAfterRetire.ProviderRef == "" {
		t.Fatalf("健康盘补确认后随实例退役应转入 idle 而非销毁：%+v err=%v", diskAfterRetire, err)
	}
	if len(fp.DeletedDisks()) != 0 {
		t.Fatalf("健康缓存盘不应被销毁，实际删除列表=%+v", fp.DeletedDisks())
	}

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)

	created = fp.Created()
	if len(created) != 2 || created[1].Spec.CacheDisk == nil || created[1].Spec.CacheDisk.Name != disk1.Name {
		t.Fatalf("第 2 台实例应复用已恢复的健康缓存盘 %s，实际 %+v", disk1.Name, created)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seenSizesGB, []int64{80, 80}) {
		t.Fatalf("建盘与复用两条路径均须透传精确 SizeGB=80，实际 %v", seenSizesGB)
	}
}

func TestController_NonGCPCustomCloudDriverCacheDiskEndToEnd(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	h.exec(`ALTER TABLE cloud_providers DROP CONSTRAINT cloud_providers_kind_check`)

	awsKind := cloud.Kind("aws")
	awsDrv := fakecloud.NewDriver(awsKind)
	awsDrv.DefaultDiskType = "gp3"
	awsProv := awsDrv.Provider()
	awsProv.SetNow(h.Now)
	h.ctrl.registry = cloud.NewRegistry(h.driver, awsDrv)

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov, err := h.store.CreateProvider(ctx, ProviderInput{
		Name:            "aws-prod",
		Kind:            string(awsKind),
		Enabled:         true,
		MaxInstances:    5,
		Config:          json.RawMessage(`{"cluster_tag":"kiln-aws"}`),
		Credentials:     []byte(`{"role_arn":"arn:aws:iam::123456789012:role/kiln"}`),
		CredentialsHint: "arn:aws:iam::123456789012:role/kiln",
	})
	if err != nil {
		t.Fatal(err)
	}
	tpl := h.addCacheDiskTemplate(prov.ID, "aws-linux-cache", 3, 80, `{"zones":["us-east-1a"]}`)

	job1 := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	created := awsProv.Created()
	if len(created) != 1 {
		t.Fatalf("AWS 驱动应创建 1 台实例，实际 %d", len(created))
	}
	spec1 := created[0].Spec
	assertNewCacheDiskSpec(t, spec1.CacheDisk, 80, "gp3")

	inst1, err := h.store.GetInstanceByName(ctx, spec1.Name)
	if err != nil || inst1.State != InstanceBooting || inst1.CacheDiskID == nil {
		t.Fatalf("AWS 首次扩容实例状态异常：%+v err=%v", inst1, err)
	}
	disk, err := h.store.GetCacheDisk(ctx, *inst1.CacheDiskID)
	if err != nil {
		t.Fatal(err)
	}
	assertDiskAttachedTo(t, disk, inst1.ID, "us-east-1a", "gp3")

	sr1 := h.enrollSimulatedRunner(spec1, 4, 8, 1)
	jobs := sr1.acquire()
	if len(jobs) != 1 || jobs[0].JobId != job1 {
		t.Fatalf("应领取 job1=%d，实际 %+v", job1, jobs)
	}
	sr1.completeSuccess(jobs[0].Ref)
	sr1.retire("idle")
	h.Advance(10 * time.Minute)
	mustReconcile(t, h)

	diskAfter1 := assertDiskStateAndFailures(t, h, disk.ID, CacheDiskIdle, 0)
	if diskAfter1.DiskType != "gp3" {
		t.Fatalf("AWS 解绑后空闲盘类型应保持 gp3：%+v", diskAfter1)
	}

	job2 := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	created = awsProv.Created()
	if len(created) != 2 {
		t.Fatalf("AWS 驱动应创建第 2 台实例，实际 %d", len(created))
	}
	assertReuseCacheDiskSpec(t, created[1].Spec, diskAfter1)

	sr2 := h.enrollSimulatedRunner(created[1].Spec, 4, 8, 1)
	jobs2 := sr2.acquire()
	if len(jobs2) != 1 || jobs2[0].JobId != job2 {
		t.Fatalf("应领取 job2=%d，实际 %+v", job2, jobs2)
	}
	sr2.completeSuccess(jobs2[0].Ref)
	sr2.retire("idle")
	h.Advance(10 * time.Minute)
	mustReconcile(t, h)

	if _, err := h.store.UpdateTemplateGuarded(ctx, tpl.ID, TemplateInput{
		ProviderID: prov.ID, Name: tpl.Name, ScaleMode: ScaleModeAuto,
		Platforms: tpl.Platforms, Executors: tpl.Executors, CPU: tpl.CPU, MemoryBytes: tpl.MemoryBytes,
		MaxJobs: tpl.MaxJobs, Spot: tpl.Spot, MaxInstances: tpl.MaxInstances,
		CacheDiskEnabled: true, CacheDiskSizeGB: 80,
		ProviderConfig: json.RawMessage(`{"cache_disk_type":"io2","zones":["us-east-1a"]}`),
	}, false); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)

	diskFinal, err := h.store.GetCacheDisk(ctx, disk.ID)
	if err != nil || diskFinal.State != CacheDiskDeleted {
		t.Fatalf("模板切换为 io2 后旧 gp3 缓存盘应被回收为 deleted：%+v err=%v", diskFinal, err)
	}
	if len(awsProv.DeletedDisks()) != 1 || awsProv.DeletedDisks()[0].Name != disk.Name {
		t.Fatalf("AWS 驱动应删除旧 gp3 缓存盘，实际 %+v", awsProv.DeletedDisks())
	}
}

func TestController_FastIdleEmptyQueueDrainsThenDeletesAndReleasesCacheDisk(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-fast-idle-a", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-fast-idle-disk",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci", "host"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		HourlyCostUSD:           0.20,
		MaxInstances:            3,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		FastIdleTimeoutSeconds:  60,
		MaxLifetimeSeconds:      21600,
		CacheDiskEnabled:        true,
		CacheDiskSizeGB:         60,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil || inst.CacheDiskID == nil {
		t.Fatalf("实例应已上线并绑定缓存盘：%+v err=%v", inst, err)
	}
	diskID := *inst.CacheDiskID

	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}
	sr.completeSuccess(jobs[0].Ref)

	// 固定时间戳，精准验证阈值边界：59s 不回收，60s 触发 draining。
	baseTime := h.Now()
	h.exec(`UPDATE cloud_instances SET created_at=$2, booted_at=$2 WHERE id=$1`, inst.ID, baseTime)
	h.exec(`UPDATE attempts SET finished_at=$2 WHERE runner_id=$1`, sr.id, baseTime)

	h.Advance(59 * time.Second)
	mustReconcile(t, h)
	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceOnline {
		t.Fatalf("未满 60s 不应触发快速回收：%+v err=%v", inst, err)
	}

	h.Advance(1 * time.Second)
	woke := h.hub.JobsChanged()
	mustReconcile(t, h)
	select {
	case <-woke:
	default:
		t.Fatal("快速空闲回收进入 draining 时应调用 hub.All 唤醒长轮询")
	}

	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceDraining || inst.TerminationReason != reasonQueueEmptyIdle {
		t.Fatalf("满 60s 应进入 draining/queue_empty_idle：%+v err=%v", inst, err)
	}
	var drain bool
	if err := h.db.QueryRow(ctx, `SELECT drain FROM runners WHERE id=$1`, sr.id).Scan(&drain); err != nil || !drain {
		t.Fatalf("排空时应置 runners.drain=true：drain=%v err=%v", drain, err)
	}
	acqResp := sr.acquireResp()
	if len(acqResp.Jobs) != 0 || !acqResp.Directives.GetTerminate() || !acqResp.Directives.GetDrain() {
		t.Fatalf("长轮询应立即收到 Terminate=true 与 Drain=true：%+v", acqResp)
	}
	if len(h.fake.Instances()) != 1 {
		t.Fatalf("首轮进入 draining 不应立即删除云端 VM，实际 %d", len(h.fake.Instances()))
	}

	mustReconcile(t, h)
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("下轮应销毁排空完成的 VM，残留 %+v", h.fake.Instances())
	}
	inst, err = h.store.GetInstance(ctx, inst.ID)
	if err != nil || inst.State != InstanceTerminated || inst.TerminationReason != reasonQueueEmptyIdle || !inst.BilledReported {
		t.Fatalf("销毁后应保留 queue_empty_idle 原因并完成结算：%+v err=%v", inst, err)
	}
	disk, err := h.store.GetCacheDisk(ctx, diskID)
	if err != nil || disk.State != CacheDiskIdle || disk.AttachedInstanceID != nil {
		t.Fatalf("销毁后缓存盘应释放回 idle：%+v err=%v", disk, err)
	}
}

func TestController_FastIdleRespectsPendingAndWaitingDAGDemand(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-fast-idle-dag", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-fast-idle-dag",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci", "host"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		MaxInstances:            3,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		FastIdleTimeoutSeconds:  60,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	seedJob := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 || jobs[0].JobId != seedJob {
		t.Fatalf("应领到初始 job=%d，实际 %+v", seedJob, jobs)
	}
	sr.completeSuccess(jobs[0].Ref)

	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	// 关闭全局扩容，避免后续添加异平台/匹配任务干扰本测试对回收决策的观察。
	if err := h.store.SetGlobalEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	h.Advance(2 * time.Minute)

	// (b) 存在匹配的 pending 任务：不触发快速回收。
	pendingID := h.addJobWithState(store.RunActive, store.JobPending, "linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	if got, _ := h.store.GetInstance(ctx, inst.ID); got.State != InstanceOnline {
		t.Fatalf("存在匹配 pending 任务时不应快速回收：%+v", got)
	}
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, pendingID)

	// (c) 存在同平台活跃 run 的 waiting 下游任务：不触发快速回收。
	waitingID := h.addJobWithState(store.RunActive, store.JobWaiting, "linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	if got, _ := h.store.GetInstance(ctx, inst.ID); got.State != InstanceOnline {
		t.Fatalf("存在同平台活跃 run 的 waiting 下游任务时不应快速回收：%+v", got)
	}
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, waitingID)

	// (d) 仅存在异平台、非 active run、或 Spot 不可接（effects=true）/规格超限任务：照常快速回收。
	h.addJobWithState(store.RunActive, store.JobWaiting, "windows/amd64", workflow.ExecutorHost, 4, 8, false)
	h.addJobWithState(store.RunCancelled, store.JobWaiting, "linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.addJobWithState(store.RunSucceeded, store.JobWaiting, "linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.addJobWithState(store.RunActive, store.JobWaiting, "linux/amd64", workflow.ExecutorOCI, 4, 8, true)
	h.addJobWithState(store.RunActive, store.JobWaiting, "linux/amd64", workflow.ExecutorOCI, 8, 16, false)

	mustReconcile(t, h)
	got, err := h.store.GetInstance(ctx, inst.ID)
	if err != nil || got.State != InstanceDraining || got.TerminationReason != reasonQueueEmptyIdle {
		t.Fatalf("仅存在异平台/非 active run/不兼容任务时应触发快速回收：%+v err=%v", got, err)
	}
}

func TestController_FastIdleResetsTimerOnAttemptFinishedAt(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-fast-idle-reset", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-fast-idle-reset",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		MaxInstances:            2,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		FastIdleTimeoutSeconds:  60,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}

	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	// 将 created_at 与 booted_at 回拨到 10 分钟前，然后完成任务刷新 attempts.finished_at。
	h.exec(`UPDATE cloud_instances SET created_at=$2, booted_at=$2 WHERE id=$1`, inst.ID, h.Now().Add(-10*time.Minute))
	sr.completeSuccess(jobs[0].Ref)

	h.Advance(30 * time.Second)
	mustReconcile(t, h)
	if got, _ := h.store.GetInstance(ctx, inst.ID); got.State != InstanceOnline {
		t.Fatalf("任务刚完成 30s 不应按 10m 前的 booted_at 误回收：%+v", got)
	}

	h.Advance(35 * time.Second)
	mustReconcile(t, h)
	got, err := h.store.GetInstance(ctx, inst.ID)
	if err != nil || got.State != InstanceDraining || got.TerminationReason != reasonQueueEmptyIdle {
		t.Fatalf("距 attempts.finished_at 满 65s 后应触发快速回收：%+v err=%v", got, err)
	}
}

func TestController_FastIdleDrainingWithConcurrentRunningJobWaitsBeforeDelete(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-fast-idle-race", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-fast-idle-race",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		MaxInstances:            2,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		FastIdleTimeoutSeconds:  60,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}

	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟并发窗口：Runner 刚领到任务（running=1）的同时控制器将其置为 draining(queue_empty_idle)。
	if err := h.store.DrainInstanceAndRunner(ctx, inst.ID, reasonQueueEmptyIdle); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)
	if len(h.fake.Instances()) != 1 {
		t.Fatalf("draining 且仍有运行中任务时绝不可强杀 VM，当前远端实例数=%d", len(h.fake.Instances()))
	}
	if got, _ := h.store.GetInstance(ctx, inst.ID); got.State != InstanceDraining {
		t.Fatalf("运行中任务未结束时实例应保持 draining：%+v", got)
	}

	sr.completeSuccess(jobs[0].Ref)
	mustReconcile(t, h)
	if len(h.fake.Instances()) != 0 {
		t.Fatalf("任务结束后应立即销毁 draining VM，残留 %+v", h.fake.Instances())
	}
	got, err := h.store.GetInstance(ctx, inst.ID)
	if err != nil || got.State != InstanceTerminated || got.TerminationReason != reasonQueueEmptyIdle {
		t.Fatalf("销毁后终态与原因异常：%+v err=%v", got, err)
	}
}

func TestController_FastIdleDisabledWhenZeroKeepsOfflineFallback(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-fast-idle-off", true, 5)
	h.addTemplate(TemplateInput{
		ProviderID:              prov.ID,
		Name:                    "linux-fast-idle-off",
		ScaleMode:               ScaleModeAuto,
		Platforms:               []string{"linux/amd64"},
		Executors:               []string{"oci"},
		CPU:                     4,
		MemoryBytes:             8 * testGiB,
		MaxJobs:                 1,
		Spot:                    true,
		MaxInstances:            2,
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		FastIdleTimeoutSeconds:  0,
		ProviderConfig:          json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)
	spec := h.fake.Created()[0].Spec
	sr := h.enrollSimulatedRunner(spec, 4, 8, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}
	sr.completeSuccess(jobs[0].Ref)

	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	// 队列已空、空闲已超 5 分钟，但心跳新鲜且 fast_idle_timeout_seconds=0 -> 不触发快速回收。
	h.Advance(5 * time.Minute)
	h.exec(`UPDATE runners SET last_seen_at=$2 WHERE id=$1`, sr.id, h.Now())
	mustReconcile(t, h)
	if got, _ := h.store.GetInstance(ctx, inst.ID); got.State != InstanceOnline {
		t.Fatalf("fast_idle_timeout_seconds=0 时在线空闲实例不应被快速回收：%+v", got)
	}

	// 心跳失联超过 15m 离线兜底后仍正常回收。
	h.Advance(16 * time.Minute)
	mustReconcile(t, h)
	got, err := h.store.GetInstance(ctx, inst.ID)
	if err != nil || got.State != InstanceTerminated || got.TerminationReason != reasonIdle {
		t.Fatalf("超过 15m 离线兜底时应按 idle 回收：%+v err=%v", got, err)
	}
}

func assertMonthlyUsageCost(t *testing.T, u MonthlyUsage, wantLaunches int, wantRuntime, wantExec int64, wantComp, wantLic, wantDisk, wantIP, wantTotal float64) {
	t.Helper()
	if u.Launches != wantLaunches || u.RuntimeSeconds != wantRuntime || u.ExecSeconds != wantExec {
		t.Fatalf("月度用量计数不符：got=(launches=%d runtime=%d exec=%d) want=(%d %d %d)",
			u.Launches, u.RuntimeSeconds, u.ExecSeconds, wantLaunches, wantRuntime, wantExec)
	}
	if absDiff(u.ComputeCostUSD, wantComp) > 1e-9 ||
		absDiff(u.LicenseCostUSD, wantLic) > 1e-9 ||
		absDiff(u.DiskCostUSD, wantDisk) > 1e-9 ||
		absDiff(u.IPCostUSD, wantIP) > 1e-9 ||
		absDiff(u.EstimatedCostUSD, wantTotal) > 1e-9 {
		t.Fatalf("月度拆项费用不符：got=(comp=%v lic=%v disk=%v ip=%v total=%v) want=(%v %v %v %v %v)",
			u.ComputeCostUSD, u.LicenseCostUSD, u.DiskCostUSD, u.IPCostUSD, u.EstimatedCostUSD,
			wantComp, wantLic, wantDisk, wantIP, wantTotal)
	}
}

func TestController_CostBreakdownExecSecondsAndCacheDiskBilling(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-cost-ctrl", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID:                prov.ID,
		Name:                      "win-cost-4c",
		ScaleMode:                 ScaleModeAuto,
		Platforms:                 []string{"windows/amd64"},
		Executors:                 []string{"host"},
		CPU:                       4,
		MemoryBytes:               16 * testGiB,
		MaxJobs:                   1,
		Spot:                      true,
		HourlyCostUSD:             0.18,
		OSLicensePerVCPUHourlyUSD: 0.046,
		DiskGBMonthlyUSD:          0.10,
		EphemeralIPHourlyUSD:      0.005,
		MinBillingSeconds:         60,
		MaxInstances:              2,
		IdleTimeoutSeconds:        600,
		FirstIdleTimeoutSeconds:   300,
		FastIdleTimeoutSeconds:    60,
		CacheDiskEnabled:          true,
		CacheDiskSizeGB:           100,
		ProviderConfig:            json.RawMessage(`{"zones":["us-central1-a"],"disk_size_gb":80,"disk_type":"pd-balanced"}`),
	})

	h.addPendingJob("windows/amd64", workflow.ExecutorHost, 4, 8, false)
	mustReconcile(t, h)
	spec := h.fake.Created()[0].Spec

	inst, err := h.store.GetInstanceByName(ctx, spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	if inst.CPU != 4 || inst.BootDiskSizeGB != 80 || inst.HourlyCostUSD != 0.18 ||
		inst.OSLicensePerVCPUHourlyUSD != 0.046 || inst.DiskGBMonthlyUSD != 0.10 ||
		inst.EphemeralIPHourlyUSD != 0.005 || inst.MinBillingSeconds != 60 || inst.CacheDiskID == nil {
		t.Fatalf("控制器建机写入的实例单价快照或缓存盘绑定不符：%+v", inst)
	}
	disk, err := h.store.GetCacheDisk(ctx, *inst.CacheDiskID)
	if err != nil || disk.DiskGBMonthlyUSD != 0.10 {
		t.Fatalf("控制器创建缓存盘单价快照不符：%+v err=%v", disk, err)
	}

	t0 := h.Now()
	h.exec(`UPDATE cloud_instances SET created_at=$2 WHERE id=$1`, inst.ID, t0)
	h.exec(`UPDATE cloud_cache_disks SET created_at=$2 WHERE id=$1`, disk.ID, t0)

	sr := h.enrollSimulatedRunner(spec, 4, 16, 1)
	jobs := sr.acquire()
	if len(jobs) != 1 {
		t.Fatalf("应领到 1 个 job，实际 %d", len(jobs))
	}
	sr.completeSuccess(jobs[0].Ref)

	job2ID := h.addPendingJob("windows/amd64", workflow.ExecutorHost, 4, 8, false)
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, job2ID)
	h.exec(`UPDATE attempts SET started_at=$2, finished_at=$3 WHERE runner_id=$1`, sr.id, t0.Add(60*time.Second), t0.Add(180*time.Second))
	h.exec(`INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, started_at, finished_at)
		VALUES ($1, 1, $2, 'req-exec-2', 'succeeded', $3, $4)`, job2ID, sr.id, t0.Add(200*time.Second), t0.Add(380*time.Second))

	h.Advance(600 * time.Second)
	h.exec(`UPDATE runners SET last_seen_at=$2 WHERE id=$1`, sr.id, h.Now())
	mustReconcile(t, h)
	mustReconcile(t, h)

	month := h.Now().UTC().Format("2006-01")
	usage, err := h.store.ListMonthlyUsage(ctx, month)
	if err != nil || len(usage) != 1 {
		t.Fatalf("实例回收后应写入 1 条月度用量：usage=%+v err=%v", usage, err)
	}
	wantComp := 0.18 * 600.0 / 3600.0
	wantLic := 4.0 * 0.046 * 600.0 / 3600.0
	wantBootDisk := 80.0 * 0.10 * 600.0 / (30.0 * 86400.0)
	wantIP := 0.005 * 600.0 / 3600.0
	wantInstTotal := wantComp + wantLic + wantBootDisk + wantIP
	assertMonthlyUsageCost(t, usage[0], 1, 600, 300, wantComp, wantLic, wantBootDisk, wantIP, wantInstTotal)

	h.Advance(3000 * time.Second)
	if err := h.store.MarkCacheDiskDeleting(ctx, disk.ID, "test-reclaim-bill"); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)

	gotDisk, err := h.store.GetCacheDisk(ctx, disk.ID)
	if err != nil || gotDisk.State != CacheDiskDeleted || !gotDisk.BilledReported {
		t.Fatalf("缓存盘销毁后应进入 deleted 且 billed_reported=true：%+v err=%v", gotDisk, err)
	}
	wantCacheDiskCost := 100.0 * 0.10 * 3600.0 / (30.0 * 86400.0)
	usage, err = h.store.ListMonthlyUsage(ctx, month)
	if err != nil || len(usage) != 1 {
		t.Fatalf("缓存盘入账后应合并在同一月度行：usage=%+v err=%v", usage, err)
	}
	assertMonthlyUsageCost(t, usage[0], 1, 600, 300, wantComp, wantLic, wantBootDisk+wantCacheDiskCost, wantIP, wantInstTotal+wantCacheDiskCost)

	var backfillDiskID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, disk_gb_monthly_usd, state, created_at, deleted_at, billed_reported
	) VALUES ($1,$2,'kiln-cache-backfill','us-central1-a','ref-bf',50,'pd-balanced',0.10,'deleted',$3,$4,false) RETURNING id`,
		prov.ID, tpl.ID, t0, t0.Add(7200*time.Second)).Scan(&backfillDiskID); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)
	gotBF, err := h.store.GetCacheDisk(ctx, backfillDiskID)
	if err != nil || !gotBF.BilledReported {
		t.Fatalf("reclaimInstances 应补结算未入账终态缓存盘：%+v err=%v", gotBF, err)
	}
	wantBFCost := 50.0 * 0.10 * 7200.0 / (30.0 * 86400.0)
	usage, err = h.store.ListMonthlyUsage(ctx, month)
	if err != nil || len(usage) != 1 {
		t.Fatalf("补结算缓存盘费后月度用量行数不符：%+v err=%v", usage, err)
	}
	assertMonthlyUsageCost(t, usage[0], 1, 600, 300, wantComp, wantLic, wantBootDisk+wantCacheDiskCost+wantBFCost, wantIP, wantInstTotal+wantCacheDiskCost+wantBFCost)
}

func absDiff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

func TestSortZonesByHealth(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-2 * time.Hour)
	expired := now.Add(-25 * time.Hour)

	zones := []string{"z-a", "z-b", "z-c", "z-d"}
	health := []ZoneHealth{
		// z-a: 1 stockout (score 2) + 1 preempt (score 3) = 5
		{Zone: "z-a", StockoutCount: 1, PreemptCount: 1, LastStockoutAt: &recent, LastPreemptAt: &recent},
		// z-b: 2 stockouts (score 4)
		{Zone: "z-b", StockoutCount: 2, LastStockoutAt: &recent},
		// z-c: 全部超过 24h 衰减窗口 -> score 0（与 z-d 同为 0，保持原序 z-c 在 z-d 前）
		{Zone: "z-c", StockoutCount: 10, PreemptCount: 5, LastStockoutAt: &expired, LastPreemptAt: &expired},
	}

	got := sortZonesByHealth(zones, health, now)
	want := []string{"z-c", "z-d", "z-b", "z-a"}
	if !slices.Equal(got, want) {
		t.Fatalf("sortZonesByHealth = %v，期望 %v", got, want)
	}
	if !slices.Equal(zones, []string{"z-a", "z-b", "z-c", "z-d"}) {
		t.Fatalf("sortZonesByHealth 不应修改输入切片：%v", zones)
	}
}

func (h *controllerHarness) addPendingJobForRepo(repoID int64, platform string, exec workflow.ExecutorKind, cpu float64, memGiB int64) int64 {
	h.t.Helper()
	n := h.seq.Add(1)
	h.exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency)
		VALUES ($1, 1, 1, 'org', $2, 'https://example.com/r.git', 8)
		ON CONFLICT (id) DO NOTHING`, repoID, fmt.Sprintf("repo-%d", repoID))
	var runID int64
	if err := h.db.QueryRow(h.t.Context(), `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'deadbeef', 'webhook', $2, 'active') RETURNING id`,
		repoID, fmt.Sprintf("run-repo-%d-%d", repoID, n)).Scan(&runID); err != nil {
		h.t.Fatal(err)
	}
	h.exec(`INSERT INTO run_reruns (run_id, rerun, state) VALUES ($1, 0, 'active')`, runID)
	spec := workflow.Spec{
		Platform:       platform,
		Executor:       exec,
		Container:      "alpine",
		CPU:            cpu,
		MemoryBytes:    memGiB * testGiB,
		Steps:          []workflow.StepSpec{{Name: "test", Run: "echo ok", Shell: "sh"}},
		TimeoutMinutes: 10,
	}
	var jobID int64
	if err := h.db.QueryRow(h.t.Context(), `INSERT INTO jobs (
		kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, priority, queued_at
	) VALUES ('normal', $1, $2, $2, $2, $3, $4, $5, 'pending', 1, now()) RETURNING id`,
		runID, fmt.Sprintf("job-repo-%d-%d", repoID, n), store.MustJSON(spec), platform, exec).Scan(&jobID); err != nil {
		h.t.Fatal(err)
	}
	return jobID
}

func TestController_SharedCacheDiskPoolRepoAffinityAndPoolCapEviction(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-pool-ctrl", true, 3)
	mkTpl := func(name string, cpu float64, cost float64, maxInst int) *CloudTemplate {
		t.Helper()
		return h.addTemplate(TemplateInput{
			ProviderID: prov.ID, Name: name, ScaleMode: ScaleModeAuto,
			Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
			CPU: cpu, MemoryBytes: int64(cpu) * 2 * testGiB, MaxJobs: 1,
			Spot: true, HourlyCostUSD: cost, MaxInstances: maxInst,
			CacheDiskEnabled: true, CacheDiskSizeGB: 80,
			ProviderConfig: json.RawMessage(`{"disk_type":"pd-balanced","zones":["us-central1-a"]}`),
		})
	}
	tpl2C := mkTpl("linux-2c", 2, 0.05, 2)
	tpl8C := mkTpl("linux-8c", 8, 0.20, 2)

	// 1. 2C 模板为 repo 9001 建机并执行完任务终止 -> 释放回 idle 且回填 last_repo_id = 9001。
	job1 := h.addPendingJobForRepo(9001, "linux/amd64", workflow.ExecutorOCI, 2, 4)
	mustReconcile(t, h)
	created := h.fake.Created()
	if len(created) != 1 || created[0].Spec.TemplateID != tpl2C.ID {
		t.Fatalf("应由 2C 模板建机：%+v", created)
	}
	disk1, err := h.store.GetCacheDiskByName(ctx, created[0].Spec.CacheDisk.Name)
	if err != nil || disk1.ArchKey != "linux/amd64" {
		t.Fatalf("新建盘应写入 arch_key=linux/amd64：%+v err=%v", disk1, err)
	}
	r1 := h.enrollSimulatedRunner(created[0].Spec, 2, 4, 1)
	acq1 := r1.acquire()
	if len(acq1) != 1 || acq1[0].JobId != job1 {
		t.Fatalf("2C Runner 应领到 job %d，实际 %+v", job1, acq1)
	}
	r1.completeSuccess(acq1[0].Ref)
	r1.retire("idle")
	mustReconcile(t, h)

	disk1After, err := h.store.GetCacheDisk(ctx, disk1.ID)
	if err != nil || disk1After.State != CacheDiskIdle || disk1After.LastRepoID == nil || *disk1After.LastRepoID != 9001 {
		t.Fatalf("2C 终止释放盘后应回 idle 且回填 last_repo_id=9001：%+v err=%v", disk1After, err)
	}

	// 再预置一块更新的 repo 9002 空闲盘，验证 8C 为 repo 9001 扩容时仍优先命中 2C 留下的 repo 9001 亲和盘。
	h.Advance(time.Minute)
	disk9002 := h.seedIdleCacheDisk(prov.ID, tpl8C.ID, "kiln-cache-9002-new", "us-central1-a", 80, "pd-balanced", h.Now())
	h.exec(`UPDATE cloud_cache_disks SET last_repo_id=9002 WHERE id=$1`, disk9002.ID)

	job2 := h.addPendingJobForRepo(9001, "linux/amd64", workflow.ExecutorOCI, 8, 16)
	mustReconcile(t, h)
	created = h.fake.Created()
	if len(created) != 2 || created[1].Spec.TemplateID != tpl8C.ID {
		t.Fatalf("应由 8C 模板建机：len=%d %+v", len(created), created)
	}
	assertReuseCacheDiskSpec(t, created[1].Spec, disk1After)

	// 2. 池上限淘汰：tpl2C(max=2) + tpl8C(max=2) 之和为 4，受 prov.MaxInstances=3 封顶；
	// 当前已有 1 块 attached (disk1) + 1 块 idle (disk9002)，再塞 2 块更老的 idle -> 总数 4 超 3，只淘汰最老 1 块 idle。
	old1 := h.seedIdleCacheDisk(prov.ID, tpl2C.ID, "kiln-cache-pool-old1", "us-central1-a", 80, "pd-balanced", h.Now().Add(-3*time.Hour))
	old2 := h.seedIdleCacheDisk(prov.ID, tpl8C.ID, "kiln-cache-pool-old2", "us-central1-a", 80, "pd-balanced", h.Now().Add(-2*time.Hour))
	mustReconcile(t, h)
	if got, _ := h.store.GetCacheDisk(ctx, old1.ID); got.State != CacheDiskDeleted {
		t.Fatalf("超出共享池上限的最老盘应被淘汰：%+v", got)
	}
	if got, _ := h.store.GetCacheDisk(ctx, old2.ID); got.State != CacheDiskIdle {
		t.Fatalf("在共享池上限 3 以内的盘应保留：%+v", got)
	}

	// 3. 停用创建者 tpl2C 的缓存盘后，只要同池 tpl8C 仍启用缓存盘，disk1 释放回 idle 仍兼容保留。
	if _, err := h.store.UpdateTemplateGuarded(ctx, tpl2C.ID, TemplateInput{
		ProviderID: prov.ID, Name: tpl2C.Name, ScaleMode: tpl2C.ScaleMode,
		Platforms: tpl2C.Platforms, Executors: tpl2C.Executors, CPU: tpl2C.CPU, MemoryBytes: tpl2C.MemoryBytes,
		MaxJobs: 1, Spot: true, HourlyCostUSD: tpl2C.HourlyCostUSD, MaxInstances: 2,
		CacheDiskEnabled: false, CacheDiskSizeGB: 0,
		ProviderConfig: tpl2C.ProviderConfig,
	}, false); err != nil {
		t.Fatal(err)
	}
	// 现在只有 tpl8C 启用缓存盘（max=2），释放 attached 实例后总数 3 裁剪至 2，disk1（最新）应保持 idle 而非因 tpl2C 停用被销毁。
	inst8C, err := h.store.GetInstanceByName(ctx, created[1].Spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	r2 := h.enrollSimulatedRunner(created[1].Spec, 8, 16, 1)
	acq2 := r2.acquire()
	if len(acq2) != 1 || acq2[0].JobId != job2 {
		t.Fatalf("8C Runner 应领到 job %d，实际 %+v", job2, acq2)
	}
	r2.completeSuccess(acq2[0].Ref)
	r2.retire("idle")
	h.Advance(time.Minute)
	mustReconcile(t, h)
	gotInst8C, _ := h.store.GetInstance(ctx, inst8C.ID)
	if gotInst8C.State != InstanceTerminated {
		t.Fatalf("8C 实例应已终止：%+v", gotInst8C)
	}
	if got, _ := h.store.GetCacheDisk(ctx, disk1.ID); got.State != CacheDiskIdle {
		t.Fatalf("同池 tpl8C 仍启用缓存盘时，disk1 释放应保持 idle：%+v", got)
	}
}

func TestController_ZoneHealthSortingAndPreemptRecording(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-zone-health", true, 5)
	tpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-zh", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1,
		Spot: true, HourlyCostUSD: 0.10, MaxInstances: 5,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a","us-central1-b","us-central1-c"]}`),
	})

	// 1. us-central1-a 缺货 -> 首轮自动回退至 us-central1-b 成功，同时记录 z-a stockout 与 z-b success。
	h.fake.SetStockoutZones("us-central1-a")
	_ = h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	mustReconcile(t, h)

	created := h.fake.Created()
	if len(created) != 1 || created[0].Result.Zone != "us-central1-b" {
		t.Fatalf("首轮应回退到 us-central1-b 建机：%+v", created)
	}
	health, err := h.store.ListZoneHealth(ctx, prov.ID, tpl.ID)
	if err != nil {
		t.Fatal(err)
	}
	byZone := map[string]ZoneHealth{}
	for _, zh := range health {
		byZone[zh.Zone] = zh
	}
	if byZone["us-central1-a"].StockoutCount != 1 || byZone["us-central1-b"].SuccessCount != 1 {
		t.Fatalf("首轮后健康度统计不符：%+v", byZone)
	}

	// 2. 模拟该 us-central1-b 实例被 Spot 抢占终止 -> 记录 z-b preempt_count = 1（故障分 3 > z-a 缺货分 2 > z-c 0）。
	inst1, err := h.store.GetInstanceByName(ctx, created[0].Spec.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.DrainInstanceAndRunner(ctx, inst1.ID, reasonPreempted); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)

	health, err = h.store.ListZoneHealth(ctx, prov.ID, tpl.ID)
	if err != nil {
		t.Fatal(err)
	}
	byZone = map[string]ZoneHealth{}
	for _, zh := range health {
		byZone[zh.Zone] = zh
	}
	if byZone["us-central1-b"].PreemptCount != 1 {
		t.Fatalf("抢占终止后应记录 us-central1-b preempt_count=1：%+v", byZone)
	}

	// 3. 解除缺货并再来一个任务：按健康分排序 CandidateZones 应为 [us-central1-c (0), us-central1-a (2), us-central1-b (3)]。
	h.fake.SetStockoutZones()
	mustReconcile(t, h)
	created = h.fake.Created()
	if len(created) != 2 {
		t.Fatalf("期望第 2 次建机，实际 %d", len(created))
	}
	wantOrder := []string{"us-central1-c", "us-central1-a", "us-central1-b"}
	if !slices.Equal(created[1].Spec.CandidateZones, wantOrder) {
		t.Fatalf("第 2 次建机 CandidateZones = %v，期望 %v", created[1].Spec.CandidateZones, wantOrder)
	}
	if created[1].Result.Zone != "us-central1-c" {
		t.Fatalf("第 2 次建机应落在最健康可用区 us-central1-c，实际 %s", created[1].Result.Zone)
	}
}

func TestController_SpotPreemptedJobFallbackToOnDemand(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-spot-fb", true, 5)
	spotTpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-spot", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1,
		Spot: true, HourlyCostUSD: 0.05, MaxInstances: 3,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	onDemandTpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-ondemand", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1,
		Spot: false, HourlyCostUSD: 0.25, MaxInstances: 1,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	// 写入一条已有 infra.preempted 历史 attempt 的 pending job。
	job1 := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	var rid int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runners (name, public_key) VALUES ('r-preempt-hist', '\x01') RETURNING id`).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	h.exec(`INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, error_class, started_at, finished_at)
		VALUES ($1, 1, $2, 'req-preempt-1', 'infra_error', 'infra.preempted', now() - interval '2 minute', now() - interval '1 minute')`,
		job1, rid)

	mustReconcile(t, h)
	created := h.fake.Created()
	if len(created) != 1 || created[0].Spec.TemplateID != onDemandTpl.ID || created[0].Spec.Spot {
		t.Fatalf("被抢占任务存在可用按需模板时应强制回退按需模板 %d，实际 %+v", onDemandTpl.ID, created)
	}

	// 再来第二个同样有 infra.preempted 历史的 job：按需模板已达 MaxInstances=1 -> 允许回退 Spot 不饿死。
	job2 := h.addPendingJob("linux/amd64", workflow.ExecutorOCI, 4, 8, false)
	h.exec(`INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, error_class, started_at, finished_at)
		VALUES ($1, 1, $2, 'req-preempt-2', 'infra_error', 'infra.preempted', now() - interval '2 minute', now() - interval '1 minute')`,
		job2, rid)

	mustReconcile(t, h)
	created = h.fake.Created()
	if len(created) != 2 || created[1].Spec.TemplateID != spotTpl.ID || !created[1].Spec.Spot {
		t.Fatalf("按需模板满载时应允许回退 Spot 模板 %d 不饿死，实际 %+v", spotTpl.ID, created)
	}
}

func seedHistoryForReuseTest(t *testing.T, h *controllerHarness, provID, tplID, repoID int64, now time.Time) (permRunnerID, pendingJobID int64) {
	t.Helper()
	ctx := t.Context()
	h.exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency)
		VALUES ($1, 1, 1, 'acme', 'reuse-demo', 'https://example.invalid/acme/reuse-demo.git', 8)`, repoID)

	for i := range 22 {
		bootDur := 40 * time.Second
		if i < 2 {
			bootDur = 300 * time.Second
		}
		createdAt := now.Add(-time.Duration(30-i) * time.Minute)
		bootedAt := createdAt.Add(bootDur)
		h.exec(`INSERT INTO cloud_instances (provider_id, template_id, name, zone, state, created_at, booted_at, terminated_at)
			VALUES ($1, $2, $3, 'us-central1-a', 'terminated', $4, $5, $6)`,
			provID, tplID, fmt.Sprintf("hist-inst-%d", i), createdAt, bootedAt, bootedAt.Add(time.Minute))
	}

	capJSON, err := json.Marshal(store.RunnerCapacity{
		Machine: store.Resources{CPU: 4, Memory: 8 * testGiB},
		MaxJobs: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO runners (name, public_key, state, last_seen_at)
		VALUES ('perm-reuse-1', '\x01', 'active', $1) RETURNING id`, now).Scan(&permRunnerID); err != nil {
		t.Fatal(err)
	}
	h.exec(`INSERT INTO ci_runners (runner_id, pool, ephemeral, spot, platforms, executors, capacity)
		VALUES ($1, 'default', false, false, ARRAY['linux/amd64'], ARRAY['oci','host'], $2)`,
		permRunnerID, capJSON)

	specJSON := json.RawMessage(`{"cpu":4,"memory_bytes":8589934592}`)
	for i := range 24 {
		dur := 90 * time.Second
		if i < 4 {
			dur = 600 * time.Second
		}
		var histRunID, histJobID int64
		if err := h.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
			VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-hist', 'webhook', $2, 'succeeded') RETURNING id`,
			repoID, fmt.Sprintf("hist-run-%d", i)).Scan(&histRunID); err != nil {
			t.Fatal(err)
		}
		if err := h.db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
			VALUES ('normal', $1, 'build', 'build', 'build', $2, 'linux/amd64', 'oci', 'succeeded') RETURNING id`,
			histRunID, specJSON).Scan(&histJobID); err != nil {
			t.Fatal(err)
		}
		fin := now.Add(-time.Duration(30-i) * time.Minute)
		h.exec(`INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, started_at, finished_at)
			VALUES ($1, 1, $2, $3, 'succeeded', $4, $5)`,
			histJobID, permRunnerID, fmt.Sprintf("hist-req-%d", i), fin.Add(-dur), fin)
	}

	var runRunningID, runningJobID, runningAttemptID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-running', 'webhook', 'run-running', 'active') RETURNING id`,
		repoID).Scan(&runRunningID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, started_at)
		VALUES ('normal', $1, 'build', 'build', 'build', $2, 'linux/amd64', 'oci', 'running', $3) RETURNING id`,
		runRunningID, specJSON, now.Add(-30*time.Second)).Scan(&runningJobID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, started_at)
		VALUES ($1, 1, $2, 'req-running', $3) RETURNING id`,
		runningJobID, permRunnerID, now.Add(-30*time.Second)).Scan(&runningAttemptID); err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE jobs SET current_attempt_id=$1 WHERE id=$2`, runningAttemptID, runningJobID)

	var pendingRunID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-pending', 'webhook', 'run-pending', 'active') RETURNING id`,
		repoID).Scan(&pendingRunID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
		VALUES ('normal', $1, 'build', 'build', 'build', $2, 'linux/amd64', 'oci', 'pending', $3) RETURNING id`,
		pendingRunID, specJSON, now.Add(-2*time.Minute)).Scan(&pendingJobID); err != nil {
		t.Fatal(err)
	}
	return permRunnerID, pendingJobID
}

func TestController_PolicyHistoryP50AndBootMedianReuse(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-reuse", true, 4)
	tpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-4c", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1,
		HourlyCostUSD: 0.24, MaxInstances: 4, QueueGraceSeconds: 60,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	now := h.now
	permRunnerID, pendingJobID := seedHistoryForReuseTest(t, h, prov.ID, tpl.ID, 7001, now)

	conn, err := h.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pass := &reconcilePass{c: h.ctrl, conn: conn, store: h.store.WithConn(conn)}
	cfgMaps, err := pass.loadConfigMaps(ctx)
	if err != nil {
		conn.Release()
		t.Fatal(err)
	}
	pendingDBJobs, err := cistore.QueryJobs(ctx, conn, `state='pending' AND kind='normal' ORDER BY `+cistore.QueueOrderSQL)
	if err != nil {
		conn.Release()
		t.Fatal(err)
	}
	planIn, err := pass.buildPlanInput(ctx, cfgMaps, pendingDBJobs)
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	if planIn.Policy != ScalePolicyBalanced {
		t.Fatalf("默认策略应为 balanced，实际 %q", planIn.Policy)
	}
	if len(planIn.Templates) != 1 || planIn.Templates[0].EstimatedBoot != 40*time.Second {
		t.Fatalf("模板 EstimatedBoot 应为 40s，实际 %+v", planIn.Templates)
	}
	if len(planIn.PendingJobs) != 1 || planIn.PendingJobs[0].EstimatedDuration != 90*time.Second {
		t.Fatalf("PendingJob EstimatedDuration 应为 90s，实际 %+v", planIn.PendingJobs)
	}
	if len(planIn.RunningJobs) != 1 || planIn.RunningJobs[0].RunnerID != permRunnerID ||
		planIn.RunningJobs[0].EstimatedTotal != 90*time.Second || planIn.RunningJobs[0].Elapsed != 30*time.Second {
		t.Fatalf("RunningJobs 估算不符：%+v", planIn.RunningJobs)
	}

	mustReconcile(t, h)
	if got := len(h.fake.Created()); got != 0 {
		t.Fatalf("balanced 复用抑制期间应不建机，实际建机 %d 台", got)
	}

	if err := h.store.SetScalePolicy(ctx, ScalePolicyFast); err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE jobs SET queued_at=$1 WHERE id=$2`, now, pendingJobID)
	mustReconcile(t, h)
	if got := len(h.fake.Created()); got != 1 {
		t.Fatalf("fast 策略应零宽限立即建机 1 台，实际 %d 台", got)
	}
}

// 4C8G 实测 7.8 GiB 全链路验证：非严格 4C/8GiB 任务规划开 4C8G、在途不重扩、上线实测 7.8 GiB 不重扩且不误触发快回；
// 严格 4C/8GiB（strict: true）任务则一致升档 8C16G。
func TestController_NominalTierFullLifecycle(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-tier-flow", true, 6)
	t4c8g := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-4c8g", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1, NominalCapacity: true, Spot: true,
		HourlyCostUSD: 0.12, MaxInstances: 4, QueueGraceSeconds: 0, FastIdleTimeoutSeconds: 60,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})
	t8c16g := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-8c16g", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 8, MemoryBytes: 16 * testGiB, MaxJobs: 1, NominalCapacity: true, Spot: true,
		HourlyCostUSD: 0.24, MaxInstances: 4, QueueGraceSeconds: 0,
		ProviderConfig: json.RawMessage(`{"zones":["us-central1-a"]}`),
	})

	const repoID = int64(7101)
	h.exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency)
		VALUES ($1, 1, 1, 'acme', 'tier-flow', 'https://example.invalid/acme/tier-flow.git', 8)`, repoID)
	var runID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-tier', 'webhook', 'run-tier-1', 'active') RETURNING id`,
		repoID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	var tierJobID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
		VALUES ('normal', $1, 'build-tier', 'build-tier', 'build-tier', '{"cpu":4,"memory_bytes":8589934592}', 'linux/amd64', 'oci', 'pending', $2) RETURNING id`,
		runID, h.now).Scan(&tierJobID); err != nil {
		t.Fatal(err)
	}

	mustReconcile(t, h)
	created := h.fake.Created()
	if len(created) != 1 || created[0].Spec.TemplateID != t4c8g.ID {
		t.Fatalf("非严格 4C/8GiB 应开启 4C8G 模板 %d，实际 %+v", t4c8g.ID, created)
	}

	// 启动中（booting）再次对账：在途容量应命中 4C8G，不得重复扩容。
	mustReconcile(t, h)
	if len(h.fake.Created()) != 1 {
		t.Fatalf("4C8G 在途启动中不应重复扩容，实际建机 %d 台", len(h.fake.Created()))
	}

	// 模拟 4C8G 上线并上报 7.8 GiB 实测容量 + Server 合并的 Nominal（尚未接单）：再次对账不得重扩，也不应被误判无需求快回。
	insts, err := h.store.ListActiveInstances(ctx)
	if err != nil || len(insts) != 1 {
		t.Fatalf("应存在 1 个活跃实例：%v %+v", err, insts)
	}
	real78 := 78 * testGiB / 10
	capJSON := store.MustJSON(store.RunnerCapacity{
		Machine: store.Resources{CPU: 4, Memory: real78},
		Limits:  map[string]store.Resources{"oci": {CPU: 4, Memory: real78}},
		MaxJobs: 1,
		Nominal: &store.Resources{CPU: 4, Memory: 8 * testGiB},
	})
	var runnerID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runners (name, public_key, state, last_seen_at)
		VALUES ($1, '\x01', 'active', $2) RETURNING id`, insts[0].Name, h.now).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}
	h.exec(`INSERT INTO ci_runners (runner_id, pool, ephemeral, spot, cloud_instance_id, platforms, executors, capacity)
		VALUES ($1, 'default', true, true, $2, ARRAY['linux/amd64'], ARRAY['oci','host'], $3)`,
		runnerID, insts[0].ID, capJSON)
	h.exec(`UPDATE cloud_instances SET runner_id=$1, state='online', booted_at=$2 WHERE id=$3`, runnerID, h.now, insts[0].ID)

	// 推进时钟超过 fast_idle_timeout_seconds(60s)：存在非严格 4C/8GiB 任务时，4C8G 不得重复扩容且保持 online（不误触发快回）。
	h.now = h.now.Add(90 * time.Second)
	h.exec(`UPDATE runners SET last_seen_at=$1 WHERE id=$2`, h.now, runnerID)
	mustReconcile(t, h)
	if len(h.fake.Created()) != 1 {
		t.Fatalf("上线实测 7.8 GiB 的 4C8G 标称机应覆盖 4C/8GiB 任务，不应重复扩容，实际 %d 台", len(h.fake.Created()))
	}
	var instState, termReason string
	if err := h.db.QueryRow(ctx, `SELECT state, termination_reason FROM cloud_instances WHERE id=$1`, insts[0].ID).Scan(&instState, &termReason); err != nil {
		t.Fatal(err)
	}
	if instState != string(InstanceOnline) || termReason != "" {
		t.Fatalf("存在非严格 4C/8GiB 任务时 4C8G 应保持 online 不被快回，实际 state=%q reason=%q", instState, termReason)
	}

	// 新增严格 4C/8GiB（strict: true）任务：跳过 4C8G，一致升档 8C16G。
	if _, err := h.db.Exec(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
		VALUES ('normal', $1, 'build-strict', 'build-strict', 'build-strict', '{"cpu":4,"memory_bytes":8589934592,"resources_strict":true}', 'linux/amd64', 'oci', 'pending', $2)`,
		runID, h.now); err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, h)
	created = h.fake.Created()
	if len(created) != 2 || created[1].Spec.TemplateID != t8c16g.ID {
		t.Fatalf("严格 4C/8GiB 应升档开启 8C16G 模板 %d，实际 %+v", t8c16g.ID, created)
	}

	// 非严格任务结束后仅剩严格 4C/8GiB 任务：4C8G 无法承接该严格任务且已超快回阈值，应触发 queue_empty_idle 排空。
	h.exec(`UPDATE jobs SET state='succeeded' WHERE id=$1`, tierJobID)
	h.now = h.now.Add(10 * time.Second)
	h.exec(`UPDATE runners SET last_seen_at=$1 WHERE id=$2`, h.now, runnerID)
	mustReconcile(t, h)
	if err := h.db.QueryRow(ctx, `SELECT state, termination_reason FROM cloud_instances WHERE id=$1`, insts[0].ID).Scan(&instState, &termReason); err != nil {
		t.Fatal(err)
	}
	if instState != string(InstanceDraining) || termReason != "queue_empty_idle" {
		t.Fatalf("仅剩严格 4C/8GiB 任务时 4C8G 应触发快回排空，实际 state=%q reason=%q", instState, termReason)
	}
}

func TestController_FourLevelDurationSigningExclusiveWarmDiskAndSpotHealth(t *testing.T) {
	t.Parallel()
	h := newControllerHarness(t)
	ctx := t.Context()

	if err := h.store.SetGlobalEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	prov := h.addProvider("gcp-p90", true, 4)
	tpl := h.addTemplate(TemplateInput{
		ProviderID: prov.ID, Name: "linux-4c-spot", ScaleMode: ScaleModeAuto,
		Platforms: []string{"linux/amd64"}, Executors: []string{"oci", "host"},
		CPU: 4, MemoryBytes: 8 * testGiB, MaxJobs: 1, NominalCapacity: true, Spot: true,
		HourlyCostUSD: 0.12, DiskGBMonthlyUSD: 0.10, MaxInstances: 2,
		CacheDiskEnabled: true, CacheDiskSizeGB: 50, FastIdleTimeoutSeconds: 60,
		ProviderConfig: json.RawMessage(`{"machine_type":"e2-standard-4","disk_type":"pd-balanced","zones":["us-central1-a"]}`),
	})

	now := h.now
	if err := h.store.RecordZoneSuccess(ctx, prov.ID, tpl.ID, "us-central1-a", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := h.store.RecordZoneSuccess(ctx, prov.ID, tpl.ID, "us-central1-a", now.Add(-50*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := h.store.RecordZoneSuccess(ctx, prov.ID, tpl.ID, "us-central1-a", now.Add(-40*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := h.store.RecordZonePreempt(ctx, prov.ID, tpl.ID, "us-central1-a", now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}

	const repoID = int64(7201)
	h.exec(`INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, max_concurrency)
		VALUES ($1, 1, 1, 'acme', 'p90', 'https://example.invalid/acme/p90.git', 8)`, repoID)
	h.exec(`INSERT INTO cloud_cache_disks (provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, arch_key, last_repo_id, state, last_used_at)
		VALUES ($1, $2, 'kiln-cache-warm-1', 'us-central1-a', 'projects/p/zones/us-central1-a/disks/kiln-cache-warm-1', 50, 'pd-balanced', 'linux/amd64', $3, 'idle', $4)`,
		prov.ID, tpl.ID, repoID, now.Add(-5*time.Minute))

	// 模拟已清理临时 Runner 后残留的 attempts（runner_id=NULL，但保留 machine_type='e2-standard-4'）
	var histRunID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-h', 'webhook', 'p90-hist', 'succeeded') RETURNING id`, repoID).Scan(&histRunID); err != nil {
		t.Fatal(err)
	}
	for i, durSec := range []int{150, 180, 210} {
		var jid int64
		if err := h.db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
			VALUES ('normal', $1, $2, 'build', 'build', '{"cpu":4,"memory_bytes":8589934592}', 'linux/amd64', 'oci', 'succeeded') RETURNING id`,
			histRunID, fmt.Sprintf("hist-%d", i)).Scan(&jid); err != nil {
			t.Fatal(err)
		}
		h.exec(`INSERT INTO attempts (job_id, epoch, runner_name, acquire_request_id, outcome, started_at, finished_at, runner_cpu, machine_type)
			VALUES ($1, 1, 'purged-eph', $2, 'succeeded', $3, $4, 4, 'e2-standard-4')`,
			jid, fmt.Sprintf("req-h-%d", i), now.Add(-24*time.Hour), now.Add(-24*time.Hour+time.Duration(durSec)*time.Second))
	}

	// 验证 host + signing 运行中任务被 loadRunnerSnapshots 正确计入 Exclusive（与 scheduler.exclusiveFilter 一致）
	var permRunnerID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runners (name, public_key, state, last_seen_at)
		VALUES ('perm-sign', '\x01', 'active', $1) RETURNING id`, now).Scan(&permRunnerID); err != nil {
		t.Fatal(err)
	}
	capJSON, _ := json.Marshal(store.RunnerCapacity{Machine: store.Resources{CPU: 4, Memory: 8 * testGiB}, MaxJobs: 2})
	h.exec(`INSERT INTO ci_runners (runner_id, pool, ephemeral, spot, platforms, executors, capacity)
		VALUES ($1, 'default', false, false, ARRAY['linux/amd64'], ARRAY['host','oci','signing'], $2)`, permRunnerID, capJSON)

	var activeRunID, signJobID, signAttID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO runs (repo_id, workflow, event, ref, sha, source, dedupe_key, state)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'sha-a', 'webhook', 'p90-act', 'active') RETURNING id`, repoID).Scan(&activeRunID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state)
		VALUES ('normal', $1, 'sign', 'sign', 'sign', '{"cpu":2,"memory_bytes":4294967296,"signing":{"key":"k"}}', 'linux/amd64', 'host', 'running') RETURNING id`,
		activeRunID).Scan(&signJobID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, started_at)
		VALUES ($1, 1, $2, 'req-sign', $3) RETURNING id`, signJobID, permRunnerID, now.Add(-20*time.Second)).Scan(&signAttID); err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE jobs SET current_attempt_id=$1 WHERE id=$2`, signAttID, signJobID)

	// 待排任务 1：命中 Level 1 (e2-standard-4 -> 180s)；待排任务 2：新任务名命中 Level 3 (repo, platform -> 180s)
	h.exec(`INSERT INTO jobs (kind, run_id, job_key, job_name, display_name, spec, platform, executor_kind, state, queued_at)
		VALUES
			('normal', $1, 'p1', 'build', 'build', '{"cpu":4,"memory_bytes":8589934592}', 'linux/amd64', 'oci', 'pending', $2),
			('normal', $1, 'p2', 'brand-new', 'brand-new', '{"cpu":2,"memory_bytes":4294967296}', 'linux/amd64', 'oci', 'pending', $2)`,
		activeRunID, now)

	conn, err := h.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	pass := &reconcilePass{c: h.ctrl, conn: conn, store: h.store.WithConn(conn)}
	cfgMaps, err := pass.loadConfigMaps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pendingDBJobs, err := cistore.QueryJobs(ctx, conn, `state='pending' AND kind='normal' ORDER BY `+cistore.QueueOrderSQL)
	if err != nil {
		t.Fatal(err)
	}
	planIn, err := pass.buildPlanInput(ctx, cfgMaps, pendingDBJobs)
	if err != nil {
		t.Fatal(err)
	}

	if len(planIn.WarmCacheDisks) != 1 || planIn.WarmCacheDisks[0].LastRepoID != repoID {
		t.Fatalf("应加载 1 块可用热盘且带仓库亲和，实际 %+v", planIn.WarmCacheDisks)
	}
	if len(planIn.Templates) != 1 || planIn.Templates[0].SpotPreemptRate != 0.25 || planIn.Templates[0].MachineSpec != "e2-standard-4" {
		t.Fatalf("模板应带 SpotPreemptRate=0.25 与 MachineSpec=e2-standard-4，实际 %+v", planIn.Templates)
	}
	if len(planIn.Runners) != 1 || planIn.Runners[0].Exclusive != 1 {
		t.Fatalf("host+signing 运行中任务应计入 Exclusive=1，实际 %+v", planIn.Runners)
	}
	if len(planIn.RunningJobs) != 1 || planIn.RunningJobs[0].EstimatedTotal != 180*time.Second {
		t.Fatalf("运行中 sign 任务应通过 Level 3 兜底得到 180s，实际 %+v", planIn.RunningJobs)
	}
	if len(planIn.PendingJobs) != 2 {
		t.Fatalf("期望 2 条 pending 任务，实际 %d", len(planIn.PendingJobs))
	}
	if got := planIn.PendingJobs[0].EstimatedDurationBySpec["e2-standard-4"]; got != 180*time.Second {
		t.Fatalf("build 任务 Level 1 (e2-standard-4) 应为 180s，实际 %s", got)
	}
	if got := planIn.PendingJobs[1].RepoPlatformDuration; got != 180*time.Second {
		t.Fatalf("brand-new 任务 Level 3 (repo, platform) 应为 180s，实际 %s", got)
	}
}
