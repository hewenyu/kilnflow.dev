package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
)

func assertWIFDryRunReadOnly(t *testing.T, rig *gcpImportRig, fg *fakeGcloudState, dry result) {
	t.Helper()
	if dry.code != exitOK {
		t.Fatalf("dry-run 失败：code=%d stdout=%s stderr=%s", dry.code, dry.stdout, dry.stderr)
	}
	dryOut := decodeJSON[gcpImportResultJSON](t, dry.stdout)
	if !dryOut.OK || !dryOut.DryRun || dryOut.Action != "create" || dryOut.Server != rig.srv.URL {
		t.Fatalf("dry-run 结果异常：%+v", dryOut)
	}
	d := dryOut.Discovered
	if d == nil || d.ProjectID.Value != "my-ci-proj" || d.ProjectNumber.Value != "123456789012" ||
		d.Network.Value != "global/networks/ci-vpc" || d.Subnetwork.Value != "regions/asia-east1/subnetworks/ci-sub" ||
		d.ServiceAccount.Value != "kiln-autoscale@my-ci-proj.iam.gserviceaccount.com" ||
		d.VMServiceAccountEmail.Value != "" || d.OIDCInitialized {
		t.Fatalf("dry-run discovered 异常：%+v", d)
	}
	if d.GcloudAccountHint != "al***@example.com" || strings.Contains(dry.stdout, "alice.admin@example.com") {
		t.Fatalf("gcloud 账号脱敏异常：hint=%q", d.GcloudAccountHint)
	}
	if rig.stsCount.Load() != 0 || rig.computeCount.Load() != 0 {
		t.Fatalf("dry-run 不应触发远端请求：sts=%d compute=%d", rig.stsCount.Load(), rig.computeCount.Load())
	}
	for _, call := range fg.recordedCalls() {
		joined := strings.Join(call, " ")
		if !strings.Contains(joined, "--configuration ci-profile") {
			t.Errorf("gcloud 调用缺少 --configuration ci-profile：%v", call)
		}
		if strings.Contains(joined, "config set") || strings.Contains(joined, "keys create") || strings.Contains(joined, "add-iam-policy-binding") {
			t.Errorf("发现禁止的写操作 gcloud 命令：%v", call)
		}
	}
}

func assertWIFExecAndDashboardConsistent(t *testing.T, rig *gcpImportRig, execRes result) gcpImportResultJSON {
	t.Helper()
	if execRes.code != exitOK {
		t.Fatalf("正式导入失败：code=%d stdout=%s stderr=%s", execRes.code, execRes.stdout, execRes.stderr)
	}
	execOut := decodeJSON[gcpImportResultJSON](t, execRes.stdout)
	if !execOut.OK || execOut.DryRun || execOut.Action != "create" || execOut.Provider == nil {
		t.Fatalf("正式导入结果异常：%+v", execOut)
	}
	if execOut.Provider.AuthMode != gcp.AuthModeWIFOIDC || execOut.Provider.HasCredentials || execOut.Provider.VMServiceAccountEmail != "" {
		t.Fatalf("WIF 云账号字段异常：%+v", execOut.Provider)
	}
	v := execOut.Verification
	if v == nil || !v.OK || !slices.Contains(v.Verified, "compute.projects.get") ||
		!slices.Contains(v.Verified, "compute.instances.list") || !slices.Contains(v.Verified, "compute.networks.get") ||
		!slices.Contains(v.Verified, "compute.subnetworks.get") || !slices.Contains(v.Unverified, "compute.instances.live_create") {
		t.Fatalf("远端分项验证结果异常：%+v", v)
	}
	if rig.vmCreates.Load() != 0 {
		t.Fatalf("仅导入云账号不应创建 VM，实际 vmCreates=%d", rig.vmCreates.Load())
	}

	env := &cloudTestEnv{t: t, srv: rig.srv, adminToken: rig.adminToken}
	env.loginDashboard()
	dash := env.dashboardAutoscaling()
	if dash.Data.GlobalEnabled || len(dash.Data.Providers) != 1 || dash.Data.Providers[0].Name != "gcp-my-ci-proj" ||
		dash.Data.Providers[0].ProjectID != "my-ci-proj" || dash.Data.Providers[0].Network != "global/networks/ci-vpc" ||
		dash.Data.Providers[0].HasCredentials {
		t.Fatalf("Dashboard 读回与 CLI 导入不一致：global=%t providers=%+v", dash.Data.GlobalEnabled, dash.Data.Providers)
	}
	cliGet := runApp(t, rig.cfgPath, "", "--json", "cloud", "provider", "get", "gcp-my-ci-proj")
	if cliGet.code != exitOK {
		t.Fatalf("cloud provider get 失败：%s", cliGet.stderr)
	}
	var getOut struct {
		OK       bool              `json:"ok"`
		Provider cloudProviderJSON `json:"provider"`
	}
	if err := json.Unmarshal([]byte(cliGet.stdout), &getOut); err != nil ||
		getOut.Provider.ID != dash.Data.Providers[0].ID ||
		getOut.Provider.Subnetwork != "regions/asia-east1/subnetworks/ci-sub" ||
		getOut.Provider.LastCheckedAt == 0 {
		t.Fatalf("CLI 读回异常：%s", cliGet.stdout)
	}
	return execOut
}

