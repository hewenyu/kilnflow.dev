package admin

import (
	"bytes"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
	"github.com/hewenyu/kilnflow.dev/internal/cas"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/cistore"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
)

var dispatchTestFiles = map[string]string{
	".kiln/workflows/deploy.yml": `name: Deploy
on:
  workflow_dispatch:
    inputs:
      env:
        description: target environment
        type: choice
        required: true
        options: [staging, prod]
      dry:
        type: boolean
        default: "true"
jobs:
  build:
    runs-on: linux/amd64
    steps:
      - run: echo ok
`,
	".kiln/workflows/ci.yml": `name: CI
on: push
jobs:
  test:
    runs-on: linux/amd64
    steps:
      - run: echo test
`,
}

func TestRPC_DockerConnectionsLifecycleAndVerification(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	listResp, err := cl.ListDockerConnections(ctx, req(&apiv1.ListDockerConnectionsRequest{}))
	e.must(err)
	if len(listResp.Msg.Connections) != 1 || listResp.Msg.Connections[0].Status != DockerStatusUnconfigured {
		t.Fatalf("初始 Docker 状态 = %+v", listResp.Msg.Connections)
	}

	_, err = cl.SaveDockerConnection(ctx, req(&apiv1.SaveDockerConnectionRequest{
		Account: testAccount, Username: "bob", Namespace: "team-ns",
	}))
	wantCode(t, "首次缺少 token", err, connect.CodeInvalidArgument)

	const secretTok = "dckr_pat_super_secret_value_1"
	saveResp, err := cl.SaveDockerConnection(ctx, req(&apiv1.SaveDockerConnectionRequest{
		Account: testAccount, Username: "bob", Namespace: "team-ns", RefPolicy: []string{"refs/tags/v*"}, Token: secretTok,
	}))
	e.must(err)
	if !saveResp.Msg.EnvCreated || saveResp.Msg.TokenKept || saveResp.Msg.Connection.Status != DockerStatusSaved || !saveResp.Msg.Connection.TokenSet {
		t.Fatalf("首次保存返回 = %+v", saveResp.Msg)
	}
	if raw, _ := json.Marshal(saveResp.Msg); bytes.Contains(raw, []byte(secretTok)) {
		t.Fatalf("SaveDockerConnection 响应泄露了 token：%s", raw)
	}

	beforeMeta := e.secretMeta(dockerScope, DockerTokenSecret)
	updResp, err := cl.SaveDockerConnection(ctx, req(&apiv1.SaveDockerConnectionRequest{
		Account: testAccount, Username: "bob", Namespace: "team-ns2", KeepToken: true,
	}))
	e.must(err)
	if updResp.Msg.EnvCreated || !updResp.Msg.TokenKept || !slices.Equal(updResp.Msg.ChangedFields, []string{DockerNamespaceVar}) {
		t.Fatalf("保旧编辑返回 = %+v", updResp.Msg)
	}
	afterMeta := e.secretMeta(dockerScope, DockerTokenSecret)
	if afterMeta.Version != beforeMeta.Version {
		t.Fatalf("保旧令牌不应改变 secret version：%d != %d", afterMeta.Version, beforeMeta.Version)
	}

	_, err = cl.SaveDockerConnection(ctx, req(&apiv1.SaveDockerConnectionRequest{
		Account: testAccount, Username: "bob", Namespace: "team-ns2", KeepToken: true, Token: "dckr_pat_2",
	}))
	wantCode(t, "keep_token 与 token 冲突", err, connect.CodeInvalidArgument)

	// 已有 docker-release 时传入不同的 ref_policy 必须明确报错（不能静默忽略）
	_, err = cl.SaveDockerConnection(ctx, req(&apiv1.SaveDockerConnectionRequest{
		Account: testAccount, Username: "bob", Namespace: "team-ns2", RefPolicy: []string{"refs/tags/v2.*"}, KeepToken: true,
	}))
	wantCode(t, "已有 docker-release 修改 ref_policy 应拒绝", err, connect.CodeInvalidArgument)

	e.exec(`INSERT INTO image_publishes (name, version, digest, job_id, username, password_secret_version)
		VALUES ('docker.io/team-ns2/app', 'v1.2.3', 'sha256:aaa', 1, 'bob', $1)`, afterMeta.Version)
	listResp, err = cl.ListDockerConnections(ctx, req(&apiv1.ListDockerConnectionsRequest{Account: strings.ToUpper(testAccount)}))
	e.must(err)
	c := listResp.Msg.Connections[0]
	if c.Status != DockerStatusVerified || c.Verified == nil || c.Verified.Image != "docker.io/team-ns2/app" || c.Verified.Version != "v1.2.3" {
		t.Fatalf("推送验证后状态 = %+v", c)
	}
	if raw, _ := json.Marshal(c); bytes.Contains(raw, []byte(secretTok)) {
		t.Fatalf("ListDockerConnections 响应泄露了 token：%s", raw)
	}

	_, err = cl.SaveDockerConnection(ctx, req(&apiv1.SaveDockerConnectionRequest{
		Account: testAccount, Username: "bob", Namespace: "team-ns2", Token: "dckr_pat_rotated_2",
	}))
	e.must(err)
	listResp, err = cl.ListDockerConnections(ctx, req(&apiv1.ListDockerConnectionsRequest{Account: testAccount}))
	e.must(err)
	if listResp.Msg.Connections[0].Status != DockerStatusSaved || listResp.Msg.Connections[0].Verified != nil {
		t.Fatalf("轮换 token 后应回退为 saved：%+v", listResp.Msg.Connections[0])
	}

	e.must(e.svc.SetVariable(ctx, dockerScope, "EXTRA_VAR", "keep", testActor))
	delResp, err := cl.DeleteDockerConnection(ctx, req(&apiv1.DeleteDockerConnectionRequest{Account: testAccount}))
	e.must(err)
	if delResp.Msg.Environment != DockerEnvName {
		t.Fatalf("DeleteDockerConnection = %+v", delResp.Msg)
	}
	listResp, err = cl.ListDockerConnections(ctx, req(&apiv1.ListDockerConnectionsRequest{Account: testAccount}))
	e.must(err)
	if listResp.Msg.Connections[0].Status != DockerStatusUnconfigured || listResp.Msg.Connections[0].ExtraCount != 1 {
		t.Fatalf("删除后应为 unconfigured 且保留 extra_count=1：%+v", listResp.Msg.Connections[0])
	}
}

