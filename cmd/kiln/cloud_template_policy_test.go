package main

import (
	"strings"
	"testing"
	"time"
)

func TestCloudCLITemplateCacheDiskFlags(t *testing.T) {
	e := newCloudTestEnv(t)

	type templateResp struct {
		OK       bool              `json:"ok"`
		Template cloudTemplateJSON `json:"template"`
	}

	pRes := runApp(t, e.configPath, `{"type":"service_account","private_key":"TOP-SECRET-TPL"}`,
		"cloud", "provider", "create", "--name", "gcp-disk", "--project-id", "proj-disk", "--json")
	if pRes.code != exitOK {
		t.Fatalf("create provider 失败：%s %s", pRes.stdout, pRes.stderr)
	}

	tplCreate := runApp(t, e.configPath, "",
		"cloud", "template", "create",
		"--provider", "gcp-disk",
		"--name", "arm-cache",
		"--platforms", "linux/arm64",
		"--executors", "host,oci",
		"--cpu", "4",
		"--memory-gib", "8",
		"--machine-type", "c4a-standard-4",
		"--image", "projects/proj-disk/global/images/family/linux",
		"--disk-type", "hyperdisk-balanced",
		"--zones", "us-central1-a",
		"--cache-disk",
		"--cache-disk-type", "hyperdisk-balanced",
		"--json",
	)
	if tplCreate.code != exitOK {
		t.Fatalf("create template 失败：code=%d stdout=%s stderr=%s", tplCreate.code, tplCreate.stdout, tplCreate.stderr)
	}
	tpl := decodeJSON[templateResp](t, tplCreate.stdout).Template
	if !tpl.CacheDiskEnabled || tpl.CacheDiskSizeGB != 60 || tpl.CacheDiskType != "hyperdisk-balanced" {
		t.Fatalf("create template 缓存盘字段异常：%+v", tpl)
	}
	if got := runApp(t, e.configPath, "", "cloud", "template", "get", "arm-cache"); got.code != exitOK || !strings.Contains(got.stdout, "60 GB，hyperdisk-balanced") {
		t.Fatalf("template get 人类输出异常：code=%d stdout=%s", got.code, got.stdout)
	}
	if got := runApp(t, e.configPath, "", "cloud", "template", "list"); got.code != exitOK || !strings.Contains(got.stdout, "60GB/hyperdisk-balanced") {
		t.Fatalf("template list 人类输出异常：code=%d stdout=%s", got.code, got.stdout)
	}

	tplUpd := runApp(t, e.configPath, "",
		"cloud", "template", "update", "arm-cache",
		"--cache-disk-size-gb", "120",
		"--cache-disk-type", "",
		"--json",
	)
	if tplUpd.code != exitOK {
		t.Fatalf("update template 失败：code=%d stdout=%s stderr=%s", tplUpd.code, tplUpd.stdout, tplUpd.stderr)
	}
	tpl = decodeJSON[templateResp](t, tplUpd.stdout).Template
	if !tpl.CacheDiskEnabled || tpl.CacheDiskSizeGB != 120 || tpl.CacheDiskType != "" {
		t.Fatalf("update template 缓存盘字段异常：%+v", tpl)
	}
	if got := runApp(t, e.configPath, "", "cloud", "template", "get", "arm-cache"); got.code != exitOK || !strings.Contains(got.stdout, "继承系统盘") {
		t.Fatalf("清空 cache_disk_type 后 template get 输出异常：code=%d stdout=%s", got.code, got.stdout)
	}

	tplOff := runApp(t, e.configPath, "", "cloud", "template", "update", "arm-cache", "--no-cache-disk", "--json")
	if tplOff.code != exitOK || decodeJSON[templateResp](t, tplOff.stdout).Template.CacheDiskEnabled {
		t.Fatalf("--no-cache-disk 失败：code=%d stdout=%s", tplOff.code, tplOff.stdout)
	}
	tplOn := runApp(t, e.configPath, "", "cloud", "template", "update", "arm-cache", "--cache-disk", "--json")
	if tplOn.code != exitOK || !decodeJSON[templateResp](t, tplOn.stdout).Template.CacheDiskEnabled {
		t.Fatalf("--cache-disk 重新开启失败：code=%d stdout=%s", tplOn.code, tplOn.stdout)
	}
	assertNoSecretInAudit(t, e.db, "TOP-SECRET-TPL")
}

