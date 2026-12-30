package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/fakecloud"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/admin"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/server/web"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

type cloudTestEnv struct {
	t          *testing.T
	db         *store.DB
	autoscale  *autoscale.Store
	fakeCloud  *fakecloud.Driver
	srv        *httptest.Server
	configPath string
	adminToken string
	dashCookie *http.Cookie
	dashCSRF   string
}

func newCloudTestEnv(t *testing.T) *cloudTestEnv {
	t.Helper()
	db := store.New(pgtest.Pool(t))
	masterKey := []byte("0123456789abcdef0123456789abcdef")
	asStore := autoscale.NewStore(db, masterKey)
	fakeDrv := fakecloud.NewDriver(cloud.KindGCP)
	hub := notify.NewHub()
	log := slog.New(slog.DiscardHandler)

	svc := admin.New(admin.Config{MasterKey: masterKey}, admin.Deps{
		DB:        db,
		Autoscale: asStore,
		Cloud:     cloud.NewRegistry(fakeDrv),
		Hub:       hub,
		Log:       log,
	})
	const token = "cli-cloud-admin-token-0123456789"
	keys := auth.NewKeys([]byte("token-key"), []byte("cas-key"), token)
	dash, err := web.New(web.Config{
		PublicURL:           "https://kiln.example.com",
		Admins:              map[string]bool{"alice": true},
		MasterKeyConfigured: true,
	}, web.Deps{
		DB:      db,
		Admin:   svc,
		Keys:    keys,
		Log:     log,
		AppSlug: func() string { return "kiln-test" },
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	route, h := admin.NewHandler(svc, keys)
	mux.Handle(route, h)
	dash.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfgPath := isolate(t)
	if err := saveConfig(cfgPath, cliConfig{Server: srv.URL, Token: token}); err != nil {
		t.Fatal(err)
	}

	env := &cloudTestEnv{
		t:          t,
		db:         db,
		autoscale:  asStore,
		fakeCloud:  fakeDrv,
		srv:        srv,
		configPath: cfgPath,
		adminToken: token,
	}
	env.loginDashboard()
	return env
}

func (e *cloudTestEnv) loginDashboard() {
	e.t.Helper()
	cl := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	form := url.Values{"token": {e.adminToken}}
	req, err := http.NewRequestWithContext(e.t.Context(), http.MethodPost, e.srv.URL+"/login", strings.NewReader(form.Encode()))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Kiln-UI", "1")
	resp, err := cl.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	for _, c := range resp.Cookies() {
		if c.Value != "" {
			e.dashCookie = c
			break
		}
	}
	if e.dashCookie == nil {
		e.t.Fatalf("Dashboard 登录未返回会话 cookie（HTTP %d）", resp.StatusCode)
	}
	page := e.dashboardAutoscaling()
	e.dashCSRF = page.CSRF
	if e.dashCSRF == "" {
		e.t.Fatal("Dashboard 页面未返回 CSRF token")
	}
}

type dashAutoscalingResp struct {
	CSRF string `json:"CSRF"`
	Data struct {
		Configured    bool `json:"Configured"`
		GlobalEnabled bool `json:"GlobalEnabled"`
		Providers     []struct {
			ID              int64  `json:"ID"`
			Name            string `json:"Name"`
			Kind            string `json:"Kind"`
			Enabled         bool   `json:"Enabled"`
			MaxInstances    int    `json:"MaxInstances"`
			ProjectID       string `json:"ProjectID"`
			Network         string `json:"Network"`
			ClusterTag      string `json:"ClusterTag"`
			CredentialsHint string `json:"CredentialsHint"`
			HasCredentials  bool   `json:"HasCredentials"`
			LastError       string `json:"LastError"`
		} `json:"Providers"`
		Templates []struct {
			ID           int64  `json:"ID"`
			Name         string `json:"Name"`
			ScaleMode    string `json:"ScaleMode"`
			MaxInstances int    `json:"MaxInstances"`
			Spot         bool   `json:"Spot"`
		} `json:"Templates"`
	} `json:"Data"`
}

func (e *cloudTestEnv) dashboardAutoscaling() dashAutoscalingResp {
	e.t.Helper()
	req, err := http.NewRequestWithContext(e.t.Context(), http.MethodGet, e.srv.URL+"/settings/autoscaling", nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("X-Kiln-UI", "1")
	req.AddCookie(e.dashCookie)
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("GET /settings/autoscaling HTTP %d: %s", resp.StatusCode, string(body))
	}
	var out dashAutoscalingResp
	if err := json.Unmarshal(body, &out); err != nil {
		e.t.Fatalf("解析 Dashboard 响应失败：%v\n%s", err, string(body))
	}
	return out
}

func (e *cloudTestEnv) dashboardPost(path string, form url.Values) {
	e.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf", e.dashCSRF)
	req, err := http.NewRequestWithContext(e.t.Context(), http.MethodPost, e.srv.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Kiln-UI", "1")
	req.Header.Set("Referer", e.srv.URL+"/settings/autoscaling")
	req.AddCookie(e.dashCookie)
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("POST %s HTTP %d: %s", path, resp.StatusCode, string(body))
	}
}

func decodeJSON[T any](t *testing.T, raw string) T {
	t.Helper()
	var out T
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("输出不是合法 JSON：%v\n原始输出：%s", err, raw)
	}
	return out
}

func TestCloudHelpAndGlobalJSONErrors(t *testing.T) {
	cfg := isolate(t)

	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"根帮助包含 cloud 与 --json", []string{"--help"}, []string{"cloud status", "cloud provider", "cloud template", "cloud instance", "cloud disk", "cloud usage", "--json"}},
		{"cloud 帮助", []string{"cloud", "--help"}, []string{"status", "enable", "disable", "provider", "template", "instance", "disk", "usage"}},
		{"provider 帮助", []string{"cloud", "provider", "--help"}, []string{"list", "get", "create", "update", "rotate-credentials", "enable", "disable", "test", "delete"}},
		{"template 帮助", []string{"cloud", "template", "--help"}, []string{"list", "get", "create", "update", "set-mode", "delete", "--cache-disk", "--no-cache-disk"}},
		{"instance 帮助", []string{"cloud", "instance", "--help"}, []string{"list", "terminate"}},
		{"disk 帮助", []string{"cloud", "disk", "--help"}, []string{"list", "delete", "--template"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runApp(t, cfg, "", tc.args...)
			if got.code != exitOK {
				t.Fatalf("退出码 = %d，stderr=%s", got.code, got.stderr)
			}
			for _, w := range tc.want {
				if !strings.Contains(got.stdout, w) {
					t.Errorf("帮助输出缺少 %q：\n%s", w, got.stdout)
				}
			}
		})
	}

	got := runApp(t, cfg, "", "--json", "cloud", "status")
	if got.code != exitError || got.stderr != "" {
		t.Fatalf("未登录 --json 期望退出码 1 且 stderr 为空：code=%d stderr=%q stdout=%q", got.code, got.stderr, got.stdout)
	}
	errObj := decodeJSON[jsonErrorEnvelope](t, got.stdout)
	if errObj.OK || errObj.ErrorCode != "not_logged_in" || errObj.Retryable || len(errObj.NextSteps) == 0 {
		t.Fatalf("结构化未登录错误异常：%+v", errObj)
	}

	got = runApp(t, cfg, "", "cloud", "template", "set-mode", "tpl-1", "bogus", "--json")
	if got.code != exitUsage || got.stderr != "" {
		t.Fatalf("非法模式期望退出码 2：code=%d stderr=%q stdout=%q", got.code, got.stderr, got.stdout)
	}
	errObj = decodeJSON[jsonErrorEnvelope](t, got.stdout)
	if errObj.ErrorCode != "usage_error" || len(errObj.Candidates) != 3 {
		t.Fatalf("非法模式错误异常：%+v", errObj)
	}

	got = runApp(t, cfg, "", "cloud", "provider", "create", "--name", "p1", "--project-id", "proj", "TOP-SECRET-CLI-ARG", "--json")
	if got.code != exitUsage || strings.Contains(got.stdout, "TOP-SECRET-CLI-ARG") || strings.Contains(got.stderr, "TOP-SECRET-CLI-ARG") {
		t.Fatalf("多余位置参数应报错且绝不回显参数：code=%d stdout=%q stderr=%q", got.code, got.stdout, got.stderr)
	}

	got = runApp(t, cfg, "", "--json=invalid", "cloud", "status")
	if got.code != exitUsage {
		t.Fatalf("非法 --json 值应返回退出码 2：code=%d", got.code)
	}

	for _, badArgs := range [][]string{
		{"cloud", "enable", "false", "--json"},
		{"cloud", "provider", "delete", "p1", "p2", "--json"},
		{"cloud", "template", "create", "--provider", "p1", "--name", "t1", "--memory-gib", "+Inf", "--json"},
		{"cloud", "template", "create", "--provider", "p1", "--name", "t1", "--memory-gib", "NaN", "--json"},
		{"cloud", "template", "update", "t1", "--memory-gib", "+Inf", "--json"},
		{"cloud", "template", "create", "--provider", "p1", "--name", "t1", "--memory-gib", "8", "--cache-disk", "--cache-disk-size-gb", "5", "--json"},
		{"cloud", "template", "create", "--provider", "p1", "--name", "t1", "--memory-gib", "8", "--cache-disk", "--cache-disk-size-gb", "70000", "--json"},
		{"cloud", "template", "create", "--provider", "p1", "--name", "t1", "--memory-gib", "8", "--cache-disk", "--cache-disk-size-gb", "0", "--json"},
		{"cloud", "template", "create", "--provider", "p1", "--name", "t1", "--memory-gib", "8", "--cache-disk-type", "   ", "--json"},
		{"cloud", "template", "update", "t1", "--cache-disk", "--no-cache-disk", "--json"},
		{"cloud", "template", "update", "t1", "--cache-disk", "--cache-disk-size-gb", "9", "--json"},
		{"cloud", "template", "update", "t1", "--cache-disk-type", "pd balanced", "--json"},
		{"cloud", "disk", "delete", "--json"},
		{"cloud", "disk", "delete", "d1", "d2", "--json"},
		{"cloud", "disk", "list", "extra", "--json"},
	} {
		res := runApp(t, cfg, "", badArgs...)
		if res.code != exitUsage || decodeJSON[jsonErrorEnvelope](t, res.stdout).ErrorCode != "usage_error" {
			t.Fatalf("%v 应返回 usage_error 与退出码 2：code=%d stdout=%s", badArgs, res.code, res.stdout)
		}
	}
}