func TestRPC_ReposAndDispatchWorkflowsAndRerunKeep(t *testing.T) {
	t.Parallel()
	e := newEnvWith(t, envOpts{github: true, files: dispatchTestFiles})
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	e.addRepo(502, "archived-repo")
	e.exec(`UPDATE repos SET active=false WHERE id=502`)
	e.must(store.SaveSyncStatus(ctx, e.db, &store.SyncStatus{At: time.Now(), Actor: "alice", Installations: 1, Repos: 2}))
	reposResp, err := cl.ListRepos(ctx, req(&apiv1.ListReposRequest{Query: "demo", ActiveOnly: true}))
	e.must(err)
	if len(reposResp.Msg.Repos) != 1 || reposResp.Msg.Repos[0].FullName != testRepo || reposResp.Msg.LastSync == nil || reposResp.Msg.LastSync.Actor != "alice" {
		t.Fatalf("ListRepos = %+v", reposResp.Msg)
	}

	dwResp, err := cl.ListDispatchWorkflows(ctx, req(&apiv1.ListDispatchWorkflowsRequest{Repo: testRepo}))
	e.must(err)
	if dwResp.Msg.Repo != testRepo || dwResp.Msg.DefaultBranch != "main" || len(dwResp.Msg.Workflows) != 2 {
		t.Fatalf("ListDispatchWorkflows = %+v", dwResp.Msg)
	}
	var deployWf *apiv1.DispatchWorkflow
	for _, w := range dwResp.Msg.Workflows {
		if w.File == "deploy.yml" {
			deployWf = w
		}
	}
	if deployWf == nil || !deployWf.Dispatchable || len(deployWf.Inputs) != 2 || !deployWf.Inputs[0].Required {
		t.Fatalf("deploy workflow = %+v", deployWf)
	}

	dispResp, err := cl.Dispatch(ctx, req(&apiv1.DispatchRequest{
		Repo: testRepo, Workflow: "deploy.yml", Ref: "main", Inputs: map[string]string{"env": "prod"}, RequestId: "req-rerun-keep",
	}))
	e.must(err)
	dispRun := dispResp.Msg.RunId
	e.exec(`UPDATE runs SET state='failed', finished_at=now() WHERE id=$1`, dispRun)
	e.exec(`UPDATE jobs SET state='failed', finished_at=now() WHERE run_id=$1`, dispRun)

	rrResp, err := cl.RerunRun(ctx, req(&apiv1.RerunRunRequest{Id: dispRun, Mode: "failed", KeepOnFailure: true}))
	e.must(err)
	if rrResp.Msg.Rerun != 1 {
		t.Fatalf("RerunRun = %+v", rrResp.Msg)
	}
	var kept int
	e.must(e.db.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE run_id=$1 AND rerun=1 AND keep_on_failure=true`, dispRun).Scan(&kept))
	if kept == 0 {
		t.Fatalf("RerunRun(keep_on_failure=true) 未写入 jobs.keep_on_failure")
	}

	var rerun1JobID int64
	e.must(e.db.QueryRow(ctx, `SELECT id FROM jobs WHERE run_id=$1 AND rerun=1 LIMIT 1`, dispRun).Scan(&rerun1JobID))
	e.exec(`UPDATE runs SET state='failed', finished_at=now() WHERE id=$1`, dispRun)
	e.exec(`UPDATE jobs SET state='failed', finished_at=now() WHERE run_id=$1 AND rerun=1`, dispRun)
	rjResp, err := cl.RerunJob(ctx, req(&apiv1.RerunJobRequest{JobId: rerun1JobID, KeepOnFailure: true}))
	e.must(err)
	if rjResp.Msg.Rerun != 2 {
		t.Fatalf("RerunJob = %+v", rjResp.Msg)
	}
	e.must(e.db.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE run_id=$1 AND rerun=2 AND keep_on_failure=true`, dispRun).Scan(&kept))
	if kept == 0 {
		t.Fatalf("RerunJob(keep_on_failure=true) 未写入 jobs.keep_on_failure")
	}
}