func TestCloudCLITemplateFastIdleAndNetworkTierFlags(t *testing.T) {
	e := newCloudTestEnv(t)

	type templateResp struct {
		OK       bool              `json:"ok"`
		Template cloudTemplateJSON `json:"template"`
	}
	type templatesResp struct {
		OK        bool                `json:"ok"`
		Templates []cloudTemplateJSON `json:"templates"`
	}

	pRes := runApp(t, e.configPath, `{"type":"service_account","private_key":"TOP-SECRET-NET"}`,
		"cloud", "provider", "create", "--name", "gcp-net", "--project-id", "proj-net", "--json")
	if pRes.code != exitOK {
		t.Fatalf("create provider 失败：%s %s", pRes.stdout, pRes.stderr)
	}

	// Windows 默认 30s + STANDARD
	winCreate := runApp(t, e.configPath, "",
		"cloud", "template", "create",
		"--provider", "gcp-net", "--name", "win-fast",
		"--platforms", "windows/amd64", "--executors", "host",
		"--cpu", "4", "--memory-gib", "8",
		"--machine-type", "e2-standard-4", "--image", "projects/proj-net/global/images/win",
		"--zones", "us-central1-a", "--json",
	)
	if winCreate.code != exitOK {
		t.Fatalf("create win template 失败：code=%d stdout=%s stderr=%s", winCreate.code, winCreate.stdout, winCreate.stderr)
	}
	winTpl := decodeJSON[templateResp](t, winCreate.stdout).Template
	if winTpl.FastIdleTimeoutSeconds != 30 || winTpl.NetworkTier != "STANDARD" {
		t.Fatalf("Windows 模板默认值异常：%+v", winTpl)
	}

	// 显式关闭快回（0）+ PREMIUM
	linuxCreate := runApp(t, e.configPath, "",
		"cloud", "template", "create",
		"--provider", "gcp-net", "--name", "linux-prem",
		"--platforms", "linux/amd64", "--executors", "host,oci",
		"--cpu", "4", "--memory-gib", "8",
		"--machine-type", "e2-standard-4", "--image", "projects/proj-net/global/images/linux",
		"--zones", "us-central1-a",
		"--fast-idle-timeout", "0",
		"--network-tier", "premium",
		"--json",
	)
	if linuxCreate.code != exitOK {
		t.Fatalf("create linux template 失败：code=%d stdout=%s stderr=%s", linuxCreate.code, linuxCreate.stdout, linuxCreate.stderr)
	}
	linuxTpl := decodeJSON[templateResp](t, linuxCreate.stdout).Template
	if linuxTpl.FastIdleTimeoutSeconds != 0 || linuxTpl.NetworkTier != "PREMIUM" {
		t.Fatalf("Linux 模板字段异常：%+v", linuxTpl)
	}

	// list / get 文本与 JSON 输出均包含两项字段
	getOff := runApp(t, e.configPath, "", "cloud", "template", "get", "linux-prem")
	if getOff.code != exitOK || !strings.Contains(getOff.stdout, "快回 关闭") || !strings.Contains(getOff.stdout, "网络层级：PREMIUM") {
		t.Fatalf("template get 文本输出异常：code=%d stdout=%s", getOff.code, getOff.stdout)
	}
	listText := runApp(t, e.configPath, "", "cloud", "template", "list")
	if listText.code != exitOK || !strings.Contains(listText.stdout, "30s") || !strings.Contains(listText.stdout, "PREMIUM") || !strings.Contains(listText.stdout, "关闭") {
		t.Fatalf("template list 文本输出异常：code=%d stdout=%s", listText.code, listText.stdout)
	}
	listJSON := runApp(t, e.configPath, "", "cloud", "template", "list", "--json")
	if listJSON.code != exitOK || len(decodeJSON[templatesResp](t, listJSON.stdout).Templates) != 2 {
		t.Fatalf("template list --json 异常：code=%d stdout=%s", listJSON.code, listJSON.stdout)
	}

	// update --fast-idle-timeout 与 --network-tier
	upd := runApp(t, e.configPath, "",
		"cloud", "template", "update", "linux-prem",
		"--fast-idle-timeout", "90",
		"--network-tier", "standard",
		"--json",
	)
	if upd.code != exitOK {
		t.Fatalf("update template 失败：code=%d stdout=%s stderr=%s", upd.code, upd.stdout, upd.stderr)
	}
	updated := decodeJSON[templateResp](t, upd.stdout).Template
	if updated.FastIdleTimeoutSeconds != 90 || updated.NetworkTier != "STANDARD" {
		t.Fatalf("update 后字段异常：%+v", updated)
	}
	getOn := runApp(t, e.configPath, "", "cloud", "template", "get", "linux-prem")
	if getOn.code != exitOK || !strings.Contains(getOn.stdout, "快回 90s") || !strings.Contains(getOn.stdout, "网络层级：STANDARD") {
		t.Fatalf("update 后 template get 文本输出异常：code=%d stdout=%s", getOn.code, getOn.stdout)
	}

	// 更新 idle 低于已有 fast_idle 应被拒绝
	badUpd := runApp(t, e.configPath, "",
		"cloud", "template", "update", "linux-prem",
		"--idle-timeout-seconds", "60",
		"--json",
	)
	if badUpd.code != exitError || decodeJSON[jsonErrorEnvelope](t, badUpd.stdout).ErrorCode != "invalid_argument" {
		t.Fatalf("idle < fast_idle 应被拒绝：code=%d stdout=%s", badUpd.code, badUpd.stdout)
	}
	assertNoSecretInAudit(t, e.db, "TOP-SECRET-NET")
}

