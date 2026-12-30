package autoscale

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1/runnerv1connect"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/fakecloud"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/engine"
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