func TestRPC_ListRunsAndGetRunExtended(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	r1 := e.addRun(runOpts{state: store.RunSucceeded})
	r2 := e.addRun(runOpts{state: store.RunFailed})
	e.exec(`UPDATE runs SET sender_login='alice', workflow='deploy.yml', workflow_name='Deploy', ref='refs/heads/main', finished_at=now(), event='pull_request', pr_number=42 WHERE id=$1`, r2)

	runsResp, err := cl.ListRuns(ctx, req(&apiv1.ListRunsRequest{Repo: "dem", State: "failed", Workflow: "deploy", Ref: "main", Actor: "ALICE", Limit: 1}))
	e.must(err)
	if len(runsResp.Msg.Runs) != 1 || runsResp.Msg.Runs[0].Id != r2 || runsResp.Msg.Runs[0].PrNumber != 42 || runsResp.Msg.Runs[0].WorkflowName != "Deploy" {
		t.Fatalf("ListRuns 筛选 = %+v", runsResp.Msg)
	}
	page1, err := cl.ListRuns(ctx, req(&apiv1.ListRunsRequest{Limit: 1}))
	e.must(err)
	if !page1.Msg.HasMore || page1.Msg.NextBefore != r2 {
		t.Fatalf("ListRuns 分页 = %+v (r1=%d r2=%d)", page1.Msg, r1, r2)
	}

	e.exec(`INSERT INTO merge_queue (repo_id, pr_number, state, head_sha, enqueued_by, status, base_ref) VALUES ($1, 42, 'queued', 'abc123', 'alice', 'waiting', 'main')`, testRepoID)
	e.exec(`INSERT INTO audit_log (actor, action, detail) VALUES ('alice', 'run.dispatch', $1)`, store.MustJSON(map[string]any{"run_id": r2}))
	j1 := e.addJob(jobOpts{runID: r2, key: "build", state: store.JobRunning})
	j2 := e.addJob(jobOpts{runID: r2, key: "test", state: store.JobWaiting})
	e.exec(`UPDATE jobs SET needs=ARRAY[$1::bigint], environment='prod' WHERE id=$2`, j1, j2)

	runResp, err := cl.GetRun(ctx, req(&apiv1.GetRunRequest{Id: r2}))
	e.must(err)
	if runResp.Msg.MergeQueue == nil || runResp.Msg.MergeQueue.Pr != 42 || runResp.Msg.MergeQueue.Position != 1 {
		t.Fatalf("GetRun merge_queue = %+v", runResp.Msg.MergeQueue)
	}
	if len(runResp.Msg.Activity) != 1 || len(runResp.Msg.Reruns) != 1 {
		t.Fatalf("GetRun activity=%d reruns=%d", len(runResp.Msg.Activity), len(runResp.Msg.Reruns))
	}
	var gotJ2 *apiv1.Job
	for _, j := range runResp.Msg.Jobs {
		if j.Id == j2 {
			gotJ2 = j
		}
	}
	if gotJ2 == nil || !slices.Equal(gotJ2.WaitingOn, []string{"build"}) || gotJ2.Environment != "prod" {
		t.Fatalf("GetRun job2 = %+v", gotJ2)
	}
	badRerun := int32(9)
	_, err = cl.GetRun(ctx, req(&apiv1.GetRunRequest{Id: r2, Rerun: &badRerun}))
	wantCode(t, "GetRun 无效 rerun", err, connect.CodeNotFound)
}