func TestCloudCLICostModelAndUsageBreakdown(t *testing.T) {
	e := newCloudTestEnv(t)

	type templateResp struct {
		OK       bool              `json:"ok"`
		Template cloudTemplateJSON `json:"template"`
	}
	type usageResp struct {
		OK           bool                  `json:"ok"`
		CurrentMonth cloudMonthSummaryJSON `json:"current_month"`
		MonthlyUsage []cloudUsageRowJSON   `json:"monthly_usage"`
	}

	pRes := runApp(t, e.configPath, `{"type":"service_account","private_key":"TOP-SECRET-COST"}`,
		"cloud", "provider", "create", "--name", "gcp-cost-cli", "--project-id", "proj-cost", "--json")
	if pRes.code != exitOK {
		t.Fatalf("create provider 失败：%s %s", pRes.stdout, pRes.stderr)
	}

	create := runApp(t, e.configPath, "",
		"cloud", "template", "create",
		"--provider", "gcp-cost-cli", "--name", "win-cost",
		"--platforms", "windows/amd64", "--executors", "host",
		"--cpu", "4", "--memory-gib", "16",
		"--hourly-cost-usd", "0.12",
		"--os-license-cost", "0.046",
		"--disk-monthly-cost", "0.1",
		"--ephemeral-ip-cost", "0.005",
		"--min-billing-seconds", "120",
		"--machine-type", "n2d-standard-4", "--image", "projects/windows-cloud/global/images/family/windows-2022",
		"--zones", "us-central1-a", "--json",
	)
	if create.code != exitOK {
		t.Fatalf("create template 失败：code=%d stdout=%s stderr=%s", create.code, create.stdout, create.stderr)
	}
	tpl := decodeJSON[templateResp](t, create.stdout).Template
	if tpl.OSLicensePerVCPUHourlyUSD != 0.046 || tpl.DiskGBMonthlyUSD != 0.1 || tpl.EphemeralIPHourlyUSD != 0.005 || tpl.MinBillingSeconds != 120 {
		t.Fatalf("模板成本字段不符：%+v", tpl)
	}

	upd := runApp(t, e.configPath, "",
		"cloud", "template", "update", "win-cost",
		"--disk-monthly-cost", "0.17",
		"--min-billing-seconds", "0",
		"--json",
	)
	if upd.code != exitOK {
		t.Fatalf("update template 失败：code=%d stdout=%s stderr=%s", upd.code, upd.stdout, upd.stderr)
	}
	tpl2 := decodeJSON[templateResp](t, upd.stdout).Template
	if tpl2.DiskGBMonthlyUSD != 0.17 || tpl2.MinBillingSeconds != 0 || tpl2.OSLicensePerVCPUHourlyUSD != 0.046 {
		t.Fatalf("更新后模板成本字段不符：%+v", tpl2)
	}

	getTxt := runApp(t, e.configPath, "", "cloud", "template", "get", "win-cost")
	if getTxt.code != exitOK || !strings.Contains(getTxt.stdout, "授权 $0.0460/vCPU·h") || !strings.Contains(getTxt.stdout, "磁盘 $0.1700/GB·月") {
		t.Fatalf("template get 文本输出缺少成本信息：%s", getTxt.stdout)
	}

	curMonth := time.Now().UTC().Format("2006-01")
	if _, err := e.db.Exec(t.Context(), `INSERT INTO cloud_usage_monthly
		(month, provider_kind, provider_name, template_name, spot, launches, failures, preemptions, jobs_executed,
		 runtime_seconds, exec_seconds, compute_cost_usd, license_cost_usd, disk_cost_usd, ip_cost_usd, estimated_cost_usd)
		VALUES ($1, 'gcp', 'gcp-cost-cli', 'win-cost', true, 4, 0, 1, 6, 1000, 750, 0.25, 0.10, 0.05, 0.02, 0.42)`, curMonth); err != nil {
		t.Fatal(err)
	}

	usageJSON := runApp(t, e.configPath, "", "cloud", "usage", "--month", curMonth, "--json")
	if usageJSON.code != exitOK {
		t.Fatalf("cloud usage --json 失败：code=%d stdout=%s stderr=%s", usageJSON.code, usageJSON.stdout, usageJSON.stderr)
	}
	u := decodeJSON[usageResp](t, usageJSON.stdout)
	if u.CurrentMonth.ExecSeconds != 750 || u.CurrentMonth.ExecEfficiencyPct != 75 ||
		u.CurrentMonth.ComputeCostUSD != 0.25 || u.CurrentMonth.LicenseCostUSD != 0.10 ||
		u.CurrentMonth.DiskCostUSD != 0.05 || u.CurrentMonth.IPCostUSD != 0.02 ||
		len(u.MonthlyUsage) != 1 || u.MonthlyUsage[0].ExecEfficiencyPct != 75 {
		t.Fatalf("cloud usage --json 输出不符：%+v", u)
	}

	usageTxt := runApp(t, e.configPath, "", "cloud", "usage", "--month", curMonth)
	if usageTxt.code != exitOK || !strings.Contains(usageTxt.stdout, "有效率 75.0%") ||
		!strings.Contains(usageTxt.stdout, "授权 $0.1000") || !strings.Contains(usageTxt.stdout, "磁盘 $0.0500") {
		t.Fatalf("cloud usage 文本输出不符：%s", usageTxt.stdout)
	}
}

