package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
)

func TestGCPImportRegionSubnetConflictAndResolution(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)
	fg := newDefaultFakeGcloud(publicURL + "/oidc")
	// 活动 gcloud 默认区域是 us-central1，但项目专用子网 ci-sub 在 asia-east1。
	fg.cfgRegion = "us-central1"
	fg.cfgZone = "us-central1-a"

	blocked := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
	if blocked.code != exitError {
		t.Fatalf("区域与专用子网冲突应返回退出码 1，实际 %d stdout=%s", blocked.code, blocked.stdout)
	}
	out := decodeJSON[gcpImportResultJSON](t, blocked.stdout)
	if out.OK || out.ErrorCode != "region_subnet_conflict" {
		t.Fatalf("期望 region_subnet_conflict，实际：%+v", out)
	}
	wantCand := "--region asia-east1 --network global/networks/ci-vpc --subnet regions/asia-east1/subnetworks/ci-sub"
	if !slices.Contains(out.Candidates, wantCand) {
		t.Fatalf("candidates 缺少 %q，实际：%v", wantCand, out.Candidates)
	}

	// 按候选项显式指定 --region 与 --subnet 后预览及执行均通过。
	resolved := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--region", "asia-east1",
		"--subnet", "regions/asia-east1/subnetworks/ci-sub", "--json")
	if resolved.code != exitOK {
		t.Fatalf("显式指定区域与子网后应通过：code=%d stdout=%s stderr=%s", resolved.code, resolved.stdout, resolved.stderr)
	}
	resOut := decodeJSON[gcpImportResultJSON](t, resolved.stdout)
	if !resOut.OK || resOut.Action != "create" ||
		resOut.Discovered.Region.Source != sourceFlag ||
		resOut.Discovered.Subnetwork.Source != sourceFlag ||
		resOut.Discovered.Network.Value != "global/networks/ci-vpc" {
		t.Fatalf("冲突解决后导入结果异常：%+v", resOut)
	}
}

func TestGCPImportUnverifiedTruthfulnessAndSAFiltering(t *testing.T) {
	t.Run("本机无权查 IAM policy 时如实标为 unverified 而不误报 ok", func(t *testing.T) {
		const publicURL = "https://kiln.example.com"
		rig := newGCPImportRig(t, publicURL)
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.saIAMErr = errors.New("ERROR: PERMISSION_DENIED: 403")
		fg.projIAMErr = errors.New("ERROR: PERMISSION_DENIED: 403")

		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		if res.code != exitOK {
			t.Fatalf("IAM policy 不可读时 dry-run 应如实标 unverified：code=%d stdout=%s", res.code, res.stdout)
		}
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if !hasPrereqStatus(out.Prerequisites, "gcp.wif.iam_binding", prereqUnverified) ||
			!hasPrereqStatus(out.Prerequisites, "gcp.sa.compute_iam", prereqUnverified) {
			t.Fatalf("IAM 策略无权查询时必须标为 unverified：%+v", out.Prerequisites)
		}
	})

	t.Run("多自定义 SA 排除默认 SA 并返回 candidates", func(t *testing.T) {
		const publicURL = "https://kiln.example.com"
		rig := newGCPImportRig(t, publicURL)
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.serviceAccounts = append(fg.serviceAccounts, gcloudServiceAccount{
			Email: "kiln-other@my-ci-proj.iam.gserviceaccount.com",
		})

		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if res.code != exitError || out.ErrorCode != "ambiguous_service_account" || len(out.Candidates) != 2 {
			t.Fatalf("期望 ambiguous_service_account 与 2 个自定义 SA 候选项：code=%d out=%+v", res.code, out)
		}
		for _, c := range out.Candidates {
			if strings.Contains(c, "developer.gserviceaccount.com") || strings.Contains(c, "appspot.gserviceaccount.com") {
				t.Fatalf("候选项不应包含默认高权限 SA：%v", out.Candidates)
			}
		}
	})
}