func TestRPC_GetJobOutputsReleaseAndLogs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	keys := auth.NewKeys([]byte("token-key"), []byte("cas-key"), testAdminToken)
	e.svc.keys = keys
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	r2 := e.addRun(runOpts{state: store.RunFailed})
	j1 := e.addJob(jobOpts{runID: r2, key: "build", state: store.JobRunning})

	now := time.Now()
	runnerID := e.addRunner("mini", runnerOpts{lastSeen: &now})
	attemptID := e.addAttempt(j1, runnerID, "")
	e.appendLog(attemptID, "hello log line\n")
	payload := []byte("artifact-binary-data")
	blobDigest := e.putBlob(payload)
	omDigest := e.putJSON(&cas.OutputManifest{
		Schema: "kiln.output.v1",
		Files:  []cas.FileEntry{{Path: "bin/app", Digest: blobDigest, Size: int64(len(payload)), Exec: true}},
	})
	rmDigest := e.putJSON(&cas.ResultManifest{
		Schema:  "kiln.result.v1",
		Outputs: map[string]string{"dist": omDigest},
	})
	e.exec(`UPDATE jobs SET result_manifest=$1 WHERE id=$2`, rmDigest, j1)

	jobResp, err := cl.GetJob(ctx, req(&apiv1.GetJobRequest{Id: j1}))
	e.must(err)
	if jobResp.Msg.Job.Id != j1 || len(jobResp.Msg.Attempts) != 1 || jobResp.Msg.Outputs == nil || len(jobResp.Msg.Outputs.Outputs) != 1 {
		t.Fatalf("GetJob = %+v", jobResp.Msg)
	}
	if got := jobResp.Msg.Outputs.Outputs[0].Files[0]; got.Path != "bin/app" || got.Mode != 0o755 || got.Missing {
		t.Fatalf("GetJob output file = %+v", got)
	}

	dlResp, err := cl.GetJobOutputDownloadURL(ctx, req(&apiv1.GetJobOutputDownloadURLRequest{JobId: j1, Output: "dist", Path: "bin/app"}))
	e.must(err)
	if dlResp.Msg.Filename != "app" || dlResp.Msg.Digest != blobDigest || dlResp.Msg.SizeBytes != int64(len(payload)) {
		t.Fatalf("GetJobOutputDownloadURL = %+v", dlResp.Msg)
	}
	parsedURL, err := url.Parse(dlResp.Msg.Url)
	e.must(err)
	if !keys.CheckCASSig(parsedURL.Query().Get("op"), blobDigest, parsedURL.Query().Get("exp"), parsedURL.Query().Get("sig")) {
		t.Fatalf("预签名 CAS URL 校验失败：%s", dlResp.Msg.Url)
	}

	pubJob := e.addJob(jobOpts{runID: r2, key: "publish", kind: "publish", state: store.JobSucceeded})
	e.exec(`INSERT INTO releases (job_id, run_id, source_repo_id, target_repo, tag, state, stage, progress) VALUES ($1, $2, $3, $4, 'v1.0.0', 'succeeded', 'done', '{}')`, pubJob, r2, testRepoID, testRepo)
	e.exec(`INSERT INTO release_targets (job_id, seq, kind, name, target, state, detail) VALUES
		($1, 1, 'npm', '@acme/pkg', 'https://registry.npmjs.org/', 'committed', '{"package":"@acme/pkg","version":"1.0.0","tarball":"https://registry.npmjs.org/@acme/pkg/-/pkg-1.0.0.tgz"}'),
		($1, 2, 'upload', 'cdn', 'https://cdn.example.com', 'committed', '{"assets":[{"name":"a","url":"javascript:alert(1)"}]}')`, pubJob)
	pubResp, err := cl.GetJob(ctx, req(&apiv1.GetJobRequest{Id: pubJob}))
	e.must(err)
	if pubResp.Msg.Release == nil || len(pubResp.Msg.Release.Targets) != 2 {
		t.Fatalf("发布 job GetJob = %+v", pubResp.Msg.Release)
	}
	if pubResp.Msg.Release.Targets[0].Url != "https://www.npmjs.com/package/@acme/pkg/v/1.0.0" {
		t.Fatalf("npm URL = %q", pubResp.Msg.Release.Targets[0].Url)
	}
	if strings.Contains(pubResp.Msg.Release.Targets[1].DetailJson, "javascript:") {
		t.Fatalf("不安全的 javascript: URL 应被清洗：%s", pubResp.Msg.Release.Targets[1].DetailJson)
	}

	logResp, err := cl.GetJobLog(ctx, req(&apiv1.GetJobLogRequest{JobId: j1, Tail: true}))
	e.must(err)
	if string(logResp.Msg.Data) != "hello log line\n" || logResp.Msg.JobState != "running" || logResp.Msg.AttemptId != attemptID || logResp.Msg.CurrentAttemptId != attemptID {
		t.Fatalf("GetJobLog = %+v", logResp.Msg)
	}
}