func TestCloudCLIProviderCRUDTestRotateAndErrors(t *testing.T) {
	e := newCloudTestEnv(t)

	const secretOne = `{"type":"service_account","client_email":"sa1@proj.iam.gserviceaccount.com","private_key":"ULTRA-SECRET-ONE"}`
	const secretTwo = `{"type":"service_account","client_email":"sa2@proj.iam.gserviceaccount.com","private_key":"ULTRA-SECRET-TWO"}`

	type providerResp struct {
		OK       bool              `json:"ok"`
		Provider cloudProviderJSON `json:"provider"`
	}
	type testResp struct {
		OK       bool                      `json:"ok"`
		Provider cloudProviderJSON         `json:"provider"`
		Report   cloudConnectionReportJSON `json:"report"`
	}

	e.fakeCloud.SetCredentialsHint("sa1@proj.iam.gserviceaccount.com (key:1111aaaa)")
	got := runApp(t, e.configPath, secretOne,
		"cloud", "provider", "create",
		"--name", "gcp-prod",
		"--project-id", "my-gcp-proj",
		"--network", "global/networks/ci-vpc",
		"--subnetwork", "regions/us-central1/subnetworks/ci-sub",
		"--cluster-tag", "prod-ci",
		"--vm-service-account", "vm-only@my-gcp-proj.iam.gserviceaccount.com",
		"--max-instances", "8",
		"--json",
	)
	if got.code != exitOK {
		t.Fatalf("create provider 失败：code=%d stdout=%s stderr=%s", got.code, got.stdout, got.stderr)
	}
	if strings.Contains(got.stdout, "ULTRA-SECRET-ONE") || strings.Contains(got.stderr, "ULTRA-SECRET-ONE") {
		t.Fatal("create provider 输出泄露凭据")
	}
	created := decodeJSON[providerResp](t, got.stdout)
	provID := created.Provider.ID
	if !created.OK || created.Provider.Name != "gcp-prod" || created.Provider.VMServiceAccountEmail != "vm-only@my-gcp-proj.iam.gserviceaccount.com" {
		t.Fatalf("create provider JSON 异常：%+v", created)
	}

	dup := runApp(t, e.configPath, secretOne, "cloud", "provider", "create", "--name", "gcp-prod", "--project-id", "my-gcp-proj", "--json")
	if dup.code != exitError || decodeJSON[jsonErrorEnvelope](t, dup.stdout).ErrorCode != "already_exists" {
		t.Fatalf("重复提交异常：code=%d stdout=%s", dup.code, dup.stdout)
	}

	badCfg := filepath.Join(t.TempDir(), "bad.json")
	if err := saveConfig(badCfg, cliConfig{Server: e.srv.URL, Token: "wrong-token"}); err != nil {
		t.Fatal(err)
	}
	unauth := runApp(t, badCfg, "", "cloud", "provider", "list", "--json")
	if unauth.code != exitError || decodeJSON[jsonErrorEnvelope](t, unauth.stdout).ErrorCode != "unauthenticated" {
		t.Fatalf("无权限调用异常：code=%d stdout=%s", unauth.code, unauth.stdout)
	}

	tested := runApp(t, e.configPath, "", "cloud", "provider", "test", "gcp-prod", "--json")
	if tested.code != exitOK {
		t.Fatalf("test provider 应通过：code=%d stdout=%s stderr=%s", tested.code, tested.stdout, tested.stderr)
	}
	tr := decodeJSON[testResp](t, tested.stdout)
	if !tr.Report.OK || len(tr.Report.Verified) == 0 || len(tr.Report.Unverified) == 0 {
		t.Fatalf("test report 异常：%+v", tr.Report)
	}

	e.fakeCloud.Provider().SetFailTestConnection(&cloud.CloudError{Kind: cloud.ErrAuth, Message: "模拟权限被吊销"})
	failedTest := runApp(t, e.configPath, "", "cloud", "provider", "test", "gcp-prod", "--json")
	failObj := decodeJSON[jsonErrorEnvelope](t, failedTest.stdout)
	if failedTest.code != exitError || failObj.OK || failObj.ErrorCode != "connection_test_failed" || !strings.Contains(failObj.Message, "模拟权限被吊销") {
		t.Fatalf("连接失败 JSON 异常：code=%d obj=%+v", failedTest.code, failObj)
	}
	e.fakeCloud.Provider().SetFailTestConnection(nil)
	if got := runApp(t, e.configPath, "", "cloud", "provider", "test", "gcp-prod"); got.code != exitOK || !strings.Contains(got.stdout, "连通性检查通过") {
		t.Fatalf("人类可读 test 输出异常：code=%d stdout=%s stderr=%s", got.code, got.stdout, got.stderr)
	}

	upd := runApp(t, e.configPath, "", "cloud", "provider", "update", "gcp-prod", "--max-instances", "12", "--cluster-tag", "prod-ci-v2", "--json")
	if upd.code != exitOK {
		t.Fatalf("update provider 失败：code=%d stdout=%s stderr=%s", upd.code, upd.stdout, upd.stderr)
	}
	plainCreds, err := e.autoscale.DecryptProviderCredentials(t.Context(), provID)
	if err != nil || string(plainCreds) != secretOne {
		t.Fatalf("修改非敏感字段后应保留原凭据：%q err=%v", string(plainCreds), err)
	}

	keyFile := filepath.Join(t.TempDir(), "sa2.json")
	if err := os.WriteFile(keyFile, []byte(secretTwo), 0o600); err != nil {
		t.Fatal(err)
	}
	e.fakeCloud.SetCredentialsHint("sa2@proj.iam.gserviceaccount.com (key:2222bbbb)")
	rot := runApp(t, e.configPath, "", "cloud", "provider", "rotate-credentials", "gcp-prod", "--credentials-file", keyFile, "--json")
	if rot.code != exitOK || strings.Contains(rot.stdout, "ULTRA-SECRET-TWO") {
		t.Fatalf("rotate-credentials 异常：code=%d stdout=%s stderr=%s", rot.code, rot.stdout, rot.stderr)
	}
	plainCreds, err = e.autoscale.DecryptProviderCredentials(t.Context(), provID)
	if err != nil || string(plainCreds) != secretTwo {
		t.Fatalf("轮换后加密凭据未更新：%q err=%v", string(plainCreds), err)
	}

	assertNoSecretInAudit(t, e.db, "ULTRA-SECRET")
}