func TestGCPImportServiceAccountKeyCompatibilityAndRedaction(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)
	fg := newDefaultFakeGcloud(publicURL + "/oidc")

	// 1. 拒绝本机 ADC authorized_user 刷新令牌，且严禁泄露 refresh_token。
	const fakeRefresh = "1//0gSUPER_SECRET_REFRESH_TOKEN_NEVER_LEAK"
	adcJSON := fmt.Sprintf(`{"type":"authorized_user","client_id":"cid","client_secret":"csec","refresh_token":%q}`, fakeRefresh)
	adcRes := runAppWithGcloud(t, rig.cfgPath, adcJSON, fg,
		"cloud", "gcp", "import", "--from-gcloud", "--auth-mode", "service_account_key", "--credentials-file", "-", "--json")
	if adcRes.code != exitError {
		t.Fatalf("ADC authorized_user 必须被拒绝，实际 code=%d", adcRes.code)
	}
	adcOut := decodeJSON[gcpImportResultJSON](t, adcRes.stdout)
	if adcOut.ErrorCode != "unsupported_credentials_type" {
		t.Fatalf("期望 unsupported_credentials_type，实际：%+v", adcOut)
	}
	if strings.Contains(adcRes.stdout+adcRes.stderr, fakeRefresh) {
		t.Fatal("输出或错误中泄露了 ADC refresh_token")
	}

	// 2. 兼容 service_account_key 模式导入与幂等重试（同密钥返回 unchanged，不轮换凭据）。
	saJSON, privPEM := makeTestServiceAccountJSON(t, "kiln-autoscale@my-ci-proj.iam.gserviceaccount.com", "keyid1234567890")
	keyFile := filepath.Join(t.TempDir(), "sa.json")
	if err := os.WriteFile(keyFile, saJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	imp := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--auth-mode", "service_account_key",
		"--credentials-file", keyFile, "--name", "gcp-legacy-sa", "--json")
	if imp.code != exitOK {
		t.Fatalf("service_account_key 模式导入失败：code=%d stdout=%s stderr=%s", imp.code, imp.stdout, imp.stderr)
	}
	impOut := decodeJSON[gcpImportResultJSON](t, imp.stdout)
	if !impOut.OK || impOut.Action != "create" || impOut.Provider.AuthMode != gcp.AuthModeServiceAccountKey ||
		!impOut.Provider.HasCredentials || !strings.Contains(impOut.Provider.CredentialsHint, "key:keyid123") {
		t.Fatalf("service_account_key 导入响应异常：%+v", impOut)
	}

	retry := runAppWithGcloud(t, rig.cfgPath, "", fg,
		"cloud", "gcp", "import", "--from-gcloud", "--auth-mode", "service_account_key",
		"--credentials-file", keyFile, "--name", "gcp-legacy-sa", "--json")
	if retry.code != exitOK {
		t.Fatalf("重复导入失败：code=%d stdout=%s", retry.code, retry.stdout)
	}
	retryOut := decodeJSON[gcpImportResultJSON](t, retry.stdout)
	if retryOut.Action != "unchanged" {
		t.Fatalf("相同密钥重复导入应返回 unchanged（不轮换凭据），实际 action=%q diff=%+v", retryOut.Action, retryOut.Diff)
	}

	// 3. 验证全链路脱敏：stdout、stderr 与审计日志均不含私钥、访问令牌或 admin token。
	issuedTok, _ := rig.lastToken.Load().(string)
	combined := imp.stdout + imp.stderr + retry.stdout + retry.stderr
	for _, secret := range []string{privPEM, "BEGIN PRIVATE KEY", issuedTok, rig.adminToken} {
		if secret != "" && strings.Contains(combined, secret) {
			t.Fatalf("CLI 输出泄露敏感信息 %q", secret[:min(24, len(secret))])
		}
	}
	rows, err := rig.db.Query(t.Context(), `SELECT detail::text FROM audit_log`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var detail string
		if err := rows.Scan(&detail); err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{privPEM, "BEGIN PRIVATE KEY", issuedTok, rig.adminToken} {
			if secret != "" && strings.Contains(detail, secret) {
				t.Fatalf("审计日志泄露敏感信息：%s", detail)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestGCPImportUsageErrorsAndNoSecretsInArgs(t *testing.T) {
	cfg := isolate(t)

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"缺少 --from-gcloud", []string{"--json", "cloud", "gcp", "import"}},
		{"多余位置参数", []string{"--json", "cloud", "gcp", "import", "--from-gcloud", "extra-arg"}},
		{"wif_oidc 禁止 --credentials-file", []string{"--json", "cloud", "gcp", "import", "--from-gcloud", "--credentials-file", "k.json"}},
		{"service_account_key 禁止 --wif-audience", []string{"--json", "cloud", "gcp", "import", "--from-gcloud", "--auth-mode", "service_account_key", "--wif-audience", "a"}},
		{"非法 auth-mode", []string{"--json", "cloud", "gcp", "import", "--from-gcloud", "--auth-mode", "adc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runApp(t, cfg, "", tc.args...)
			if res.code != exitUsage {
				t.Fatalf("期望退出码 %d，实际 %d stdout=%s stderr=%s", exitUsage, res.code, res.stdout, res.stderr)
			}
			var out map[string]any
			if err := json.Unmarshal([]byte(res.stdout), &out); err != nil || out["ok"] != false || out["error_code"] != "usage_error" {
				t.Fatalf("用法错误 JSON 异常：%s", res.stdout)
			}
		})
	}

	// 验证 help 可发现。
	for _, args := range [][]string{
		{"cloud", "gcp", "--help"},
		{"cloud", "gcp", "import", "--help"},
	} {
		res := runApp(t, cfg, "", args...)
		if res.code != exitOK || !strings.Contains(res.stdout, "from-gcloud") {
			t.Fatalf("help 输出异常 (%v)：code=%d stdout=%s stderr=%s", args, res.code, res.stdout, res.stderr)
		}
	}
}

func TestGCPImportAmbiguitiesAPIsAndHumanOutput(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)

	t.Run("多项目未设默认项目返回 ambiguous_project", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.cfgProject = ""
		fg.projects = []gcloudProject{
			{ProjectID: "proj-alpha", ProjectNumber: "111", LifecycleState: "ACTIVE"},
			{ProjectID: "proj-beta", ProjectNumber: "222", LifecycleState: "ACTIVE"},
		}
		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		if res.code != exitError {
			t.Fatalf("期望退出码 1，实际 %d", res.code)
		}
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if out.ErrorCode != "ambiguous_project" || !slices.Contains(out.Candidates, "--project proj-alpha") || !slices.Contains(out.Candidates, "--project proj-beta") {
			t.Fatalf("ambiguous_project 响应异常：%+v", out)
		}
	})

	t.Run("同区域多子网返回 ambiguous_subnet", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.subnets = append(fg.subnets, gcloudSubnetwork{
			Name:     "ci-sub-2",
			Network:  "https://www.googleapis.com/compute/v1/projects/my-ci-proj/global/networks/ci-vpc",
			Region:   "https://www.googleapis.com/compute/v1/projects/my-ci-proj/regions/asia-east1",
			SelfLink: "https://www.googleapis.com/compute/v1/projects/my-ci-proj/regions/asia-east1/subnetworks/ci-sub-2",
		})
		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		if res.code != exitError {
			t.Fatalf("期望退出码 1，实际 %d", res.code)
		}
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if out.ErrorCode != "ambiguous_subnet" || len(out.Candidates) != 2 {
			t.Fatalf("ambiguous_subnet 响应异常：%+v", out)
		}
	})

	t.Run("缺少必需 API 返回 missing_apis", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.enabledAPIs = []string{"compute.googleapis.com"}
		res := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		if res.code != exitError {
			t.Fatalf("期望退出码 1，实际 %d", res.code)
		}
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if out.ErrorCode != "missing_apis" || !strings.Contains(strings.Join(out.NextSteps, " "), "gcloud services enable") {
			t.Fatalf("missing_apis 响应异常：%+v", out)
		}
	})

	t.Run("显式传默认 Compute SA 被拒绝", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		res := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--service-account", "123456789012-compute@developer.gserviceaccount.com", "--json")
		if res.code != exitError {
			t.Fatalf("期望退出码 1，实际 %d", res.code)
		}
		out := decodeJSON[gcpImportResultJSON](t, res.stdout)
		if out.ErrorCode != "default_service_account_forbidden" {
			t.Fatalf("期望 default_service_account_forbidden，实际：%+v", out)
		}
	})

	t.Run("人类可读输出与敏感信息脱敏函数", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		human := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run")
		if human.code != exitOK || !strings.Contains(human.stdout, "my-ci-proj") || !strings.Contains(human.stdout, "al***@example.com") {
			t.Fatalf("人类可读 dry-run 输出异常：code=%d stdout=%s stderr=%s", human.code, human.stdout, human.stderr)
		}
		redacted := redactGcloudText(`Bearer abc.def ya29.tok123 1//ref456 {"refresh_token":"sec"} -----BEGIN PRIVATE KEY-----abc-----END PRIVATE KEY-----`)
		for _, leaked := range []string{"abc.def", "ya29.tok123", "1//ref456", `"sec"`, "BEGIN PRIVATE KEY"} {
			if strings.Contains(redacted, leaked) {
				t.Fatalf("redactGcloudText 未脱敏 %q：%s", leaked, redacted)
			}
		}
	})
}