func TestGCPImportWIFDryRunExecuteDashboardConsistencyAndRenewalAfterRestart(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)
	fg := newDefaultFakeGcloud(publicURL + "/oidc")

	dry := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--configuration", "ci-profile", "--json")
	assertWIFDryRunReadOnly(t, rig, fg, dry)

	execRes := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--configuration", "ci-profile", "--json")
	execOut := assertWIFExecAndDashboardConsistent(t, rig, execRes)

	again := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--json")
	if again.code != exitOK {
		t.Fatalf("重复导入失败：code=%d stdout=%s stderr=%s", again.code, again.stdout, again.stderr)
	}
	againOut := decodeJSON[gcpImportResultJSON](t, again.stdout)
	if !againOut.OK || againOut.Action != "unchanged" || againOut.Provider.ID != execOut.Provider.ID {
		t.Fatalf("重复执行应返回 unchanged 且保留同 ID：%+v", againOut)
	}

	fg.mu.Lock()
	fg.disconnected = true
	fg.mu.Unlock()
	prevSTS := rig.stsCount.Load()
	prevIAM := rig.iamCount.Load()
	expiredNow := rig.now.Load().Add(2 * time.Hour)
	rig.now.Store(&expiredNow)
	rig.startServer()

	retest := runApp(t, rig.cfgPath, "", "--json", "cloud", "provider", "test", "gcp-my-ci-proj")
	if retest.code != exitOK {
		t.Fatalf("重启后 WIF 自动续期查询失败：code=%d stdout=%s stderr=%s", retest.code, retest.stdout, retest.stderr)
	}
	if rig.stsCount.Load() <= prevSTS || rig.iamCount.Load() <= prevIAM {
		t.Fatalf("重启+过期后应重新通过 STS/IAM 续期：sts %d->%d, iam %d->%d",
			prevSTS, rig.stsCount.Load(), prevIAM, rig.iamCount.Load())
	}
}

func TestGCPImportPrerequisitesBlocking(t *testing.T) {
	t.Run("缺少 WIF Provider 阻塞并给出建池与离线 JWKS 指引", func(t *testing.T) {
		const publicURL = "https://kiln.example.com"
		rig := newGCPImportRig(t, publicURL)
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.wifPools = nil
		fg.wifProviders = map[string][]gcloudWIFProvider{}

		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--json")
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if res.code != exitError || out.OK || out.ErrorCode != "missing_wif_provider" {
			t.Fatalf("期望 missing_wif_provider：code=%d out=%+v", res.code, out)
		}
		steps := strings.Join(out.NextSteps, "\n")
		for _, want := range []string{"workload-identity-pools create", "--jwk-json-path", "kiln cloud oidc jwks", "roles/iam.workloadIdentityUser"} {
			if !strings.Contains(steps, want) {
				t.Fatalf("next_steps 缺少 %q：%v", want, out.NextSteps)
			}
		}
	})

	t.Run("缺少 WIF SA 绑定与 Compute 权限明确阻塞", func(t *testing.T) {
		const publicURL = "https://kiln.example.com"
		rig := newGCPImportRig(t, publicURL)
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.saIAMPolicy = &gcloudIAMPolicy{}
		fg.projIAMPolicy = &gcloudIAMPolicy{}

		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if res.code != exitError || out.OK || out.ErrorCode != "missing_wif_iam_binding" {
			t.Fatalf("期望 missing_wif_iam_binding：code=%d out=%+v", res.code, out)
		}
		if !hasPrereqStatus(out.Prerequisites, "gcp.wif.iam_binding", prereqMissing) ||
			!hasPrereqStatus(out.Prerequisites, "gcp.sa.compute_iam", prereqUnverified) {
			t.Fatalf("prerequisites 应报告缺失 WIF 绑定并将未见项目直绑的 Compute 权限标为 unverified：%+v", out.Prerequisites)
		}
	})

	t.Run("Server 非 HTTPS 时阻塞", func(t *testing.T) {
		const publicURL = "http://kiln.local:8080"
		rig := newGCPImportRig(t, publicURL)
		fg := newDefaultFakeGcloud(publicURL + "/oidc")

		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if res.code != exitError || out.OK || out.ErrorCode != "oidc_not_https_ready" {
			t.Fatalf("期望 oidc_not_https_ready：code=%d out=%+v", res.code, out)
		}
	})
}