func TestCloudCLIDashboardBidirectional(t *testing.T) {
	e := newCloudTestEnv(t)

	type templateResp struct {
		Template cloudTemplateJSON `json:"template"`
	}
	type statusResp struct {
		GlobalEnabled bool `json:"global_enabled"`
	}

	e.fakeCloud.SetCredentialsHint("sa2@proj.iam.gserviceaccount.com (key:2222bbbb)")
	pRes := runApp(t, e.configPath, `{"type":"service_account","private_key":"TOP-SECRET-BI"}`,
		"cloud", "provider", "create", "--name", "gcp-prod", "--project-id", "my-gcp-proj", "--max-instances", "12", "--cluster-tag", "prod-ci-v2", "--json")
	if pRes.code != exitOK {
		t.Fatalf("create provider 失败：%s %s", pRes.stdout, pRes.stderr)
	}

	if got := runApp(t, e.configPath, "", "cloud", "provider", "disable", "gcp-prod", "--json"); got.code != exitOK {
		t.Fatalf("disable provider 失败：%s", got.stdout)
	}
	if got := runApp(t, e.configPath, "", "cloud", "provider", "enable", "gcp-prod", "--json"); got.code != exitOK {
		t.Fatalf("enable provider 失败：%s", got.stdout)
	}

	tplCreate := runApp(t, e.configPath, "",
		"cloud", "template", "create",
		"--provider", "gcp-prod",
		"--name", "linux-spot-4c",
		"--platforms", "linux/amd64",
		"--executors", "host,oci",
		"--cpu", "4",
		"--memory-gib", "8",
		"--machine-type", "e2-standard-4",
		"--image", "projects/my-gcp-proj/global/images/family/linux",
		"--zones", "us-central1-a,us-central1-b",
		"--scale-mode", "missing_only",
		"--max-instances", "3",
		"--json",
	)
	if tplCreate.code != exitOK {
		t.Fatalf("create template 失败：code=%d stdout=%s stderr=%s", tplCreate.code, tplCreate.stdout, tplCreate.stderr)
	}
	tplID := decodeJSON[templateResp](t, tplCreate.stdout).Template.ID

	if got := runApp(t, e.configPath, "", "cloud", "enable", "--json"); got.code != exitOK {
		t.Fatalf("cloud enable 失败：%s", got.stdout)
	}

	dash := e.dashboardAutoscaling()
	if !dash.Data.GlobalEnabled || len(dash.Data.Providers) != 1 || len(dash.Data.Templates) != 1 ||
		dash.Data.Providers[0].MaxInstances != 12 || dash.Data.Providers[0].ClusterTag != "prod-ci-v2" ||
		dash.Data.Templates[0].ScaleMode != "missing_only" {
		t.Fatalf("Dashboard 未读回 CLI 变更：%+v", dash.Data)
	}

	e.dashboardPost("/settings/autoscaling/global", url.Values{"enabled": {"false"}})
	e.dashboardPost("/settings/autoscaling/templates/"+strconv.FormatInt(tplID, 10)+"/mode", url.Values{"scale_mode": {"auto"}})

	st := runApp(t, e.configPath, "", "cloud", "status", "--json")
	if st.code != exitOK || decodeJSON[statusResp](t, st.stdout).GlobalEnabled {
		t.Fatalf("CLI 未读回 Dashboard 关闭全局开关：code=%d stdout=%s", st.code, st.stdout)
	}
	gotTpl := runApp(t, e.configPath, "", "cloud", "template", "get", "linux-spot-4c", "--json")
	if gotTpl.code != exitOK || decodeJSON[templateResp](t, gotTpl.stdout).Template.ScaleMode != "auto" {
		t.Fatalf("CLI 未读回 Dashboard 切换模板模式：code=%d stdout=%s", gotTpl.code, gotTpl.stdout)
	}
	assertNoSecretInAudit(t, e.db, "TOP-SECRET-BI")
}