func TestRPC_RunnersAndCrossRepoMergeQueue(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	var providerID, templateID, instID int64
	e.must(e.db.QueryRow(ctx, `INSERT INTO cloud_providers (name, kind, enabled, max_instances)
		VALUES ('gcp-1', 'gcp', true, 5) RETURNING id`).Scan(&providerID))
	e.must(e.db.QueryRow(ctx, `INSERT INTO cloud_templates (provider_id, name, pool, scale_mode, platforms, executors, cpu, memory_bytes)
		VALUES ($1, 'linux-spot', 'elastic', 'auto', ARRAY['linux/amd64'], ARRAY['host'], 4, 8589934592) RETURNING id`, providerID).Scan(&templateID))
	e.must(e.db.QueryRow(ctx, `INSERT INTO cloud_instances (provider_id, template_id, name, zone, state, spot)
		VALUES ($1, $2, 'vm-booting-1', 'us-central1-a', 'booting', true) RETURNING id`, providerID, templateID).Scan(&instID))

	now := time.Now()
	old := now.Add(-10 * time.Minute)
	r1 := e.addRunner("elastic-1", runnerOpts{pool: "elastic", lastSeen: &now})
	e.exec(`UPDATE ci_runners SET ephemeral=true, spot=true, cloud_instance_id=$2 WHERE runner_id=$1`, r1, instID)
	_ = e.addRunner("static-off", runnerOpts{lastSeen: &old})

	ciRunners, err := cistore.ListCIRunners(ctx, e.db, store.RunnerFilter{Name: "elastic-1"})
	e.must(err)
	if len(ciRunners) != 1 || ciRunners[0].CloudInstanceID == nil || *ciRunners[0].CloudInstanceID != instID {
		t.Fatalf("cistore.CIRunner.CloudInstanceID 未正确扫描：%+v", ciRunners)
	}

	lrResp, err := cl.ListRunners(ctx, req(&apiv1.ListRunnersRequest{State: "online", Pool: "elastic"}))
	e.must(err)
	if len(lrResp.Msg.Runners) != 1 || !lrResp.Msg.Runners[0].Ephemeral || !lrResp.Msg.Runners[0].Spot || lrResp.Msg.Runners[0].CloudInstanceId != instID {
		t.Fatalf("ListRunners = %+v", lrResp.Msg.Runners)
	}
	if len(lrResp.Msg.BootingElastic) != 1 || lrResp.Msg.BootingElastic[0].Name != "vm-booting-1" {
		t.Fatalf("BootingElastic = %+v", lrResp.Msg.BootingElastic)
	}

	grResp, err := cl.GetRunner(ctx, req(&apiv1.GetRunnerRequest{Name: "elastic-1"}))
	e.must(err)
	if grResp.Msg.Runner.Name != "elastic-1" || grResp.Msg.Runner.CloudInstanceId != instID || grResp.Msg.DefaultUpgradeRegistry == "" {
		t.Fatalf("GetRunner = %+v", grResp.Msg)
	}
	_, err = cl.GetRunner(ctx, req(&apiv1.GetRunnerRequest{Name: "missing"}))
	wantCode(t, "GetRunner 不存在", err, connect.CodeNotFound)

	e.addRepo(502, "second")
	e.exec(`INSERT INTO merge_queue (repo_id, pr_number, state, base_ref) VALUES ($1, 10, 'queued', 'main'), (502, 20, 'queued', 'main')`, testRepoID)
	mqResp, err := cl.ListMergeQueue(ctx, req(&apiv1.ListMergeQueueRequest{}))
	e.must(err)
	if len(mqResp.Msg.Queues) != 2 || mqResp.Msg.Queues[0].Repo != testRepo || mqResp.Msg.Queues[1].Repo != "tester/second" {
		t.Fatalf("跨仓库 ListMergeQueue = %+v", mqResp.Msg.Queues)
	}
}