func TestGCPImportUpdateFailurePreservesExistingConfig(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)
	fg := newDefaultFakeGcloud(publicURL + "/oidc")

	first := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--cluster-tag", "prod-v1", "--max-instances", "6", "--json")
	if first.code != exitOK {
		t.Fatalf("首次导入失败：code=%d stdout=%s", first.code, first.stdout)
	}

	// 令远端 Compute 探测失败，尝试更新 cluster-tag 与 max-instances，应拒绝写入并保留原配置。
	rig.failCompute.Store(true)
	updFail := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--cluster-tag", "prod-v2", "--max-instances", "15", "--json")
	if updFail.code != exitError {
		t.Fatalf("探测失败时更新应返回非零退出码，实际 %d", updFail.code)
	}
	failOut := decodeJSON[gcpImportResultJSON](t, updFail.stdout)
	if failOut.OK || failOut.ErrorCode != "connection_test_failed" || failOut.Verification == nil || failOut.Verification.OK {
		t.Fatalf("更新失败 JSON 异常：%+v", failOut)
	}

	// 验证原可用配置未被破坏。
	getRes := runApp(t, rig.cfgPath, "", "--json", "cloud", "provider", "get", "gcp-my-ci-proj")
	var got struct {
		Provider cloudProviderJSON `json:"provider"`
	}
	_ = json.Unmarshal([]byte(getRes.stdout), &got)
	if got.Provider.ClusterTag != "prod-v1" || got.Provider.MaxInstances != 6 {
		t.Fatalf("更新失败后原配置应完整保留，实际：%+v", got.Provider)
	}

	// 恢复远端可用后重试更新成功。
	rig.failCompute.Store(false)
	updOK := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--cluster-tag", "prod-v2", "--max-instances", "15", "--json")
	if updOK.code != exitOK {
		t.Fatalf("恢复后重试更新失败：code=%d stdout=%s", updOK.code, updOK.stdout)
	}
	okOut := decodeJSON[gcpImportResultJSON](t, updOK.stdout)
	if !okOut.OK || okOut.Action != "update" || okOut.Provider.ClusterTag != "prod-v2" || okOut.Provider.MaxInstances != 15 {
		t.Fatalf("更新成功后响应异常：%+v", okOut)
	}
}