func TestCloudCLIInstancesUsageAndDeleteGuard(t *testing.T) {
	e := newCloudTestEnv(t)

	type providerResp struct {
		Provider cloudProviderJSON `json:"provider"`
	}
	type templateResp struct {
		Template cloudTemplateJSON `json:"template"`
	}
	type instancesResp struct {
		Instances []cloudInstanceJSON `json:"instances"`
	}
	type instanceResp struct {
		Instance cloudInstanceJSON `json:"instance"`
	}
	type usageResp struct {
		CurrentMonth cloudMonthSummaryJSON `json:"current_month"`
		MonthlyUsage []cloudUsageRowJSON   `json:"monthly_usage"`
	}

	pRes := runApp(t, e.configPath, `{"type":"service_account","private_key":"TOP-SECRET-INST"}`,
		"cloud", "provider", "create", "--name", "gcp-prod", "--project-id", "my-gcp-proj", "--json")
	if pRes.code != exitOK {
		t.Fatalf("create provider 失败：%s", pRes.stdout)
	}
	provID := decodeJSON[providerResp](t, pRes.stdout).Provider.ID

	tplRes := runApp(t, e.configPath, "",
		"cloud", "template", "create", "--provider", "gcp-prod", "--name", "linux-spot-4c",
		"--platforms", "linux/amd64", "--executors", "host", "--cpu", "4", "--memory-gib", "8",
		"--machine-type", "e2-standard-4", "--image", "img", "--zones", "us-central1-a", "--json",
	)
	if tplRes.code != exitOK {
		t.Fatalf("create template 失败：%s", tplRes.stdout)
	}
	tplID := decodeJSON[templateResp](t, tplRes.stdout).Template.ID

	inst, _, _, err := e.autoscale.CreateInstanceIntent(t.Context(), autoscale.CreateInstanceIntentInput{
		ProviderID: provID, TemplateID: tplID, Name: "kiln-cli-vm-1", Pool: "default", RequestID: "cli-req-1", Spot: true, HourlyCostUSD: 0.05, TriggerReason: "missing",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.autoscale.MarkInstanceBooting(t.Context(), inst.ID, "us-central1-a", "ref-cli-1"); err != nil {
		t.Fatal(err)
	}

	delGuard := runApp(t, e.configPath, "", "cloud", "provider", "delete", "gcp-prod", "--json")
	if delGuard.code != exitError || decodeJSON[jsonErrorEnvelope](t, delGuard.stdout).ErrorCode != "failed_precondition" {
		t.Fatalf("存在活跃实例时应拒绝删除云账号：code=%d stdout=%s", delGuard.code, delGuard.stdout)
	}

	instList := runApp(t, e.configPath, "", "cloud", "instance", "list", "--json")
	if instList.code != exitOK || len(decodeJSON[instancesResp](t, instList.stdout).Instances) != 1 {
		t.Fatalf("instance list 异常：code=%d stdout=%s", instList.code, instList.stdout)
	}

	termRes := runApp(t, e.configPath, "", "cloud", "instance", "terminate", "kiln-cli-vm-1", "--json")
	if termRes.code != exitOK || decodeJSON[instanceResp](t, termRes.stdout).Instance.State != "draining" {
		t.Fatalf("instance terminate 异常：code=%d stdout=%s", termRes.code, termRes.stdout)
	}

	if _, err := e.autoscale.FinalizeTerminatedInstance(t.Context(), inst.ID, "manual", time.Now()); err != nil {
		t.Fatal(err)
	}
	curMonth := time.Now().UTC().Format("2006-01")
	if _, err := e.autoscale.RecordMonthlyUsage(t.Context(), autoscale.UsageReportInput{
		InstanceID: inst.ID, Month: curMonth, ProviderKind: "gcp", ProviderName: "gcp-prod", TemplateName: "linux-spot-4c",
		JobsExecuted: 3, RuntimeSeconds: 1200, EstimatedCostUSD: 0.02,
	}); err != nil {
		t.Fatal(err)
	}

	usageRes := runApp(t, e.configPath, "", "cloud", "usage", "--month", curMonth, "--json")
	ur := decodeJSON[usageResp](t, usageRes.stdout)
	if usageRes.code != exitOK || len(ur.MonthlyUsage) != 1 || ur.CurrentMonth.RuntimeSeconds != 1200 {
		t.Fatalf("cloud usage JSON 异常：code=%d ur=%+v", usageRes.code, ur)
	}

	if got := runApp(t, e.configPath, "", "cloud", "provider", "list"); got.code != exitOK || !strings.Contains(got.stdout, "gcp-prod") || strings.Contains(got.stdout, "TOP-SECRET-INST") {
		t.Fatalf("provider list 人类输出异常：code=%d stdout=%s", got.code, got.stdout)
	}
	if got := runApp(t, e.configPath, "", "cloud", "template", "list", "--provider", "gcp-prod"); got.code != exitOK || !strings.Contains(got.stdout, "linux-spot-4c") {
		t.Fatalf("template list 人类输出异常：code=%d stdout=%s", got.code, got.stdout)
	}
	if got := runApp(t, e.configPath, "", "cloud", "instance", "list", "--all"); got.code != exitOK || !strings.Contains(got.stdout, "kiln-cli-vm-1") {
		t.Fatalf("instance list --all 人类输出异常：code=%d stdout=%s", got.code, got.stdout)
	}
	if got := runApp(t, e.configPath, "", "cloud", "template", "delete", "linux-spot-4c", "--json"); got.code != exitOK {
		t.Fatalf("template delete 失败：code=%d stdout=%s", got.code, got.stdout)
	}
	if got := runApp(t, e.configPath, "", "cloud", "provider", "delete", "gcp-prod", "--json"); got.code != exitOK {
		t.Fatalf("provider delete 失败：code=%d stdout=%s", got.code, got.stdout)
	}
	assertNoSecretInAudit(t, e.db, "TOP-SECRET-INST")
}

func (e *cloudTestEnv) seedCacheDisk(provID, tplID int64, instName, diskName, diskType string, sizeGB int, state autoscale.CacheDiskState) (*autoscale.CloudInstance, *autoscale.CloudCacheDisk) {
	e.t.Helper()
	ctx := e.t.Context()
	inst, _, _, err := e.autoscale.CreateInstanceIntent(ctx, autoscale.CreateInstanceIntentInput{
		ProviderID: provID, TemplateID: tplID, Name: instName, Pool: "default", RequestID: "req-" + instName, Spot: true,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	disk, err := e.autoscale.CreateCacheDiskForInstance(ctx, autoscale.CreateCacheDiskInput{
		ProviderID: provID, TemplateID: tplID, InstanceID: inst.ID, Name: diskName, SizeGB: sizeGB, DiskType: diskType,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	if state == autoscale.CacheDiskCreating {
		return inst, disk
	}
	if err := e.autoscale.ConfirmCacheDiskAttached(ctx, disk.ID, "us-central1-a", "ref-"+diskName); err != nil {
		e.t.Fatal(err)
	}
	if state == autoscale.CacheDiskAttached {
		if err := e.autoscale.MarkInstanceBooting(ctx, inst.ID, "us-central1-a", "vm-"+instName); err != nil {
			e.t.Fatal(err)
		}
		return inst, disk
	}
	if _, err := e.autoscale.FinalizeTerminatedInstance(ctx, inst.ID, "idle", time.Now()); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.autoscale.RecordMonthlyUsage(ctx, autoscale.UsageReportInput{
		InstanceID: inst.ID, Month: time.Now().UTC().Format("2006-01"),
		ProviderKind: "gcp", ProviderName: "gcp-disk", TemplateName: "seed-tpl", RuntimeSeconds: 30,
	}); err != nil {
		e.t.Fatal(err)
	}
	if state == autoscale.CacheDiskDeleted {
		if err := e.autoscale.MarkCacheDiskDeleted(ctx, disk.ID, "手动清理", time.Now()); err != nil {
			e.t.Fatal(err)
		}
	}
	return inst, disk
}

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

func TestCloudCLIDiskListDeleteAndGuards(t *testing.T) {
	e := newCloudTestEnv(t)

	type providerResp struct {
		Provider cloudProviderJSON `json:"provider"`
	}
	type templateResp struct {
		Template cloudTemplateJSON `json:"template"`
	}
	type instancesResp struct {
		Instances []cloudInstanceJSON `json:"instances"`
	}

	pRes := runApp(t, e.configPath, `{"type":"service_account","private_key":"TOP-SECRET-DISK"}`,
		"cloud", "provider", "create", "--name", "gcp-disk", "--project-id", "proj-disk", "--json")
	if pRes.code != exitOK {
		t.Fatalf("create provider 失败：%s", pRes.stdout)
	}
	provID := decodeJSON[providerResp](t, pRes.stdout).Provider.ID

	mkTpl := func(name string) int64 {
		t.Helper()
		res := runApp(t, e.configPath, "",
			"cloud", "template", "create", "--provider", "gcp-disk", "--name", name,
			"--platforms", "linux/amd64", "--executors", "host", "--cpu", "4", "--memory-gib", "8",
			"--machine-type", "e2-standard-4", "--image", "img", "--zones", "us-central1-a", "--cache-disk", "--json",
		)
		if res.code != exitOK {
			t.Fatalf("创建模板 %s 失败：%s", name, res.stdout)
		}
		return decodeJSON[templateResp](t, res.stdout).Template.ID
	}
	tpl1ID := mkTpl("arm-cache")
	tpl2ID := mkTpl("x86-cache")

	_, diskAtt := e.seedCacheDisk(provID, tpl1ID, "kiln-vm-att", "kiln-cache-arm-att", "hyperdisk-balanced", 120, autoscale.CacheDiskAttached)
	e.seedCacheDisk(provID, tpl2ID, "kiln-vm-idle", "kiln-cache-x86-idle", "pd-balanced", 60, autoscale.CacheDiskIdle)
	e.seedCacheDisk(provID, tpl2ID, "kiln-vm-del", "kiln-cache-x86-del", "pd-balanced", 60, autoscale.CacheDiskDeleted)

	instListJSON := runApp(t, e.configPath, "", "cloud", "instance", "list", "--json")
	if instListJSON.code != exitOK {
		t.Fatalf("instance list --json 失败：%s", instListJSON.stdout)
	}
	insts := decodeJSON[instancesResp](t, instListJSON.stdout).Instances
	if len(insts) != 1 || insts[0].CacheDiskID != diskAtt.ID || insts[0].CacheDiskName != "kiln-cache-arm-att" {
		t.Fatalf("instance list 缺少缓存盘信息：%+v", insts)
	}
	if got := runApp(t, e.configPath, "", "cloud", "instance", "list"); got.code != exitOK || !strings.Contains(got.stdout, "kiln-cache-arm-att") {
		t.Fatalf("instance list 人类输出未含缓存盘：%s", got.stdout)
	}

	t.Run("disk list 过滤与输出", func(t *testing.T) {
		assertCloudCLIDiskList(t, e.configPath)
	})
	t.Run("disk delete 与守卫拦截", func(t *testing.T) {
		assertCloudCLIDiskDeleteAndGuards(t, e.configPath)
	})
	assertNoSecretInAudit(t, e.db, "TOP-SECRET-DISK")
}

func assertCloudCLIDiskList(t *testing.T, configPath string) {
	t.Helper()
	type disksResp struct {
		OK    bool                 `json:"ok"`
		Disks []cloudCacheDiskJSON `json:"disks"`
	}
	listDefault := runApp(t, configPath, "", "cloud", "disk", "list", "--json")
	dList := decodeJSON[disksResp](t, listDefault.stdout)
	if listDefault.code != exitOK || !dList.OK || len(dList.Disks) != 2 {
		t.Fatalf("disk list 期望 2 块非终态盘：code=%d data=%+v", listDefault.code, dList)
	}
	listAll := runApp(t, configPath, "", "cloud", "disk", "list", "--all", "--json")
	if listAll.code != exitOK || len(decodeJSON[disksResp](t, listAll.stdout).Disks) != 3 {
		t.Fatalf("disk list --all 期望 3 块盘：code=%d stdout=%s", listAll.code, listAll.stdout)
	}
	listFiltered := runApp(t, configPath, "", "cloud", "disk", "list", "--template", "arm-cache", "--json")
	filtered := decodeJSON[disksResp](t, listFiltered.stdout)
	if listFiltered.code != exitOK || len(filtered.Disks) != 1 || filtered.Disks[0].AttachedInstanceName != "kiln-vm-att" {
		t.Fatalf("disk list --template 异常：code=%d data=%+v", listFiltered.code, filtered)
	}
	listText := runApp(t, configPath, "", "cloud", "disk", "list")
	for _, want := range []string{"kiln-cache-arm-att", "kiln-vm-att", "kiln-cache-x86-idle"} {
		if listText.code != exitOK || !strings.Contains(listText.stdout, want) {
			t.Fatalf("disk list 人类输出缺少 %q：code=%d stdout=%s", want, listText.code, listText.stdout)
		}
	}
}

func assertCloudCLIDiskDeleteAndGuards(t *testing.T, configPath string) {
	t.Helper()
	type diskResp struct {
		OK   bool               `json:"ok"`
		Disk cloudCacheDiskJSON `json:"disk"`
	}
	delAtt := runApp(t, configPath, "", "cloud", "disk", "delete", "kiln-cache-arm-att", "--json")
	attErr := decodeJSON[jsonErrorEnvelope](t, delAtt.stdout)
	if delAtt.code != exitError || attErr.ErrorCode != "failed_precondition" || !strings.Contains(attErr.Message, "kiln cloud instance terminate kiln-vm-att") {
		t.Fatalf("attached 盘删除应被拒绝并提示终止实例：code=%d err=%+v", delAtt.code, attErr)
	}

	delTplGuard := runApp(t, configPath, "", "cloud", "template", "delete", "x86-cache", "--json")
	tplGuardErr := decodeJSON[jsonErrorEnvelope](t, delTplGuard.stdout)
	if delTplGuard.code != exitError || tplGuardErr.ErrorCode != "failed_precondition" || !strings.Contains(tplGuardErr.Message, "kiln cloud disk list") {
		t.Fatalf("存在缓存盘时删模板应被拒绝：code=%d err=%+v", delTplGuard.code, tplGuardErr)
	}

	delIdle := runApp(t, configPath, "", "cloud", "disk", "delete", "kiln-cache-x86-idle", "--json")
	dd := decodeJSON[diskResp](t, delIdle.stdout)
	if delIdle.code != exitOK || !dd.OK || dd.Disk.Name != "kiln-cache-x86-idle" || dd.Disk.State != "deleting" {
		t.Fatalf("disk delete --json 异常：code=%d data=%+v", delIdle.code, dd)
	}
	delIdleText := runApp(t, configPath, "", "cloud", "disk", "delete", "kiln-cache-x86-idle")
	if delIdleText.code != exitOK || !strings.Contains(delIdleText.stdout, "已标记缓存数据盘 kiln-cache-x86-idle 待销毁") {
		t.Fatalf("disk delete 幂等文本输出异常：code=%d stdout=%s stderr=%s", delIdleText.code, delIdleText.stdout, delIdleText.stderr)
	}
}

func assertNoSecretInAudit(t *testing.T, db *store.DB, secret string) {
	t.Helper()
	rows, err := db.Query(t.Context(), `SELECT detail::text FROM audit_log`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(d, secret) {
			t.Fatalf("审计日志泄露凭据：%s", d)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestConsumeLeadingJSON(t *testing.T) {
	t.Parallel()

	a := &app{}
	rest, err := a.consumeLeadingJSON([]string{"--json", "cloud", "status"})
	if err != nil || !a.jsonOutput || !slices.Equal(rest, []string{"cloud", "status"}) {
		t.Fatalf("前置 --json 解析异常：json=%v rest=%v err=%v", a.jsonOutput, rest, err)
	}
	a = &app{}
	rest, err = a.consumeLeadingJSON([]string{"cloud", "status", "--json"})
	if err != nil || a.jsonOutput || !slices.Equal(rest, []string{"cloud", "status", "--json"}) {
		t.Fatalf("非前导 --json 不应在顶层被提前剥离：json=%v rest=%v err=%v", a.jsonOutput, rest, err)
	}
	a = &app{}
	rest, err = a.consumeLeadingJSON([]string{"runs", "--workflow", "--json"})
	if err != nil || a.jsonOutput || !slices.Equal(rest, []string{"runs", "--workflow", "--json"}) {
		t.Fatalf("值型 flag 参数 --json 不应被提前剥离：json=%v rest=%v err=%v", a.jsonOutput, rest, err)
	}

	cfg := filepath.Join(t.TempDir(), "cli.json")
	for _, args := range [][]string{
		{"cloud", "status", "--json"},
		{"cloud", "--json", "status"},
		{"job", "--json"},
	} {
		got := runApp(t, cfg, "", args...)
		if got.stderr != "" || !strings.HasPrefix(strings.TrimSpace(got.stdout), "{") {
			t.Fatalf("args=%v 期望输出结构化 JSON 错误：code=%d stdout=%q stderr=%q", args, got.code, got.stdout, got.stderr)
		}
	}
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