func TestRPC_ScopesOverviewOpsMembersAndAudit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.svc.cfg.PublicURL = "https://kiln.example.com"
	e.svc.cfg.OAuthEnabled = true
	e.svc.cfg.Admins = map[string]bool{"alice": true}
	e.svc.cfg.Users = map[string]bool{"bob": true, "alice": true}
	e.svc.appSlug = func() string { return "kiln-app" }
	cl := e.rpcClient(testAdminToken)
	ctx := e.ctx

	now := time.Now()
	old := now.Add(-10 * time.Minute)
	_ = e.addRunner("r-online", runnerOpts{lastSeen: &now})
	_ = e.addRunner("r-offline", runnerOpts{lastSeen: &old})

	e.must(e.svc.SetVariable(ctx, &apiv1.Scope{Account: testAccount}, "A", "1", testActor))
	e.must(e.svc.SetSecret(ctx, &apiv1.Scope{Repo: testRepo}, "S", "top-secret", testActor))
	e.must(e.svc.UpsertEnvironment(ctx, &apiv1.Environment{Name: DockerEnvName, Account: testAccount}, testActor))
	scopesResp, err := cl.ListConfigScopes(ctx, req(&apiv1.ListConfigScopesRequest{}))
	e.must(err)
	if len(scopesResp.Msg.Accounts) != 1 || scopesResp.Msg.Accounts[0].VarsCount != 1 {
		t.Fatalf("scopes accounts = %+v", scopesResp.Msg.Accounts)
	}
	if len(scopesResp.Msg.Repos) != 1 || scopesResp.Msg.Repos[0].SecretsCount != 1 {
		t.Fatalf("scopes repos = %+v", scopesResp.Msg.Repos)
	}
	if len(scopesResp.Msg.Environments) != 1 || !scopesResp.Msg.Environments[0].Docker {
		t.Fatalf("scopes envs = %+v", scopesResp.Msg.Environments)
	}

	e.exec(`INSERT INTO outbox (dedupe_key, kind, payload, state) VALUES ('k1', 'check_run', '{}', 'dead'), ('k2', 'check_run', '{}', 'pending')`)
	ovResp, err := cl.GetOverview(ctx, req(&apiv1.GetOverviewRequest{}))
	e.must(err)
	if ovResp.Msg.OutboxDead != 1 || ovResp.Msg.RunnerCounts.Total != 2 || ovResp.Msg.RunnerCounts.Online != 1 || len(ovResp.Msg.Setup) != 4 {
		t.Fatalf("GetOverview = %+v", ovResp.Msg)
	}
	opsResp, err := cl.GetOpsInfo(ctx, req(&apiv1.GetOpsInfoRequest{}))
	e.must(err)
	if opsResp.Msg.PublicUrl != "https://kiln.example.com" || opsResp.Msg.AppSlug != "kiln-app" || !opsResp.Msg.OauthEnabled || !opsResp.Msg.MasterKeyConfigured || opsResp.Msg.OutboxPending != 1 || opsResp.Msg.OutboxDead != 1 {
		t.Fatalf("GetOpsInfo = %+v", opsResp.Msg)
	}

	e.must(e.svc.BindAdmin(ctx, 1001, "owner-admin", testActor))
	e.exec(`INSERT INTO audit_log (actor, action, detail) VALUES ('alice', 'login', '{}'), ('bob', 'run.cancel', '{"run_id":1}'), ('alice', 'runner.drain', '{"name":"r1"}')`)
	memResp, err := cl.ListMembers(ctx, req(&apiv1.ListMembersRequest{}))
	e.must(err)
	if !memResp.Msg.Bound || memResp.Msg.Admins != 2 || memResp.Msg.Users != 1 || len(memResp.Msg.Members) != 3 {
		t.Fatalf("ListMembers = %+v", memResp.Msg)
	}
	auditResp, err := cl.ListAuditLog(ctx, req(&apiv1.ListAuditLogRequest{Actor: "alice", Limit: 1}))
	e.must(err)
	if len(auditResp.Msg.Entries) != 1 || !auditResp.Msg.HasMore || auditResp.Msg.NextBeforeId == 0 || !slices.Contains(auditResp.Msg.Actors, "alice") {
		t.Fatalf("ListAuditLog = %+v", auditResp.Msg)
	}
	auditPage2, err := cl.ListAuditLog(ctx, req(&apiv1.ListAuditLogRequest{Actor: "alice", BeforeId: auditResp.Msg.NextBeforeId, Limit: 10}))
	e.must(err)
	if len(auditPage2.Msg.Entries) < 5 || auditPage2.Msg.Entries[0].Action != "login" || auditPage2.Msg.Entries[0].Id >= auditResp.Msg.NextBeforeId {
		t.Fatalf("ListAuditLog page2 = %+v", auditPage2.Msg)
	}
}