func TestGCPImportOrgCustomRoleCrossProjectWIFCustomSubjectAndNextSteps(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)

	t.Run("组织级自定义角色标为 unverified 而不硬阻塞", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.projIAMPolicy = &gcloudIAMPolicy{
			Bindings: []struct {
				Role    string   `json:"role"`
				Members []string `json:"members"`
			}{
				{
					Role:    "organizations/99887766/roles/kilnComputeMinimal",
					Members: []string{"serviceAccount:kiln-autoscale@my-ci-proj.iam.gserviceaccount.com"},
				},
			},
		}
		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if res.code != exitOK || !out.OK || !hasPrereqStatus(out.Prerequisites, "gcp.sa.compute_iam", prereqUnverified) {
			t.Fatalf("组织级自定义角色应标 unverified 而非阻塞：code=%d out=%+v", res.code, out)
		}
	})

	t.Run("显式 WIF Audience 同项目 ID 规范化与跨项目集中 WIF Pool 校验", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		sameProjID := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--wif-audience", "//iam.googleapis.com/projects/my-ci-proj/locations/global/workloadIdentityPools/kiln/providers/kiln-oidc",
			"--json")
		sameOut := decodeJSON[gcpImportResultJSON](t, sameProjID.stdout)
		wantCanon := "//iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/kiln/providers/kiln-oidc"
		if sameProjID.code != exitOK || !sameOut.OK || sameOut.Discovered.WIFAudience.Value != wantCanon {
			t.Fatalf("同项目 ID 的 --wif-audience 应规范化为数字项目编号：code=%d out=%+v", sameProjID.code, sameOut)
		}

		const hubNum = "999888777666"
		hubAud := "//iam.googleapis.com/projects/" + hubNum + "/locations/global/workloadIdentityPools/shared-pool/providers/kiln-oidc"
		fg.wifByProject = map[string]map[string][]gcloudWIFProvider{
			hubNum: {
				"shared-pool": {{
					Name:  "projects/" + hubNum + "/locations/global/workloadIdentityPools/shared-pool/providers/kiln-oidc",
					State: "ACTIVE",
					OIDC: &struct {
						IssuerURI        string   `json:"issuerUri"`
						AllowedAudiences []string `json:"allowedAudiences"`
					}{IssuerURI: publicURL + "/oidc"},
				}},
			},
		}
		fg.saIAMPolicy = &gcloudIAMPolicy{
			Bindings: []struct {
				Role    string   `json:"role"`
				Members []string `json:"members"`
			}{
				{
					Role:    wifRoleName,
					Members: []string{"principal://iam.googleapis.com/projects/" + hubNum + "/locations/global/workloadIdentityPools/shared-pool/subject/kiln:cloud:gcp:gcp-my-ci-proj"},
				},
			},
		}
		hubRes := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--wif-audience", hubAud, "--json")
		hubOut := decodeJSON[gcpImportResultJSON](t, hubRes.stdout)
		if hubRes.code != exitOK || !hubOut.OK || !hasPrereqStatus(hubOut.Prerequisites, "gcp.wif.provider", prereqOK) {
			t.Fatalf("跨项目集中 WIF Pool 应按 pool 项目号查询并通过：code=%d out=%+v", hubRes.code, hubOut)
		}
	})

	t.Run("组织或文件夹继承 Compute 角色时不硬拦截并交由远端探测验证", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.projIAMPolicy = &gcloudIAMPolicy{}

		dry := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		dryOut := decodeJSON[gcpImportResultJSON](t, dry.stdout)
		if dry.code != exitOK || !dryOut.OK || !hasPrereqStatus(dryOut.Prerequisites, "gcp.sa.compute_iam", prereqUnverified) {
			t.Fatalf("继承角色在项目级无直绑时 dry-run 应标 unverified 而非阻塞：code=%d out=%+v", dry.code, dryOut)
		}

		applied := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud",
			"--name", "gcp-inherited-iam",
			"--wif-subject", "kiln:cloud:gcp:gcp-my-ci-proj", "--json")
		appOut := decodeJSON[gcpImportResultJSON](t, applied.stdout)
		if applied.code != exitOK || !appOut.OK || appOut.Verification == nil || !appOut.Verification.OK {
			t.Fatalf("继承角色经远端探测通过后应完成导入：code=%d out=%+v", applied.code, appOut)
		}
	})

	t.Run("自定义 wif_subject 幂等重跑保留原值且 dry-run next_steps 保留全部显式参数", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		const customSub = "custom:team:gcp-prod"
		fg.saIAMPolicy = &gcloudIAMPolicy{
			Bindings: []struct {
				Role    string   `json:"role"`
				Members []string `json:"members"`
			}{
				{
					Role:    wifRoleName,
					Members: []string{"principal://iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/kiln/subject/" + customSub},
				},
			},
		}
		dry := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--zone", "asia-east1-b", "--cluster-tag", "team-ci", "--max-instances", "9",
			"--wif-pool", "kiln", "--wif-provider", "kiln-oidc", "--wif-subject", customSub, "--json")
		dryOut := decodeJSON[gcpImportResultJSON](t, dry.stdout)
		if dry.code != exitOK || !dryOut.OK || len(dryOut.NextSteps) == 0 {
			t.Fatalf("dry-run 失败：code=%d out=%+v", dry.code, dryOut)
		}
		hint := dryOut.NextSteps[0]
		for _, flagPart := range []string{"--zone asia-east1-b", "--cluster-tag team-ci", "--max-instances 9", "--wif-pool kiln", "--wif-provider kiln-oidc", "--wif-subject " + customSub} {
			if !strings.Contains(hint, flagPart) {
				t.Fatalf("dry-run next_steps 缺少 %q：%s", flagPart, hint)
			}
		}

		created := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--wif-subject", customSub, "--json")
		if created.code != exitOK {
			t.Fatalf("创建自定义 subject 失败：code=%d stdout=%s", created.code, created.stdout)
		}

		// 不传 --wif-subject 重跑应自动保留已有 WIF 账号的自定义 subject 并返回 unchanged。
		rerun := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--json")
		rerunOut := decodeJSON[gcpImportResultJSON](t, rerun.stdout)
		if rerun.code != exitOK || !rerunOut.OK || rerunOut.Action != "unchanged" || rerunOut.Discovered.WIFSubject.Value != customSub {
			t.Fatalf("不传 --wif-subject 重跑应保留原值并返回 unchanged：code=%d out=%+v", rerun.code, rerunOut)
		}
	})
}