func TestGCPImportNetworkDiscoveryAndExplicitSubnetEdgeCases(t *testing.T) {
	const publicURL = "https://kiln.example.com"
	rig := newGCPImportRig(t, publicURL)

	t.Run("无权列举网络且未显式指定时阻塞并记录 unverified，显式指定后放行", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.networksErr = errors.New("ERROR: PERMISSION_DENIED: 403 compute.networks.list")
		fg.subnetsErr = errors.New("ERROR: PERMISSION_DENIED: 403 compute.subnetworks.list")

		blocked := runAppWithGcloud(t, rig.cfgPath, "", fg, "cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--json")
		out := decodeJSON[gcpImportResultJSON](t, blocked.stdout)
		if blocked.code != exitError || out.ErrorCode != "network_discovery_failed" ||
			!hasPrereqStatus(out.Prerequisites, "gcp.network_discovery", prereqUnverified) {
			t.Fatalf("无权列举网络未显式指定时应阻塞并标 unverified：code=%d out=%+v", blocked.code, out)
		}

		explicit := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--network", "global/networks/ci-vpc", "--subnet", "regions/asia-east1/subnetworks/ci-sub", "--json")
		expOut := decodeJSON[gcpImportResultJSON](t, explicit.stdout)
		if explicit.code != exitOK || !expOut.OK || !hasPrereqStatus(expOut.Prerequisites, "gcp.network_discovery", prereqUnverified) {
			t.Fatalf("显式指定网络子网时应保留 unverified 并允许预览：code=%d out=%+v", explicit.code, expOut)
		}
	})

	t.Run("同项目不存在的完整子网路径报错，跨项目 Shared VPC 放行", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		typo := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--subnet", "regions/asia-east1/subnetworks/nonexistent-sub", "--json")
		typoOut := decodeJSON[gcpImportResultJSON](t, typo.stdout)
		if typo.code != exitError || typoOut.ErrorCode != "subnet_not_found" {
			t.Fatalf("不存在的同项目完整子网路径应报 subnet_not_found：code=%d out=%+v", typo.code, typoOut)
		}

		shared := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--network", "projects/host-net-proj/global/networks/shared-vpc",
			"--subnet", "projects/host-net-proj/regions/asia-east1/subnetworks/shared-sub", "--json")
		sharedOut := decodeJSON[gcpImportResultJSON](t, shared.stdout)
		if shared.code != exitOK || !sharedOut.OK ||
			sharedOut.Discovered.Subnetwork.Value != "projects/host-net-proj/regions/asia-east1/subnetworks/shared-sub" {
			t.Fatalf("跨项目 Shared VPC 子网应放行：code=%d out=%+v", shared.code, sharedOut)
		}
	})

	t.Run("裸子网名复用 --zone 推导的区域，非法 --zone 直接报错", func(t *testing.T) {
		fg := newDefaultFakeGcloud(publicURL + "/oidc")
		fg.subnets = append(fg.subnets, gcloudSubnetwork{
			Name:     "ci-sub",
			Network:  "https://www.googleapis.com/compute/v1/projects/my-ci-proj/global/networks/ci-vpc",
			Region:   "https://www.googleapis.com/compute/v1/projects/my-ci-proj/regions/us-west1",
			SelfLink: "https://www.googleapis.com/compute/v1/projects/my-ci-proj/regions/us-west1/subnetworks/ci-sub",
		})
		byZone := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run",
			"--zone", "asia-east1-b", "--subnet", "ci-sub", "--json")
		byZoneOut := decodeJSON[gcpImportResultJSON](t, byZone.stdout)
		if byZone.code != exitOK || !byZoneOut.OK ||
			byZoneOut.Discovered.Subnetwork.Value != "regions/asia-east1/subnetworks/ci-sub" {
			t.Fatalf("--zone 应消歧同名裸子网：code=%d out=%+v", byZone.code, byZoneOut)
		}

		badZone := runAppWithGcloud(t, rig.cfgPath, "", fg,
			"cloud", "gcp", "import", "--from-gcloud", "--dry-run", "--zone", "invalidzone", "--json")
		badOut := decodeJSON[gcpImportResultJSON](t, badZone.stdout)
		if badZone.code != exitError || badOut.ErrorCode != "invalid_zone" {
			t.Fatalf("非法 --zone 应报 invalid_zone：code=%d out=%+v", badZone.code, badOut)
		}
	})
}