func TestCloudPolicyEndToEnd(t *testing.T) {
	e := newCloudTestEnv(t)

	// status 文本与 --json 包含默认策略 balanced
	stTxt := runApp(t, e.configPath, "", "cloud", "status")
	if stTxt.code != exitOK || !strings.Contains(stTxt.stdout, "扩容策略：balanced") {
		t.Fatalf("cloud status 文本输出缺少策略：code=%d out=%q err=%q", stTxt.code, stTxt.stdout, stTxt.stderr)
	}
	stJSON := runApp(t, e.configPath, "", "cloud", "status", "--json")
	if stJSON.code != exitOK || !strings.Contains(stJSON.stdout, `"policy": "balanced"`) {
		t.Fatalf("cloud status --json 缺少 policy：code=%d out=%q err=%q", stJSON.code, stJSON.stdout, stJSON.stderr)
	}

	// cloud policy 查询默认策略
	polGet := runApp(t, e.configPath, "", "cloud", "policy", "--json")
	if polGet.code != exitOK || !strings.Contains(polGet.stdout, `"policy": "balanced"`) {
		t.Fatalf("cloud policy --json 失败：code=%d out=%q err=%q", polGet.code, polGet.stdout, polGet.stderr)
	}

	// cloud policy set 切换为 frugal
	polSet := runApp(t, e.configPath, "", "cloud", "policy", "set", "frugal", "--json")
	if polSet.code != exitOK || !strings.Contains(polSet.stdout, `"policy": "frugal"`) {
		t.Fatalf("cloud policy set frugal 失败：code=%d out=%q err=%q", polSet.code, polSet.stdout, polSet.stderr)
	}
	polTxt := runApp(t, e.configPath, "", "cloud", "policy")
	if polTxt.code != exitOK || !strings.Contains(polTxt.stdout, "当前弹性扩容策略：frugal") {
		t.Fatalf("cloud policy 文本输出不符：code=%d out=%q err=%q", polTxt.code, polTxt.stdout, polTxt.stderr)
	}

	// 非法策略与非法子命令
	badPol := runApp(t, e.configPath, "", "cloud", "policy", "set", "turbo")
	if badPol.code == exitOK {
		t.Fatalf("非法策略应失败：out=%q", badPol.stdout)
	}
	badSub := runApp(t, e.configPath, "", "cloud", "policy", "unknown")
	if badSub.code != exitUsage {
		t.Fatalf("未知 policy 子命令应返回 usage 错误：code=%d err=%q", badSub.code, badSub.stderr)
	}
}

