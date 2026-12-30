package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/api/v1"
)

func TestDockerCLI(t *testing.T) {
	cfg, f, _ := loggedIn(t)
	now := time.Now().Unix()

	// list / status (--json)
	f.reply("ListDockerConnections", &apiv1.ListDockerConnectionsResponse{
		Connections: []*apiv1.DockerConnection{{
			Account: "acme", Environment: "docker-release", Username: "bob", Namespace: "acme",
			TokenSet: true, TokenUpdatedAt: now, Status: "verified",
			RefPolicy: []string{"refs/tags/v*"},
			Verified:  &apiv1.DockerPublishInfo{Image: "docker.io/acme/app", Version: "v1.0.0", At: now},
		}},
	})
	got := runApp(t, cfg, "", "docker", "status", "--account", "acme", "--json")
	if got.code != exitOK {
		t.Fatalf("docker status 失败：code=%d stderr=%q", got.code, got.stderr)
	}
	wantRequest(t, f, "ListDockerConnections", &apiv1.ListDockerConnectionsRequest{Account: "acme"})
	var listJSON map[string]any
	if err := json.Unmarshal([]byte(got.stdout), &listJSON); err != nil || listJSON["ok"] != true {
		t.Fatalf("docker status JSON = %q (%v)", got.stdout, err)
	}

	// set：从 stdin 读取 token，响应中不出现 token
	const secretTok = "dckr_pat_cli_secret_123"
	f.reply("SaveDockerConnection", &apiv1.SaveDockerConnectionResponse{
		Connection: &apiv1.DockerConnection{Account: "acme", Environment: "docker-release", Username: "bob", Namespace: "acme", TokenSet: true, Status: "saved"},
		EnvCreated: true, ChangedFields: []string{"DOCKERHUB_USERNAME", "DOCKERHUB_NAMESPACE", "DOCKERHUB_TOKEN"},
	})
	got = runApp(t, cfg, secretTok+"\n", "docker", "set", "--account", "acme", "--username", "bob", "--namespace", "acme", "--ref", "refs/tags/v*", "--json")
	if got.code != exitOK {
		t.Fatalf("docker set 失败：code=%d stderr=%q", got.code, got.stderr)
	}
	if strings.Contains(got.stdout, secretTok) || strings.Contains(got.stderr, secretTok) {
		t.Fatalf("docker set 输出泄露了 token")
	}
	wantRequest(t, f, "SaveDockerConnection", &apiv1.SaveDockerConnectionRequest{
		Account: "acme", Username: "bob", Namespace: "acme", RefPolicy: []string{"refs/tags/v*"}, Token: secretTok,
	})

	// set --keep-token：不读 stdin，不传 token
	f.reply("SaveDockerConnection", &apiv1.SaveDockerConnectionResponse{
		Connection: &apiv1.DockerConnection{Account: "acme", Environment: "docker-release", Username: "bob", Namespace: "acme2", TokenSet: true, Status: "saved"},
		TokenKept:  true, ChangedFields: []string{"DOCKERHUB_NAMESPACE"},
	})
	got = runApp(t, cfg, "should-not-be-read\n", "docker", "set", "--account", "acme", "--username", "bob", "--namespace", "acme2", "--keep-token")
	if got.code != exitOK || !strings.Contains(got.stdout, "保持不变") {
		t.Fatalf("docker set --keep-token 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}

	// 拒绝多余位置参数（且绝不回显疑似 token）
	got = runApp(t, cfg, "", "docker", "set", "--account", "acme", "--username", "bob", "--namespace", "acme", "leaked_token_arg")
	if got.code != exitUsage || strings.Contains(got.stderr, "leaked_token_arg") {
		t.Fatalf("应拒绝多余位置参数且不回显 token：code=%d stderr=%q", got.code, got.stderr)
	}

	// delete
	f.reply("DeleteDockerConnection", &apiv1.DeleteDockerConnectionResponse{Account: "acme", Environment: "docker-release"})
	got = runApp(t, cfg, "", "docker", "delete", "--account", "acme", "--json")
	if got.code != exitOK {
		t.Fatalf("docker delete 失败：code=%d stderr=%q", got.code, got.stderr)
	}
	wantRequest(t, f, "DeleteDockerConnection", &apiv1.DeleteDockerConnectionRequest{Account: "acme"})
}

func TestJobAndDownloadCLI(t *testing.T) {
	cfg, f, _ := loggedIn(t)

	// 模拟 CAS 下载服务
	const artifactBody = "kiln-binary-payload-bytes"
	casSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cas/sha256:abc" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(artifactBody))
	}))
	t.Cleanup(casSrv.Close)

	jobResp := &apiv1.GetJobResponse{
		Job: &apiv1.Job{Id: 11, DisplayName: "build", State: "succeeded", Kind: "normal", Platform: "linux/amd64", Executor: "host"},
		Run: &apiv1.Run{Id: 5, Repo: "acme/app", Workflow: "ci.yml", Ref: "refs/heads/main"},
		Outputs: &apiv1.JobOutputs{
			Manifest: "sha256:rm",
			Outputs: []*apiv1.JobOutput{{
				Name: "dist", Digest: "sha256:om", FileCount: 1, SizeBytes: int64(len(artifactBody)),
				Files: []*apiv1.JobOutputFile{{Path: "bin/kiln", Digest: "sha256:abc", SizeBytes: int64(len(artifactBody)), Mode: 0o755}},
			}},
		},
		Release: &apiv1.ReleaseInfo{
			TargetRepo: "acme/app", Tag: "v1.0.0", State: "succeeded", Stage: "done",
			Targets: []*apiv1.ReleaseTargetInfo{{Kind: "npm", Name: "@acme/kiln", State: "committed", Url: "https://www.npmjs.com/package/@acme/kiln/v/1.0.0"}},
		},
	}
	f.reply("GetJob", jobResp)
	got := runApp(t, cfg, "", "job", "11", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"display_name": "build"`) {
		t.Fatalf("job 11 --json 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	f.reply("GetJob", jobResp)
	got = runApp(t, cfg, "", "job", "outputs", "11")
	if got.code != exitOK || !strings.Contains(got.stdout, "bin/kiln") {
		t.Fatalf("job outputs 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	f.reply("GetJob", jobResp)
	got = runApp(t, cfg, "", "job", "release", "11")
	if got.code != exitOK || !strings.Contains(got.stdout, "v1.0.0") {
		t.Fatalf("job release 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}

	// job download 落盘 + --json
	artifactDigest := sha256Digest([]byte(artifactBody))
	outPath := filepath.Join(t.TempDir(), "kiln.bin")
	f.reply("GetJobOutputDownloadURL", &apiv1.GetJobOutputDownloadURLResponse{
		Url: casSrv.URL + "/cas/sha256:abc", Digest: artifactDigest, Filename: "kiln", SizeBytes: int64(len(artifactBody)), ExpiresAt: time.Now().Add(5 * time.Minute).Unix(),
	})
	got = runApp(t, cfg, "", "job", "download", "11", "--output", "dist", "--path", "bin/kiln", "-o", outPath, "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"saved_to"`) {
		t.Fatalf("job download -o 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	data, err := os.ReadFile(outPath)
	if err != nil || string(data) != artifactBody {
		t.Fatalf("下载落盘内容 = %q (%v)", data, err)
	}

	// job download 写 stdout（非 json）
	f.reply("GetJobOutputDownloadURL", &apiv1.GetJobOutputDownloadURLResponse{
		Url: casSrv.URL + "/cas/sha256:abc", Digest: artifactDigest, Filename: "kiln", SizeBytes: int64(len(artifactBody)),
	})
	got = runApp(t, cfg, "", "job", "download", "11", "--output", "dist", "--path", "bin/kiln")
	if got.code != exitOK || got.stdout != artifactBody {
		t.Fatalf("job download stdout = %q, code=%d, err=%q", got.stdout, got.code, got.stderr)
	}

	// job 无参数 --json 必须返回结构化 usage_error 与退出码 2
	got = runApp(t, cfg, "", "job", "--json")
	if got.code != exitUsage {
		t.Fatalf("kiln job --json 退出码 = %d，期望 %d；stdout=%q stderr=%q", got.code, exitUsage, got.stdout, got.stderr)
	}
	var errEnv struct {
		OK         bool     `json:"ok"`
		ErrorCode  string   `json:"error_code"`
		Candidates []string `json:"candidates"`
	}
	if err := json.Unmarshal([]byte(got.stdout), &errEnv); err != nil || errEnv.OK || errEnv.ErrorCode != "usage_error" || len(errEnv.Candidates) == 0 {
		t.Fatalf("kiln job --json 输出不符合结构化错误契约：%q (%v)", got.stdout, err)
	}
}

func TestRepoRunsLogsCLI(t *testing.T) {
	cfg, f, _ := loggedIn(t)

	// repo list --q --active + last_sync
	f.reply("ListRepos", &apiv1.ListReposResponse{
		Repos:    []*apiv1.Repo{{Id: 1, FullName: "acme/app", DefaultBranch: "main", Active: true}},
		LastSync: &apiv1.RepoSyncStatus{At: time.Now().Unix(), Actor: "alice", Installations: 1, Repos: 1},
	})
	got := runApp(t, cfg, "", "repo", "list", "--q", "app", "--active", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"last_sync"`) {
		t.Fatalf("repo list --json 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	wantRequest(t, f, "ListRepos", &apiv1.ListReposRequest{Query: "app", ActiveOnly: true})

	// dispatch list + dispatch --request-id
	f.reply("ListDispatchWorkflows", &apiv1.ListDispatchWorkflowsResponse{
		Repo: "acme/app", Ref: "refs/heads/main", Sha: "abcdef123456", DefaultBranch: "main",
		Workflows: []*apiv1.DispatchWorkflow{{File: "deploy.yml", Name: "Deploy", Dispatchable: true}},
	})
	got = runApp(t, cfg, "", "dispatch", "list", "acme/app", "--ref", "main", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"deploy.yml"`) {
		t.Fatalf("dispatch list 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	wantRequest(t, f, "ListDispatchWorkflows", &apiv1.ListDispatchWorkflowsRequest{Repo: "acme/app", Ref: "main"})

	f.reply("Dispatch", &apiv1.DispatchResponse{RunId: 99})
	got = runApp(t, cfg, "", "dispatch", "acme/app", "deploy.yml", "--request-id", "req-1", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"run_id": 99`) {
		t.Fatalf("dispatch --request-id 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	wantRequest(t, f, "Dispatch", &apiv1.DispatchRequest{Repo: "acme/app", Workflow: "deploy.yml", RequestId: "req-1", Inputs: map[string]string{}})

	// runs 筛选 + run --rerun + rerun --keep + rerun-job --keep + logs --tail -o FILE
	f.reply("ListRuns", &apiv1.ListRunsResponse{Runs: []*apiv1.Run{{Id: 9, Repo: "acme/app", State: "failed"}}, HasMore: true, NextBefore: 9})
	got = runApp(t, cfg, "", "runs", "--repo", "app", "--state", "failed", "--workflow", "ci", "--ref", "main", "--actor", "alice", "--before", "20", "-n", "5")
	if got.code != exitOK || !strings.Contains(got.stdout, "kiln runs --before 9") {
		t.Fatalf("runs 筛选失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	wantRequest(t, f, "ListRuns", &apiv1.ListRunsRequest{Repo: "app", State: "failed", Workflow: "ci", Ref: "main", Actor: "alice", Before: 20, Limit: 5})

	rerunZero := int32(0)
	f.reply("GetRun", &apiv1.GetRunResponse{Run: &apiv1.Run{Id: 9, Repo: "acme/app", State: "failed"}, ViewedRerun: 0})
	got = runApp(t, cfg, "", "run", "9", "--rerun", "0", "--json")
	if got.code != exitOK {
		t.Fatalf("run --rerun 0 失败：code=%d err=%q", got.code, got.stderr)
	}
	wantRequest(t, f, "GetRun", &apiv1.GetRunRequest{Id: 9, Rerun: &rerunZero})

	f.reply("RerunRun", &apiv1.RerunRunResponse{Rerun: 2})
	got = runApp(t, cfg, "", "rerun", "9", "--mode", "all", "--keep", "--json")
	if got.code != exitOK {
		t.Fatalf("rerun --keep 失败：code=%d err=%q", got.code, got.stderr)
	}
	wantRequest(t, f, "RerunRun", &apiv1.RerunRunRequest{Id: 9, Mode: "all", KeepOnFailure: true})

	f.reply("RerunJob", &apiv1.RerunJobResponse{Rerun: 3})
	got = runApp(t, cfg, "", "rerun-job", "11", "--keep", "--json")
	if got.code != exitOK {
		t.Fatalf("rerun-job --keep 失败：code=%d err=%q", got.code, got.stderr)
	}
	wantRequest(t, f, "RerunJob", &apiv1.RerunJobRequest{JobId: 11, KeepOnFailure: true})

	logFile := filepath.Join(t.TempDir(), "job.log")
	f.reply("GetJobLog", &apiv1.GetJobLogResponse{Data: []byte("tail line\n"), NextOffset: 10, Finished: false, JobState: "succeeded", JobTerminal: true})
	f.reply("GetJobLog", &apiv1.GetJobLogResponse{Data: nil, NextOffset: 10, Finished: true, JobState: "succeeded", JobTerminal: true})
	got = runApp(t, cfg, "", "logs", "11", "--tail", "-o", logFile, "--json")
	if got.code != exitOK {
		t.Fatalf("logs --tail -o 失败：code=%d err=%q", got.code, got.stderr)
	}
	b, err := os.ReadFile(logFile)
	if err != nil || string(b) != "tail line\n" {
		t.Fatalf("日志文件 = %q (%v)", b, err)
	}
}

func TestRunnersScopesOpsAdminCLI(t *testing.T) {
	cfg, f, _ := loggedIn(t)

	// runner list --state --pool + runner get / inspect
	f.reply("ListRunners", &apiv1.ListRunnersResponse{
		Runners:        []*apiv1.Runner{{Id: 1, Name: "spot-1", State: "active", Pool: "elastic", Ephemeral: true, Spot: true, CloudInstanceId: 7}},
		BootingElastic: []*apiv1.BootingElasticInstance{{Id: 8, Name: "vm-2", TemplateName: "t1", ProviderKind: "gcp", Zone: "us-central1-a", State: "booting", Spot: true}},
	})
	got := runApp(t, cfg, "", "runner", "list", "--state", "online", "--pool", "elastic")
	if got.code != exitOK || !strings.Contains(got.stdout, "spot-1 [spot]") || !strings.Contains(got.stdout, "vm-2") {
		t.Fatalf("runner list 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	wantRequest(t, f, "ListRunners", &apiv1.ListRunnersRequest{State: "online", Pool: "elastic"})

	f.reply("GetRunner", &apiv1.GetRunnerResponse{
		Runner: &apiv1.Runner{Id: 1, Name: "spot-1", State: "active", Pool: "elastic", Ephemeral: true, Spot: true, CloudInstanceId: 7},
	})
	got = runApp(t, cfg, "", "runner", "inspect", "spot-1", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"cloud_instance_id": 7`) {
		t.Fatalf("runner inspect 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	wantRequest(t, f, "GetRunner", &apiv1.GetRunnerRequest{Name: "spot-1"})

	// merge-queue list（空 repo 跨仓库汇总）
	f.reply("ListMergeQueue", &apiv1.ListMergeQueueResponse{
		Queues: []*apiv1.RepoMergeQueue{{Repo: "acme/app", Queued: []*apiv1.MergeQueueEntry{{Pr: 7, State: "queued", BaseRef: "main"}}}},
	})
	got = runApp(t, cfg, "", "merge-queue", "list", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"acme/app"`) {
		t.Fatalf("merge-queue list 跨仓库失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	wantRequest(t, f, "ListMergeQueue", &apiv1.ListMergeQueueRequest{Repo: ""})

	// scope list / status / overview / ops / admin members / admin activity
	f.reply("ListConfigScopes", &apiv1.ListConfigScopesResponse{
		Accounts: []*apiv1.ConfigScopeSummary{{Kind: "account", Account: "acme", Label: "acme", VarsCount: 2, SecretsCount: 1}},
	})
	got = runApp(t, cfg, "", "scope", "list", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"vars_count": 2`) {
		t.Fatalf("scope list 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}

	f.reply("GetOverview", &apiv1.GetOverviewResponse{
		Stats_24H:    &apiv1.OverviewStats{Total: 10, Succeeded: 9, Failed: 1},
		RunnerCounts: &apiv1.OverviewRunnerCounts{Total: 2, Online: 2, Accepting: 2},
		OutboxDead:   1,
	})
	got = runApp(t, cfg, "", "overview", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"outbox_dead": 1`) {
		t.Fatalf("overview 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}

	f.reply("GetOpsInfo", &apiv1.GetOpsInfoResponse{Version: "v1.2.1", PublicUrl: "https://kiln.example.com", AppSlug: "kiln", OauthEnabled: true, MasterKeyConfigured: true})
	got = runApp(t, cfg, "", "ops", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"app_slug": "kiln"`) {
		t.Fatalf("ops 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}

	f.reply("ListMembers", &apiv1.ListMembersResponse{Members: []*apiv1.Member{{Login: "alice", Role: "admin", Bound: true, Source: "bound"}}, Admins: 1, Bound: true})
	got = runApp(t, cfg, "", "admin", "members", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"alice"`) {
		t.Fatalf("admin members 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}

	f.reply("ListAuditLog", &apiv1.ListAuditLogResponse{
		Entries: []*apiv1.AuditEntry{{Id: 42, Actor: "alice", Action: "runner.drain", DetailJson: `{"name":"mini"}`, CreatedAt: time.Now().Unix()}},
		Actors:  []string{"alice"}, NextBeforeId: 42, HasMore: true,
	})
	got = runApp(t, cfg, "", "admin", "activity", "--actor", "alice", "--before", "100", "-n", "10", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"next_before_id": 42`) {
		t.Fatalf("admin activity 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	wantRequest(t, f, "ListAuditLog", &apiv1.ListAuditLogRequest{Actor: "alice", BeforeId: 100, Limit: 10})
}

func TestCloudPolicyAndReplayCLI(t *testing.T) {
	cfg, f, _ := loggedIn(t)

	f.reply("GetAutoscaleStatus", &apiv1.GetAutoscaleStatusResponse{
		Configured: true, GlobalEnabled: true, Policy: "balanced", SupportedKinds: []string{"gcp"},
	})
	got := runApp(t, cfg, "", "cloud", "policy", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"policy": "balanced"`) {
		t.Fatalf("cloud policy 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	wantRequest(t, f, "GetAutoscaleStatus", &apiv1.GetAutoscaleStatusRequest{})

	f.reply("SetAutoscalePolicy", &apiv1.SetAutoscalePolicyResponse{
		Status: &apiv1.AutoscaleStatus{Configured: true, GlobalEnabled: true, Policy: "fast", SupportedKinds: []string{"gcp"}},
	})
	got = runApp(t, cfg, "", "cloud", "policy", "set", "fast")
	if got.code != exitOK || !strings.Contains(got.stdout, "已将弹性扩容策略切换为 fast") {
		t.Fatalf("cloud policy set 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	wantRequest(t, f, "SetAutoscalePolicy", &apiv1.SetAutoscalePolicyRequest{Policy: "fast"})

	now := time.Now().UTC().Unix()
	f.reply("ReplayAutoscale", &apiv1.ReplayAutoscaleResponse{
		WindowStart: now - 14*86400,
		WindowEnd:   now,
		JobsCount:   12,
		RunsCount:   4,
		Results: []*apiv1.ReplayAutoscaleScenarioResult{{
			Policy:                "frugal",
			FastIdleSeconds:       60,
			JobsTotal:             12,
			Launches:              3,
			TotalVmSeconds:        1800,
			ExecSeconds:           1200,
			UtilizationPct:        66.7,
			EstimatedCostUsd:      0.1234,
			QueueWaitP50Sec:       12.5,
			QueueWaitP95Sec:       45.0,
			CompletionP50Sec:      110.0,
			CompletionP95Sec:      240.5,
			UncoveredJobs:         1,
			BatchCompletionP50Sec: 180.0,
			BatchCompletionP95Sec: 320.0,
			ParallelLaunches:      1,
			SerialReuses:          4,
			IncrementalCostUsd:    0.0123,
			EstimatedSavedSeconds: 150.0,
			DecisionSummary:       "覆盖扩容 2 次，并行加速 1 次",
		}},
	})
	got = runApp(t, cfg, "", "cloud", "replay", "--days", "14", "--policies", "frugal", "--idle", "60", "--json")
	if got.code != exitOK || !strings.Contains(got.stdout, `"utilization_pct": 66.7`) ||
		!strings.Contains(got.stdout, `"uncovered_jobs": 1`) || !strings.Contains(got.stdout, `"batch_completion_p95_sec": 320`) {
		t.Fatalf("cloud replay --json 失败：code=%d out=%q err=%q", got.code, got.stdout, got.stderr)
	}
	wantRequest(t, f, "ReplayAutoscale", &apiv1.ReplayAutoscaleRequest{
		Days: 14, Policies: []string{"frugal"}, FastIdleSeconds: []int32{60},
	})
}
