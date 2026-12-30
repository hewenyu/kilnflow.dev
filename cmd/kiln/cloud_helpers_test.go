package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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