func TestCloudReplayEndToEnd(t *testing.T) {
	e := newCloudTestEnv(t)

	// 准备云账号、模板与历史已完成常规任务，验证 cloud replay 文本表与 --json
	const creds = `{"type":"service_account","client_email":"rep@p.iam.gserviceaccount.com","private_key":"k"}`
	e.fakeCloud.SetCredentialsHint("rep@p.iam.gserviceaccount.com (key:r1)")
	if r := runApp(t, e.configPath, creds, "cloud", "provider", "create", "--name", "gcp-rep", "--project-id", "proj-rep"); r.code != exitOK {
		t.Fatalf("create provider 失败：%s", r.stderr)
	}
	if r := runApp(t, e.configPath, "",
		"cloud", "template", "create",
		"--provider", "gcp-rep", "--name", "linux-rep",
		"--platforms", "linux/amd64", "--executors", "host",
		"--cpu", "4", "--memory-gib", "8", "--hourly-cost-usd", "0.10",
		"--scale-mode", "auto", "--max-instances", "4",
		"--machine-type", "e2-standard-4", "--image", "projects/p/global/images/linux",
		"--zones", "us-central1-a",
	); r.code != exitOK {
		t.Fatalf("create template 失败：%s", r.stderr)
	}
	now := time.Now().UTC().Truncate(time.Second)
	var repoID, runID, jobID, runnerID int64
	if err := e.db.QueryRow(t.Context(), `INSERT INTO repos (id, installation_id, owner_id, owner, name, clone_url, default_branch, active)
		VALUES (951, 1, 1, 'acme', 'rep-cli', 'https://example.invalid/acme/rep-cli.git', 'main', true) RETURNING id`).Scan(&repoID); err != nil {
		t.Fatal(err)
	}
	if err := e.db.QueryRow(t.Context(), `INSERT INTO runners (name, public_key, state) VALUES ('cli-replay-runner', '\x01', 'active') RETURNING id`).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}
	if err := e.db.QueryRow(t.Context(), `INSERT INTO runs (repo_id, workflow, event, ref, sha, state, source, dedupe_key, created_at)
		VALUES ($1, 'ci.yml', 'push', 'refs/heads/main', 'deadbeef', 'succeeded', 'webhook', 'cli-replay-r1', $2) RETURNING id`,
		repoID, now.Add(-time.Hour)).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if err := e.db.QueryRow(t.Context(), `INSERT INTO jobs
		(run_id, rerun, job_key, job_name, display_name, kind, platform, executor_kind, spec, state, created_at, queued_at)
		VALUES ($1, 0, 'test', 'test', 'test', 'normal', 'linux/amd64', 'host',
		        '{"cpu":2,"memory_bytes":2147483648,"steps":[{"run":"go test"}]}'::jsonb, 'succeeded', $2, $2)
		RETURNING id`, runID, now.Add(-time.Hour)).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(t.Context(), `INSERT INTO attempts (job_id, epoch, runner_id, acquire_request_id, outcome, started_at, finished_at)
		VALUES ($1, 1, $2, 'cli-replay-a1', 'succeeded', $3, $4)`, jobID, runnerID, now.Add(-time.Hour), now.Add(-time.Hour+90*time.Second)); err != nil {
		t.Fatal(err)
	}

	repTxt := runApp(t, e.configPath, "", "cloud", "replay", "--days", "7", "--policies", "frugal,fast", "--idle", "30,60")
	if repTxt.code != exitOK || !strings.Contains(repTxt.stdout, "回放窗口：") ||
		!strings.Contains(repTxt.stdout, "frugal") || !strings.Contains(repTxt.stdout, "fast") ||
		!strings.Contains(repTxt.stdout, "排队 P50/P95") || !strings.Contains(repTxt.stdout, "整批 P50/P95") ||
		!strings.Contains(repTxt.stdout, "未覆盖") || !strings.Contains(repTxt.stdout, "决策摘要") {
		t.Fatalf("cloud replay 文本输出异常：code=%d out=%q err=%q", repTxt.code, repTxt.stdout, repTxt.stderr)
	}

	type replayResp struct {
		OK        bool                    `json:"ok"`
		JobsCount int32                   `json:"jobs_count"`
		RunsCount int32                   `json:"runs_count"`
		Results   []cloudReplayResultJSON `json:"results"`
	}
	repJSON := runApp(t, e.configPath, "", "cloud", "replay", "--days", "7", "--policies", "frugal,fast", "--idle", "30,60", "--json")
	if repJSON.code != exitOK {
		t.Fatalf("cloud replay --json 失败：code=%d out=%q err=%q", repJSON.code, repJSON.stdout, repJSON.stderr)
	}
	rr := decodeJSON[replayResp](t, repJSON.stdout)
	if !rr.OK || rr.JobsCount != 1 || rr.RunsCount != 1 || len(rr.Results) != 4 {
		t.Fatalf("cloud replay --json 结构不符：%+v", rr)
	}
	for _, item := range rr.Results {
		if item.UncoveredJobs != 0 || item.BatchCompletionP50Sec <= 0 || item.DecisionSummary == "" {
			t.Fatalf("cloud replay --json 缺少新增观测字段：%+v", item)
		}
	}

	// 非法 --idle 参数返回用法错误
	badIdle := runApp(t, e.configPath, "", "cloud", "replay", "--idle", "-10")
	if badIdle.code != exitUsage {
		t.Fatalf("负数 --idle 应返回 usage 错误：code=%d err=%q", badIdle.code, badIdle.stderr)
	}
}

