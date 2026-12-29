package runnerapi

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

type seededCloudInstance struct {
	providerID int64
	templateID int64
	instanceID int64
	name       string
	token      string
}

func seedCloudInstanceToken(t *testing.T, h *harness, name string, spot bool, idleSec, firstIdleSec, maxLifeSec int) seededCloudInstance {
	t.Helper()
	ctx := t.Context()
	var provID, tplID, instID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, enabled, max_instances)
		VALUES ($1, 'gcp', true, 5) RETURNING id`, "prov-"+name).Scan(&provID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_templates (
		provider_id, name, pool, scale_mode, platforms, executors,
		cpu, memory_bytes, max_jobs, spot, hourly_cost_usd, max_instances,
		idle_timeout_seconds, first_idle_timeout_seconds, max_lifetime_seconds
	) VALUES ($1,$2,'default','auto','{linux/arm64}','{oci}',4,8589934592,2,$3,0.2,3,$4,$5,$6) RETURNING id`,
		provID, "tpl-"+name, spot, idleSec, firstIdleSec, maxLifeSec).Scan(&tplID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_instances (provider_id, template_id, name, state, spot)
		VALUES ($1,$2,$3,'booting',$4) RETURNING id`, provID, tplID, name, spot).Scan(&instID); err != nil {
		t.Fatal(err)
	}
	rawTok := "kiln-enroll-eph-" + name
	if _, err := h.db.Exec(ctx, `INSERT INTO enrollment_tokens (
		token_hash, pool, kind, expires_at, ephemeral, spot, bound_name, cloud_instance_id
	) VALUES ($1,'default','ci',now() + interval '10 minutes',true,$2,$3,$4)`,
		auth.HashEnrollToken(rawTok), spot, name, instID); err != nil {
		t.Fatal(err)
	}
	return seededCloudInstance{
		providerID: provID,
		templateID: tplID,
		instanceID: instID,
		name:       name,
		token:      rawTok,
	}
}

func enrollEphemeralRunner(t *testing.T, h *harness, seeded seededCloudInstance, state *runnerv1.RunnerState) (*testRunner, *runnerv1.EnrollResponse) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if state == nil {
		state = &runnerv1.RunnerState{
			Version:   "v1",
			Platforms: []string{"linux/arm64"},
			Executors: []string{"oci"},
		}
	}
	resp, err := h.client.Enroll(t.Context(), connect.NewRequest(&runnerv1.EnrollRequest{
		Token:     seeded.token,
		Name:      seeded.name,
		PublicKey: pub,
		State:     state,
	}))
	if err != nil {
		t.Fatalf("Enroll 弹性 Runner 失败：%v", err)
	}
	r := &testRunner{
		h:     h,
		id:    resp.Msg.RunnerId,
		name:  seeded.name,
		pool:  resp.Msg.Pool,
		priv:  priv,
		state: state,
	}
	ar, err := h.client.Authenticate(t.Context(), connect.NewRequest(r.authRequest(time.Now(), randNonce())))
	if err != nil {
		t.Fatalf("Authenticate 失败：%v", err)
	}
	r.token = ar.Msg.AccessToken
	return r, resp.Msg
}

func TestService_Enroll_ephemeralBoundNameAndInstanceOnline(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := t.Context()
	seeded := seedCloudInstanceToken(t, h, "kiln-eph-01", true, 600, 300, 21600)

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.client.Enroll(ctx, connect.NewRequest(&runnerv1.EnrollRequest{
		Token:     seeded.token,
		Name:      "wrong-runner-name",
		PublicKey: pub,
	}))
	if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "该注册令牌仅限用于指定 Runner 名称") {
		t.Fatalf("bound_name 不匹配应被拒绝，实际 err=%v", err)
	}

	r, resp := enrollEphemeralRunner(t, h, seeded, nil)
	if !resp.Ephemeral || !resp.Spot {
		t.Fatalf("EnrollResponse 应返回 ephemeral=true spot=true，实际 %+v", resp)
	}
	if resp.IdleTimeoutSeconds != 600 || resp.FirstIdleTimeoutSeconds != 300 || resp.MaxLifetimeSeconds != 21600 {
		t.Fatalf("EnrollResponse 超时配置异常：%+v", resp)
	}

	var (
		ephemeral  bool
		spot       bool
		ciInstID   *int64
		archivedAt *time.Time
	)
	if err := h.db.QueryRow(ctx, `SELECT ephemeral, spot, cloud_instance_id, archived_at FROM ci_runners WHERE runner_id=$1`, r.id).
		Scan(&ephemeral, &spot, &ciInstID, &archivedAt); err != nil {
		t.Fatal(err)
	}
	if !ephemeral || !spot || ciInstID == nil || *ciInstID != seeded.instanceID || archivedAt != nil {
		t.Fatalf("ci_runners 字段异常：eph=%v spot=%v inst=%v archived=%v", ephemeral, spot, ciInstID, archivedAt)
	}

	var (
		instState    string
		instRunnerID *int64
		bootedAt     *time.Time
	)
	if err := h.db.QueryRow(ctx, `SELECT state, runner_id, booted_at FROM cloud_instances WHERE id=$1`, seeded.instanceID).
		Scan(&instState, &instRunnerID, &bootedAt); err != nil {
		t.Fatal(err)
	}
	if instState != "online" || instRunnerID == nil || *instRunnerID != r.id || bootedAt == nil {
		t.Fatalf("cloud_instances 应推进至 online 并绑定 runner_id：state=%s runner=%v booted=%v", instState, instRunnerID, bootedAt)
	}
}

func TestService_Acquire_spotRejectsEffectsAndDirectivesTerminate(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := t.Context()
	seeded := seedCloudInstanceToken(t, h, "kiln-spot-01", true, 600, 300, 21600)
	r, _ := enrollEphemeralRunner(t, h, seeded, nil)

	effectJobID := h.pendingJob(func(j *jobRow) {
		j.spec.Effects = true
	})
	h.exec(`UPDATE jobs SET effects=true WHERE id=$1`, effectJobID)

	resp, err := r.acquire(1)
	if err != nil {
		t.Fatalf("Acquire：%v", err)
	}
	if len(resp.Jobs) != 0 {
		t.Fatalf("Spot Runner 不应领取 effects=true 的 job，实际领到 %d 个", len(resp.Jobs))
	}
	if resp.Directives.GetTerminate() || resp.Directives.GetDrain() {
		t.Fatalf("online 状态下不应下发 terminate/drain：%+v", resp.Directives)
	}

	h.exec(`UPDATE cloud_instances SET state='draining' WHERE id=$1`, seeded.instanceID)
	normalJobID := h.pendingJob()
	resp, err = r.acquire(1)
	if err != nil {
		t.Fatalf("Acquire：%v", err)
	}
	if len(resp.Jobs) != 0 {
		t.Fatalf("draining 云实例不应领取新 job，实际领到 %d 个", len(resp.Jobs))
	}
	if !resp.Directives.GetTerminate() || !resp.Directives.GetDrain() {
		t.Fatalf("draining 云实例应下发 terminate=true 与 drain=true：%+v", resp.Directives)
	}
	if s := h.job(normalJobID); s.State != store.JobPending {
		t.Fatalf("普通 job 应保持 pending，实际 %s", s.State)
	}

	h.exec(`UPDATE cloud_instances SET state='deleting' WHERE id=$1`, seeded.instanceID)
	resp, err = r.acquire(1)
	if err != nil {
		t.Fatalf("Acquire：%v", err)
	}
	if !resp.Directives.GetTerminate() || !resp.Directives.GetDrain() {
		t.Fatalf("deleting 云实例应下发 terminate=true 与 drain=true：%+v", resp.Directives)
	}

	for _, termState := range []string{"terminated", "failed"} {
		h.exec(`UPDATE cloud_instances SET state=$2 WHERE id=$1`, seeded.instanceID, termState)
		resp, err = r.acquire(1)
		if err != nil {
			t.Fatalf("Acquire(%s)：%v", termState, err)
		}
		if len(resp.Jobs) != 0 || !resp.Directives.GetTerminate() || !resp.Directives.GetDrain() {
			t.Fatalf("%s 云实例应拒绝领单并下发 terminate=true 与 drain=true：jobs=%d dir=%+v", termState, len(resp.Jobs), resp.Directives)
		}
	}
	_ = ctx
}

func TestService_Enroll_rejectsFailedOrTerminatedCloudInstance(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := t.Context()

	for _, badState := range []string{"failed", "terminated"} {
		t.Run(badState, func(t *testing.T) {
			name := "kiln-zombie-" + badState
			seeded := seedCloudInstanceToken(t, h, name, true, 600, 300, 21600)
			h.exec(`UPDATE cloud_instances SET state=$2 WHERE id=$1`, seeded.instanceID, badState)

			pub, _, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			_, err = h.client.Enroll(ctx, connect.NewRequest(&runnerv1.EnrollRequest{
				Token:     seeded.token,
				Name:      name,
				PublicKey: pub,
			}))
			if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "已失效或已终止") {
				t.Fatalf("%s 实例注册应被拒绝，实际 err=%v", badState, err)
			}

			var count int
			if err := h.db.QueryRow(ctx, `SELECT count(*) FROM runners WHERE name=$1`, name).Scan(&count); err != nil || count != 0 {
				t.Fatalf("拒绝注册后不应残留 runners 记录：count=%d err=%v", count, err)
			}
		})
	}
}

func TestService_Acquire_longPollWakesOnTerminate(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(o *harnessOpts) { o.longPoll = 5 * time.Second })
	seeded := seedCloudInstanceToken(t, h, "kiln-lp-term", false, 600, 300, 21600)
	r, _ := enrollEphemeralRunner(t, h, seeded, nil)

	type acquireRes struct {
		resp *runnerv1.AcquireResponse
		err  error
	}
	done := make(chan acquireRes, 1)
	go func() {
		resp, err := h.client.Acquire(waitCtx(t, 5*time.Second), withAuth(r.token, &runnerv1.AcquireRequest{
			State:       r.state,
			MaxJobs:     1,
			WaitSeconds: 5,
		}))
		if err != nil {
			done <- acquireRes{err: err}
			return
		}
		done <- acquireRes{resp: resp.Msg}
	}()

	time.Sleep(80 * time.Millisecond)
	h.exec(`UPDATE cloud_instances SET state='draining' WHERE id=$1`, seeded.instanceID)
	h.hub.All()

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("长轮询 Acquire 失败：%v", res.err)
		}
		if !res.resp.Directives.GetTerminate() || !res.resp.Directives.GetDrain() {
			t.Fatalf("长轮询唤醒后应收到 terminate=true, drain=true，实际 %+v", res.resp.Directives)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("长轮询未在云实例转 draining 后及时唤醒返回")
	}
}

func TestService_Retire(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := t.Context()
	seeded := seedCloudInstanceToken(t, h, "kiln-retire-01", true, 600, 300, 21600)
	r, _ := enrollEphemeralRunner(t, h, seeded, nil)

	woke := h.hub.JobsChanged()
	resp, err := h.client.Retire(ctx, withAuth(r.token, &runnerv1.RetireRequest{Reason: "first_idle"}))
	if err != nil {
		t.Fatalf("Retire：%v", err)
	}
	if !resp.Msg.Accepted {
		t.Fatal("Retire 应返回 accepted=true")
	}
	select {
	case <-woke:
	default:
		t.Fatal("Retire 提交后应调用 hub.All 唤醒弹性控制器")
	}

	var drain bool
	if err := h.db.QueryRow(ctx, `SELECT drain FROM runners WHERE id=$1`, r.id).Scan(&drain); err != nil || !drain {
		t.Fatalf("Retire 后 runners.drain 应为 true：drain=%v err=%v", drain, err)
	}
	var state, reason string
	if err := h.db.QueryRow(ctx, `SELECT state, termination_reason FROM cloud_instances WHERE id=$1`, seeded.instanceID).
		Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != "draining" || reason != "first_idle" {
		t.Fatalf("Retire 后云实例应为 draining/first_idle，实际 %s/%s", state, reason)
	}

	// 已有明确非空原因（如 first_idle / max_lifetime）时，后续普通 idle Retire 不能覆盖它。
	if _, err := h.client.Retire(ctx, withAuth(r.token, &runnerv1.RetireRequest{Reason: "idle"})); err != nil {
		t.Fatalf("Retire(idle)：%v", err)
	}
	if err := h.db.QueryRow(ctx, `SELECT termination_reason FROM cloud_instances WHERE id=$1`, seeded.instanceID).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != "first_idle" {
		t.Fatalf("已有原因 first_idle 不应被普通 idle 覆盖，实际 %q", reason)
	}

	// preempted 原因写入后可覆盖普通原因，且后续普通 idle Retire 不能覆盖它。
	if _, err := h.client.Retire(ctx, withAuth(r.token, &runnerv1.RetireRequest{Reason: "preempted"})); err != nil {
		t.Fatalf("Retire(preempted)：%v", err)
	}
	if _, err := h.client.Retire(ctx, withAuth(r.token, &runnerv1.RetireRequest{Reason: ""})); err != nil {
		t.Fatalf("Retire(empty)：%v", err)
	}
	if err := h.db.QueryRow(ctx, `SELECT termination_reason FROM cloud_instances WHERE id=$1`, seeded.instanceID).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != "preempted" {
		t.Fatalf("preempted 不应被默认 idle 覆盖，实际 %q", reason)
	}

	// 未认证调用应被拒绝。
	if _, err := h.client.Retire(ctx, connect.NewRequest(&runnerv1.RetireRequest{Reason: "idle"})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("未认证 Retire 应返回 Unauthenticated，实际 %v", err)
	}
}

func TestService_Complete_ephemeralJobsExecutedAndPreempted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := t.Context()
	seeded := seedCloudInstanceToken(t, h, "kiln-complete-01", true, 600, 300, 21600)
	r, _ := enrollEphemeralRunner(t, h, seeded, nil)

	_, ref1 := h.claimOne(r)
	manifest := h.putResult("dist", map[string]string{"out.txt": "ok"}, true)
	if err := r.complete(&runnerv1.CompleteRequest{
		Ref:                  ref1,
		Outcome:              runnerv1.Outcome_OUTCOME_SUCCEEDED,
		ResultManifestDigest: manifest,
	}); err != nil {
		t.Fatalf("Complete #1：%v", err)
	}

	var jobsExec int
	var reason string
	if err := h.db.QueryRow(ctx, `SELECT jobs_executed, termination_reason FROM cloud_instances WHERE id=$1`, seeded.instanceID).
		Scan(&jobsExec, &reason); err != nil {
		t.Fatal(err)
	}
	if jobsExec != 1 || reason != "" {
		t.Fatalf("首次完成后应为 jobs_executed=1 reason=''，实际 %d %q", jobsExec, reason)
	}

	job2, ref2 := h.claimOne(r)
	woke := h.hub.JobsChanged()
	if err := r.complete(&runnerv1.CompleteRequest{
		Ref:        ref2,
		Outcome:    runnerv1.Outcome_OUTCOME_INFRA_ERROR,
		ErrorClass: "infra.preempted",
		Message:    "Spot 抢占",
	}); err != nil {
		t.Fatalf("Complete #2：%v", err)
	}
	select {
	case <-woke:
	default:
		t.Fatal("Complete(infra.preempted) 应唤醒 hub")
	}
	if s := h.job(job2); s.State != store.JobPending {
		t.Fatalf("抢占错误后 job 应重新排队，实际 %s", s.State)
	}
	var drain bool
	if err := h.db.QueryRow(ctx, `SELECT drain FROM runners WHERE id=$1`, r.id).Scan(&drain); err != nil || !drain {
		t.Fatalf("Complete(infra.preempted) 应将临时 Runner 置为 drain=true：drain=%v err=%v", drain, err)
	}
	if err := h.db.QueryRow(ctx, `SELECT jobs_executed, termination_reason FROM cloud_instances WHERE id=$1`, seeded.instanceID).
		Scan(&jobsExec, &reason); err != nil {
		t.Fatal(err)
	}
	if jobsExec != 2 || reason != "preempted" {
		t.Fatalf("抢占完成后应为 jobs_executed=2 reason='preempted'，实际 %d %q", jobsExec, reason)
	}
}

func TestService_Enroll_resetsCacheDiskBootFailuresAndRefreshesLastUsed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := t.Context()

	oldUsed := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Microsecond)

	// 场景 1：已确认 attached 的缓存盘携带 boot_failures=1，实例 Enroll 后清零失败计数并刷新 last_used_at。
	seededAttached := seedCloudInstanceToken(t, h, "kiln-disk-attached", true, 600, 300, 21600)
	var attachedDiskID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, zone, provider_ref, size_gb, disk_type, state,
		attached_instance_id, boot_failures, last_used_at
	) VALUES ($1,$2,'kiln-cache-att-1','us-central1-a','projects/p/zones/us-central1-a/disks/kiln-cache-att-1',100,'pd-balanced','attached',$3,1,$4) RETURNING id`,
		seededAttached.providerID, seededAttached.templateID, seededAttached.instanceID, oldUsed).Scan(&attachedDiskID); err != nil {
		t.Fatal(err)
	}

	// 错误 bound_name 被拒绝时，不能修改缓存盘状态。
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.Enroll(ctx, connect.NewRequest(&runnerv1.EnrollRequest{
		Token:     seededAttached.token,
		Name:      "wrong-name",
		PublicKey: pub,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("错误名称应被拒绝，实际 err=%v", err)
	}
	var bf int
	var lastUsed time.Time
	var state string
	if err := h.db.QueryRow(ctx, `SELECT state, boot_failures, last_used_at FROM cloud_cache_disks WHERE id=$1`, attachedDiskID).Scan(&state, &bf, &lastUsed); err != nil {
		t.Fatal(err)
	}
	if state != "attached" || bf != 1 || !lastUsed.Equal(oldUsed) {
		t.Fatalf("拒绝 Enroll 时不应修改缓存盘：state=%s bf=%d lastUsed=%v", state, bf, lastUsed)
	}

	// 正常 Enroll 后，boot_failures 清零且 last_used_at 刷新，state 保持 attached。
	beforeEnroll := time.Now().UTC().Add(-time.Second)
	_, _ = enrollEphemeralRunner(t, h, seededAttached, nil)
	if err := h.db.QueryRow(ctx, `SELECT state, boot_failures, last_used_at FROM cloud_cache_disks WHERE id=$1`, attachedDiskID).Scan(&state, &bf, &lastUsed); err != nil {
		t.Fatal(err)
	}
	if state != "attached" || bf != 0 || !lastUsed.After(beforeEnroll) {
		t.Fatalf("attached 盘在 Enroll 后应清零 boot_failures 并刷新 last_used_at：state=%s bf=%d lastUsed=%v", state, bf, lastUsed)
	}

	// 场景 2：VM 秒级启动、Enroll 早于 CreateInstance 返回时，盘仍处于 creating 状态；
	// Enroll 仅清零 boot_failures 并刷新 last_used_at，不提前把 creating 改为 attached。
	seededCreating := seedCloudInstanceToken(t, h, "kiln-disk-creating", true, 600, 300, 21600)
	h.exec(`UPDATE cloud_instances SET state='creating' WHERE id=$1`, seededCreating.instanceID)
	var creatingDiskID int64
	if err := h.db.QueryRow(ctx, `INSERT INTO cloud_cache_disks (
		provider_id, template_id, name, size_gb, disk_type, state,
		attached_instance_id, boot_failures, last_used_at
	) VALUES ($1,$2,'kiln-cache-crt-1',100,'pd-balanced','creating',$3,1,$4) RETURNING id`,
		seededCreating.providerID, seededCreating.templateID, seededCreating.instanceID, oldUsed).Scan(&creatingDiskID); err != nil {
		t.Fatal(err)
	}
	beforeCreatingEnroll := time.Now().UTC().Add(-time.Second)
	_, _ = enrollEphemeralRunner(t, h, seededCreating, nil)
	if err := h.db.QueryRow(ctx, `SELECT state, boot_failures, last_used_at FROM cloud_cache_disks WHERE id=$1`, creatingDiskID).Scan(&state, &bf, &lastUsed); err != nil {
		t.Fatal(err)
	}
	if state != "creating" || bf != 0 || !lastUsed.After(beforeCreatingEnroll) {
		t.Fatalf("creating 盘在 Enroll 后应保持 creating 且清零 boot_failures、刷新 last_used_at：state=%s bf=%d lastUsed=%v", state, bf, lastUsed)
	}
}
