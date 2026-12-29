package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
	"github.com/hewenyu/kilnflow.dev/internal/cloud/gcp"
	"github.com/hewenyu/kilnflow.dev/internal/pgtest"
	"github.com/hewenyu/kilnflow.dev/internal/server/admin"
	"github.com/hewenyu/kilnflow.dev/internal/server/auth"
	"github.com/hewenyu/kilnflow.dev/internal/server/ci/autoscale"
	"github.com/hewenyu/kilnflow.dev/internal/server/notify"
	"github.com/hewenyu/kilnflow.dev/internal/server/oidc"
	"github.com/hewenyu/kilnflow.dev/internal/server/store"
	"github.com/hewenyu/kilnflow.dev/internal/server/web"
)

type cloudOIDCTestRig struct {
	srv         *httptest.Server
	cfgPath     string
	token       string
	failProject *atomic.Bool
}

func setupCloudOIDCTestRig(t *testing.T, publicURL, controlSA string) *cloudOIDCTestRig {
	t.Helper()
	db := store.New(pgtest.Pool(t))
	masterKey := []byte("0123456789abcdef0123456789abcdef")
	const token = "cli-wif-admin-token-0123456789"

	var failProject atomic.Bool
	fakeGCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/sts":
			fmt.Fprint(w, `{"access_token":"fed-cli-tok","expires_in":3600}`)
		case strings.Contains(r.URL.Path, controlSA+":generateAccessToken"):
			fmt.Fprintf(w, `{"accessToken":"gcp-cli-tok","expireTime":%q}`, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
		case r.URL.Path == "/compute/v1/projects/cli-proj":
			if failProject.Load() {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"error":{"code":403,"message":"project denied"}}`)
				return
			}
			fmt.Fprint(w, `{"name":"cli-proj"}`)
		case r.URL.Path == "/compute/v1/projects/cli-proj/aggregated/instances":
			fmt.Fprint(w, `{"items":{}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fakeGCP.Close)

	iss := oidc.New(db, oidc.Config{PublicURL: publicURL, MasterKey: masterKey})
	asStore := autoscale.NewStore(db, masterKey)
	drv := gcp.NewDriver(
		gcp.WithHTTPClient(fakeGCP.Client()),
		gcp.WithAPIURL(fakeGCP.URL),
		gcp.WithResourceManagerURL(fakeGCP.URL),
		gcp.WithSTSURL(fakeGCP.URL+"/sts"),
		gcp.WithIAMCredentialsURL(fakeGCP.URL),
		gcp.WithOIDCSigner(iss),
	)
	log := slog.New(slog.DiscardHandler)
	svc := admin.New(admin.Config{MasterKey: masterKey, PublicURL: publicURL}, admin.Deps{
		DB:        db,
		Autoscale: asStore,
		Cloud:     cloud.NewRegistry(drv),
		OIDC:      iss,
		Hub:       notify.NewHub(),
		Log:       log,
	})
	keys := auth.NewKeys([]byte("tok"), []byte("cas"), token)
	dash, err := web.New(web.Config{
		PublicURL:           publicURL,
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
	iss.Register(mux)
	dash.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfgPath := isolate(t)
	if err := saveConfig(cfgPath, cliConfig{Server: srv.URL, Token: token}); err != nil {
		t.Fatal(err)
	}
	return &cloudOIDCTestRig{srv: srv, cfgPath: cfgPath, token: token, failProject: &failProject}
}

func assertCloudOIDCCLIWorkflow(t *testing.T, cfgPath string) {
	t.Helper()
	rInfo := runApp(t, cfgPath, "", "--json", "cloud", "oidc", "info")
	if rInfo.code != exitOK {
		t.Fatalf("oidc info 失败：code=%d stderr=%s", rInfo.code, rInfo.stderr)
	}
	var infoOut struct {
		OK   bool              `json:"ok"`
		OIDC cloudOIDCInfoJSON `json:"oidc"`
	}
	if err := json.Unmarshal([]byte(rInfo.stdout), &infoOut); err != nil || !infoOut.OK || infoOut.OIDC.Initialized {
		t.Fatalf("初始 oidc info 异常：%s", rInfo.stdout)
	}

	rJWKS := runApp(t, cfgPath, "", "cloud", "oidc", "jwks")
	if rJWKS.code != exitOK {
		t.Fatalf("oidc jwks 失败：code=%d stderr=%s", rJWKS.code, rJWKS.stderr)
	}
	var jwksDoc oidc.JWKS
	if err := json.Unmarshal([]byte(rJWKS.stdout), &jwksDoc); err != nil || len(jwksDoc.Keys) != 1 {
		t.Fatalf("oidc jwks 输出应为标准单公钥 JWKS：%s", rJWKS.stdout)
	}

	rRot := runApp(t, cfgPath, "", "--json", "cloud", "oidc", "rotate")
	if rRot.code != exitOK {
		t.Fatalf("oidc rotate 失败：code=%d stderr=%s", rRot.code, rRot.stderr)
	}
	var rotOut struct {
		OK   bool              `json:"ok"`
		OIDC cloudOIDCInfoJSON `json:"oidc"`
	}
	if err := json.Unmarshal([]byte(rRot.stdout), &rotOut); err != nil || len(rotOut.OIDC.Keys) != 2 {
		t.Fatalf("oidc rotate 应返回双公钥：%s", rRot.stdout)
	}
}

func TestCloudOIDCAndWIFProviderCLIAndDashboardRoundTrip(t *testing.T) {
	const (
		publicURL = "https://kiln.example.com"
		aud       = "//iam.googleapis.com/projects/778899/locations/global/workloadIdentityPools/kiln/providers/kiln"
		controlSA = "kiln-ctl@cli-proj.iam.gserviceaccount.com"
	)

	rig := setupCloudOIDCTestRig(t, publicURL, controlSA)
	assertCloudOIDCCLIWorkflow(t, rig.cfgPath)

	rig.failProject.Store(true)
	rFail := runApp(t, rig.cfgPath, "", "--json", "cloud", "provider", "create",
		"--name", "gcp-wif", "--project-id", "cli-proj", "--auth-mode", "wif_oidc",
		"--wif-audience", aud, "--impersonate-sa", controlSA, "--validate")
	if rFail.code != exitError {
		t.Fatalf("探测失败应返回非零退出码，实际 code=%d stdout=%s stderr=%s", rFail.code, rFail.stdout, rFail.stderr)
	}
	var failErr struct {
		OK        bool   `json:"ok"`
		ErrorCode string `json:"error_code"`
		Details   struct {
			Report cloudConnectionReportJSON `json:"report"`
		} `json:"details"`
	}
	if err := json.Unmarshal([]byte(rFail.stdout), &failErr); err != nil || failErr.OK ||
		failErr.ErrorCode != "connection_test_failed" || failErr.Details.Report.AuthMode != "wif_oidc" {
		t.Fatalf("先探后写失败 JSON 异常：%s", rFail.stdout)
	}

	rig.failProject.Store(false)
	rCreate := runApp(t, rig.cfgPath, "", "--json", "cloud", "provider", "create",
		"--name", "gcp-wif", "--project-id", "cli-proj", "--auth-mode", "wif_oidc",
		"--wif-audience", aud, "--impersonate-sa", controlSA, "--validate")
	if rCreate.code != exitOK {
		t.Fatalf("WIF 创建失败：code=%d stdout=%s stderr=%s", rCreate.code, rCreate.stdout, rCreate.stderr)
	}
	var createOut struct {
		OK       bool                      `json:"ok"`
		Provider cloudProviderJSON         `json:"provider"`
		Report   cloudConnectionReportJSON `json:"report"`
	}
	if err := json.Unmarshal([]byte(rCreate.stdout), &createOut); err != nil || !createOut.OK ||
		createOut.Provider.AuthMode != "wif_oidc" || !createOut.Report.OK || createOut.Provider.LastCheckedAt == 0 {
		t.Fatalf("WIF 创建响应异常：%s", rCreate.stdout)
	}

	env := &cloudTestEnv{t: t, srv: rig.srv, adminToken: rig.token}
	env.loginDashboard()
	form := url.Values{
		"id":            {strconv.FormatInt(createOut.Provider.ID, 10)},
		"name":          {"gcp-wif"},
		"kind":          {"gcp"},
		"enabled":       {"true"},
		"max_instances": {"11"},
		"project_id":    {"cli-proj"},
		"cluster_tag":   {"dash-updated"},
		"csrf":          {env.dashCSRF},
	}
	postReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, rig.srv.URL+"/settings/autoscaling/providers", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postReq.AddCookie(env.dashCookie)
	httpCl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := httpCl.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("Dashboard 编辑 WIF 云账号状态码 = %d，期望 303", resp.StatusCode)
	}

	rGet := runApp(t, rig.cfgPath, "", "--json", "cloud", "provider", "get", "gcp-wif")
	if rGet.code != exitOK {
		t.Fatalf("cloud provider get 失败：%s", rGet.stderr)
	}
	var getOut struct {
		OK       bool              `json:"ok"`
		Provider cloudProviderJSON `json:"provider"`
	}
	if err := json.Unmarshal([]byte(rGet.stdout), &getOut); err != nil ||
		getOut.Provider.MaxInstances != 11 || getOut.Provider.ClusterTag != "dash-updated" ||
		getOut.Provider.AuthMode != "wif_oidc" || getOut.Provider.WIFAudience != aud ||
		getOut.Provider.ImpersonateServiceAccount != controlSA {
		t.Fatalf("Dashboard 编辑后 WIF 控制面字段被破坏：%s", rGet.stdout)
	}

	assertCloudAuthModeCLIValidationAndWIFNextSteps(t, rig)
}

func assertCloudAuthModeCLIValidationAndWIFNextSteps(t *testing.T, rig *cloudOIDCTestRig) {
	t.Helper()
	// 非法 --auth-mode 在读 stdin 前前置拦截，返回 usage_error 与候选项。
	for _, args := range [][]string{
		{"--json", "cloud", "provider", "create", "--name", "bad-mode", "--project-id", "cli-proj", "--auth-mode", "wif"},
		{"--json", "cloud", "provider", "update", "gcp-wif", "--auth-mode", "invalid"},
	} {
		res := runApp(t, rig.cfgPath, "", args...)
		if res.code != exitUsage {
			t.Fatalf("命令 %v 期望退出码 %d，实际 %d stdout=%s stderr=%s", args, exitUsage, res.code, res.stdout, res.stderr)
		}
		var errOut struct {
			ErrorCode  string   `json:"error_code"`
			Candidates []string `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(res.stdout), &errOut); err != nil ||
			errOut.ErrorCode != "usage_error" || len(errOut.Candidates) != 2 {
			t.Fatalf("非法 --auth-mode 结构化错误异常：%s", res.stdout)
		}
	}

	// WIF 账号 test 失败时 next_steps 应提示 OIDC/WIF 排查而非 rotate-credentials。
	rig.failProject.Store(true)
	t.Cleanup(func() { rig.failProject.Store(false) })
	rTest := runApp(t, rig.cfgPath, "", "--json", "cloud", "provider", "test", "gcp-wif")
	if rTest.code != exitError {
		t.Fatalf("WIF test 失败应返回非零退出码，实际 %d", rTest.code)
	}
	var testErr struct {
		ErrorCode string   `json:"error_code"`
		NextSteps []string `json:"next_steps"`
	}
	if err := json.Unmarshal([]byte(rTest.stdout), &testErr); err != nil || testErr.ErrorCode != "connection_test_failed" {
		t.Fatalf("WIF test 失败 JSON 异常：%s", rTest.stdout)
	}
	joined := strings.Join(testErr.NextSteps, "\n")
	if !strings.Contains(joined, "kiln cloud oidc info") || strings.Contains(joined, "rotate-credentials") {
		t.Fatalf("WIF test 失败 next_steps 不应建议私钥轮换：%v", testErr.NextSteps)
	}
}