func TestCloudTemplateNominalCapacityCLI(t *testing.T) {
	e := newCloudTestEnv(t)
	const creds = `{"type":"service_account","client_email":"nom@p.iam.gserviceaccount.com","private_key":"k"}`
	e.fakeCloud.SetCredentialsHint("nom@p.iam.gserviceaccount.com (key:n1)")
	if r := runApp(t, e.configPath, creds, "cloud", "provider", "create", "--name", "gcp-nom", "--project-id", "proj-nom"); r.code != exitOK {
		t.Fatalf("create provider 失败：%s", r.stderr)
	}

	// 多任务模板不允许开启 --nominal-capacity
	bad := runApp(t, e.configPath, "",
		"cloud", "template", "create",
		"--provider", "gcp-nom", "--name", "bad-multi",
		"--platforms", "linux/amd64", "--executors", "oci",
		"--cpu", "4", "--memory-gib", "8", "--max-jobs", "2", "--nominal-capacity",
		"--machine-type", "e2-custom-4-8192", "--image", "projects/p/global/images/linux", "--zones", "us-central1-a",
	)
	if bad.code != exitUsage {
		t.Fatalf("多任务模板开启 --nominal-capacity 应报 usage 错误：code=%d err=%q", bad.code, bad.stderr)
	}

	// 独占 4C8G 模板开启 --nominal-capacity，核对 list/get 文本与 JSON
	if r := runApp(t, e.configPath, "",
		"cloud", "template", "create",
		"--provider", "gcp-nom", "--name", "linux-4c8g",
		"--platforms", "linux/amd64", "--executors", "oci,host",
		"--cpu", "4", "--memory-gib", "8", "--max-jobs", "1", "--nominal-capacity",
		"--machine-type", "e2-custom-4-8192", "--image", "projects/p/global/images/linux", "--zones", "us-central1-a",
	); r.code != exitOK {
		t.Fatalf("create 4C8G 模板失败：%s", r.stderr)
	}

	listTxt := runApp(t, e.configPath, "", "cloud", "template", "list")
	if listTxt.code != exitOK || !strings.Contains(listTxt.stdout, "4C8G(套餐，规划7.5GiB)") {
		t.Fatalf("template list 文本应展示套餐规格与规划内存：code=%d out=%q err=%q", listTxt.code, listTxt.stdout, listTxt.stderr)
	}
	getTxt := runApp(t, e.configPath, "", "cloud", "template", "get", "linux-4c8g")
	if getTxt.code != exitOK || !strings.Contains(getTxt.stdout, "套餐规格：4 CPU / 8 GiB（4C8G") || !strings.Contains(getTxt.stdout, "规划可调度内存（严格模式）：7.5 GiB") {
		t.Fatalf("template get 文本应展示套餐规格与规划可调度内存：code=%d out=%q err=%q", getTxt.code, getTxt.stdout, getTxt.stderr)
	}

	type getResp struct {
		OK       bool              `json:"ok"`
		Template cloudTemplateJSON `json:"template"`
	}
	getJSON := runApp(t, e.configPath, "", "cloud", "template", "get", "linux-4c8g", "--json")
	if getJSON.code != exitOK {
		t.Fatalf("template get --json 失败：%s", getJSON.stderr)
	}
	got := decodeJSON[getResp](t, getJSON.stdout)
	if !got.OK || !got.Template.NominalCapacity || got.Template.MemoryGiB != 8 || got.Template.SchedulableMemoryGiB != 7.5 {
		t.Fatalf("template get --json 标称字段不符：%+v", got.Template)
	}

	// 通过 --no-nominal-capacity 关闭标称匹配
	if r := runApp(t, e.configPath, "", "cloud", "template", "update", "linux-4c8g", "--no-nominal-capacity"); r.code != exitOK {
		t.Fatalf("update --no-nominal-capacity 失败：%s", r.stderr)
	}
	getJSON2 := runApp(t, e.configPath, "", "cloud", "template", "get", "linux-4c8g", "--json")
	got2 := decodeJSON[getResp](t, getJSON2.stdout)
	if got2.Template.NominalCapacity || got2.Template.SchedulableMemoryGiB != 8 {
		t.Fatalf("关闭标称匹配后回读不符：%+v", got2.Template)
	}

	// 在线 Runner 展示实测与标称套餐容量
	var runnerID int64
	if err := e.db.QueryRow(t.Context(), `INSERT INTO runners (name, public_key, state, last_seen_at)
		VALUES ('ep-4c8g-cli', '\x01', 'active', now()) RETURNING id`).Scan(&runnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(t.Context(), `INSERT INTO ci_runners (runner_id, pool, ephemeral, spot, platforms, executors, capacity)
		VALUES ($1, 'default', true, true, ARRAY['linux/amd64'], ARRAY['oci'], '{"machine":{"cpu":4,"memory":8375186227},"reserved":{"cpu":0,"memory":0},"max_jobs":1,"nominal":{"cpu":4,"memory":8589934592}}'::jsonb)`, runnerID); err != nil {
		t.Fatal(err)
	}
	rList := runApp(t, e.configPath, "", "runner", "list")
	if rList.code != exitOK || !strings.Contains(rList.stdout, "套餐 4 核 / 8.0 GiB") {
		t.Fatalf("runner list 应展示标称套餐：code=%d out=%q err=%q", rList.code, rList.stdout, rList.stderr)
	}
	rGet := runApp(t, e.configPath, "", "runner", "get", "ep-4c8g-cli")
	if rGet.code != exitOK || !strings.Contains(rGet.stdout, "标称套餐：4 核 / 8.0 GiB") || !strings.Contains(rGet.stdout, "机器 4 核 / 7.8 GiB") {
		t.Fatalf("runner get 应同时展示实测与标称套餐：code=%d out=%q err=%q", rGet.code, rGet.stdout, rGet.stderr)
	}
}
