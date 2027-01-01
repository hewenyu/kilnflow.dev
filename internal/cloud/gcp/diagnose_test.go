package gcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

func assertVerifiedAll(t *testing.T, verified []string, want ...string) {
	t.Helper()
	for _, capName := range want {
		if !slices.Contains(verified, capName) {
			t.Errorf("Verified 缺少 %q：%v", capName, verified)
		}
	}
}

func TestDiagnoseConnectionFullAndUnverifiedIAM(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	iamStatus := http.StatusForbidden
	iamGranted := iamProbePermissions

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case "/compute/v1/projects/my-proj":
			fmt.Fprint(w, `{"name":"my-proj"}`)
		case "/compute/v1/projects/my-proj/aggregated/instances":
			fmt.Fprint(w, `{"items":{"zones/us-central1-a":{"instances":[{"name":"kiln-1","zone":"zones/us-central1-a","status":"RUNNING"}]}}}`)
		case "/compute/v1/projects/my-proj/global/networks/ci-vpc":
			fmt.Fprint(w, `{"name":"ci-vpc","selfLink":"https://compute.googleapis.com/compute/v1/projects/my-proj/global/networks/ci-vpc"}`)
		case "/compute/v1/projects/my-proj/regions/us-central1/subnetworks/ci-sub":
			fmt.Fprint(w, `{"name":"ci-sub","region":"https://compute.googleapis.com/compute/v1/projects/my-proj/regions/us-central1","network":"https://compute.googleapis.com/compute/v1/projects/my-proj/global/networks/ci-vpc"}`)
		case "/v1/projects/my-proj:testIamPermissions":
			w.WriteHeader(iamStatus)
			if iamStatus == http.StatusOK {
				_ = json.NewEncoder(w).Encode(testIAMPermissionsResponse{Permissions: iamGranted})
			} else {
				fmt.Fprint(w, `{"error":{"code":403,"message":"denied"}}`)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"error":{"message":"not found %s"}}`, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithResourceManagerURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	cfg := []byte(`{"project_id":"my-proj","network":"global/networks/ci-vpc","subnetwork":"regions/us-central1/subnetworks/ci-sub","cluster_tag":"kiln"}`)
	creds := testServiceAccountJSON(t, pemStr, "k12345678", srv.URL+"/token")
	p, err := drv.Open(cfg, creds)
	if err != nil {
		t.Fatal(err)
	}

	rep, err := cloud.DiagnoseConnection(t.Context(), p)
	if err != nil || !rep.OK {
		t.Fatalf("testIamPermissions 403 应标为 unverified 而非失败：rep=%+v err=%v", rep, err)
	}
	if rep.AuthMode != AuthModeServiceAccountKey || rep.Identity != "kiln-scaler@kiln-ci-proj.iam.gserviceaccount.com" {
		t.Fatalf("认证身份信息异常：%+v", rep)
	}
	assertVerifiedAll(t, rep.Verified, "auth", "compute.projects.get", "compute.instances.list", "compute.networks.get", "compute.subnetworks.get")
	if !slices.Contains(rep.Unverified, "compute.instances.create") || !slices.Contains(rep.Unverified, capabilityLiveCreate) {
		t.Errorf("Unverified 应包含未校验写权限与实时创建能力：%v", rep.Unverified)
	}
	foundIAMUnverified := false
	for _, c := range rep.Checks {
		if c.Name == "iam.permissions" && c.Status == cloud.CheckStatusUnverified {
			foundIAMUnverified = true
		}
	}
	if !foundIAMUnverified {
		t.Fatalf("缺少 unverified 的 iam.permissions 检查：%+v", rep.Checks)
	}

	iamStatus = http.StatusOK
	rep, err = cloud.DiagnoseConnection(t.Context(), p)
	if err != nil || !rep.OK {
		t.Fatalf("testIamPermissions 全通过时应返回 OK：rep=%+v err=%v", rep, err)
	}
	assertVerifiedAll(t, rep.Verified,
		"compute.instances.create",
		"compute.instances.setMetadata",
		"compute.instances.setLabels",
		"compute.subnetworks.useExternalIp",
	)
	if slices.Contains(rep.Verified, iamPermServiceAccountActAs) {
		t.Errorf("未配置 VM SA 时不应探测 actAs：%v", rep.Verified)
	}
	if slices.Contains(rep.Unverified, "compute.instances.create") {
		t.Errorf("已验证的权限不应仍在 Unverified：%v", rep.Unverified)
	}

	iamGranted = []string{"compute.instances.get"}
	rep, err = cloud.DiagnoseConnection(t.Context(), p)
	if err == nil || rep.OK {
		t.Fatalf("缺少必需权限时应判定失败：rep=%+v err=%v", rep, err)
	}
	for _, wantMissing := range []string{"compute.instances.create", "compute.subnetworks.useExternalIp"} {
		if !strings.Contains(rep.ErrorMessage, wantMissing) {
			t.Fatalf("缺失权限提示应包含 %q：rep=%+v", wantMissing, rep)
		}
	}
}

func TestDiagnoseConnectionServiceAccountActAs(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	iamGranted := iamProbePermissions
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case "/compute/v1/projects/my-proj":
			fmt.Fprint(w, `{"name":"my-proj"}`)
		case "/compute/v1/projects/my-proj/aggregated/instances":
			fmt.Fprint(w, `{"items":{}}`)
		case "/v1/projects/my-proj:testIamPermissions":
			_ = json.NewEncoder(w).Encode(testIAMPermissionsResponse{Permissions: iamGranted})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithResourceManagerURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	creds := testServiceAccountJSON(t, pemStr, "k12345678", srv.URL+"/token")
	pWithVMSA, err := drv.Open(
		[]byte(`{"project_id":"my-proj","service_account_email":"vm-sa@my-proj.iam.gserviceaccount.com"}`),
		creds,
	)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := cloud.DiagnoseConnection(t.Context(), pWithVMSA)
	if err == nil || rep.OK || !strings.Contains(rep.ErrorMessage, iamPermServiceAccountActAs) {
		t.Fatalf("配置 VM SA 但缺少 actAs 权限时应失败：rep=%+v err=%v", rep, err)
	}
	iamGranted = append(slices.Clone(iamProbePermissions), iamPermServiceAccountActAs)
	rep, err = cloud.DiagnoseConnection(t.Context(), pWithVMSA)
	if err != nil || !rep.OK || !slices.Contains(rep.Verified, iamPermServiceAccountActAs) {
		t.Fatalf("补齐 actAs 权限后应通过诊断：rep=%+v err=%v", rep, err)
	}
}

func TestDiagnoseConnectionFailedProbeNotInVerified(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case "/compute/v1/projects/my-proj":
			fmt.Fprint(w, `{"name":"my-proj"}`)
		case "/compute/v1/projects/my-proj/aggregated/instances":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":403,"message":"list denied"}}`)
		case "/v1/projects/my-proj:testIamPermissions":
			_ = json.NewEncoder(w).Encode(testIAMPermissionsResponse{Permissions: iamProbePermissions})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithResourceManagerURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	p, err := drv.Open([]byte(`{"project_id":"my-proj"}`), testServiceAccountJSON(t, pemStr, "k1", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := cloud.DiagnoseConnection(t.Context(), p)
	if err == nil || rep.OK {
		t.Fatalf("ListInstances 失败应返回整体失败：rep=%+v err=%v", rep, err)
	}
	if slices.Contains(rep.Verified, "compute.instances.list") {
		t.Fatalf("实测失败的 compute.instances.list 不应出现在 Verified 中：%v", rep.Verified)
	}
}

func TestDiagnoseConnectionNetworkAndSubnetworkFailures(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
		case "/compute/v1/projects/my-proj":
			fmt.Fprint(w, `{"name":"my-proj"}`)
		case "/compute/v1/projects/my-proj/aggregated/instances":
			fmt.Fprint(w, `{"items":{}}`)
		case "/compute/v1/projects/my-proj/global/networks/ci-vpc":
			fmt.Fprint(w, `{"name":"ci-vpc"}`)
		case "/compute/v1/projects/my-proj/regions/us-central1/subnetworks/wrong-net":
			fmt.Fprint(w, `{"name":"wrong-net","region":"regions/us-central1","network":"projects/my-proj/global/networks/other-vpc"}`)
		case "/compute/v1/projects/my-proj/regions/us-central1/subnetworks/wrong-region":
			fmt.Fprint(w, `{"name":"wrong-region","region":"regions/asia-east1","network":"projects/my-proj/global/networks/ci-vpc"}`)
		case "/v1/projects/my-proj:testIamPermissions":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"message":"not found"}}`)
		}
	}))
	t.Cleanup(srv.Close)

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	creds := testServiceAccountJSON(t, pemStr, "k1", srv.URL+"/token")

	cases := []struct {
		name      string
		cfg       string
		wantOK    bool
		wantCheck string
		wantSt    cloud.ConnectionCheckStatus
		wantSub   string
	}{
		{
			name:      "自定义网络不存在",
			cfg:       `{"project_id":"my-proj","network":"global/networks/missing-vpc"}`,
			wantOK:    false,
			wantCheck: "compute.networks.get",
			wantSt:    cloud.CheckStatusFailed,
			wantSub:   "missing-vpc",
		},
		{
			name:      "子网归属网络不匹配",
			cfg:       `{"project_id":"my-proj","network":"global/networks/ci-vpc","subnetwork":"regions/us-central1/subnetworks/wrong-net"}`,
			wantOK:    false,
			wantCheck: "compute.subnetworks.get",
			wantSt:    cloud.CheckStatusFailed,
			wantSub:   "other-vpc",
		},
		{
			name:      "子网归属区域不匹配",
			cfg:       `{"project_id":"my-proj","network":"global/networks/ci-vpc","subnetwork":"regions/us-central1/subnetworks/wrong-region"}`,
			wantOK:    false,
			wantCheck: "compute.subnetworks.get",
			wantSt:    cloud.CheckStatusFailed,
			wantSub:   "asia-east1",
		},
		{
			name:      "裸子网名标为 unverified",
			cfg:       `{"project_id":"my-proj","network":"global/networks/ci-vpc","subnetwork":"bare-sub"}`,
			wantOK:    true,
			wantCheck: "compute.subnetworks.get",
			wantSt:    cloud.CheckStatusUnverified,
			wantSub:   "未包含区域前缀",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, err := drv.Open([]byte(tc.cfg), creds)
			if err != nil {
				t.Fatal(err)
			}
			rep, err := cloud.DiagnoseConnection(t.Context(), p)
			if rep.OK != tc.wantOK || (tc.wantOK && err != nil) || (!tc.wantOK && err == nil) {
				t.Fatalf("DiagnoseConnection = (ok=%v, err=%v)，期望 ok=%v；rep=%+v", rep.OK, err, tc.wantOK, rep)
			}
			matched := false
			for _, c := range rep.Checks {
				if c.Name == tc.wantCheck && c.Status == tc.wantSt && strings.Contains(c.Message, tc.wantSub) {
					matched = true
				}
			}
			if !matched {
				t.Fatalf("未找到期望检查项 %s/%s（含 %q）：%+v", tc.wantCheck, tc.wantSt, tc.wantSub, rep.Checks)
			}
		})
	}
}

func TestDiagnoseConnectionCacheDiskProbeAndConditionalIAMSafety(t *testing.T) {
	t.Parallel()

	// 条件绑定磁盘权限严禁进入项目级 testIamPermissions 硬失败列表。
	for _, forbidden := range []string{
		"compute.disks.get",
		"compute.disks.use",
		"compute.disks.setLabels",
		"compute.disks.delete",
		"compute.disks.list",
	} {
		if slices.Contains(iamProbePermissions, forbidden) {
			t.Fatalf("iamProbePermissions 严禁包含条件绑定或可选磁盘权限 %q", forbidden)
		}
	}

	_, pemStr := testRSAKey(t)

	cases := []struct {
		name           string
		disksStatus    int
		disksBody      string
		wantCheckState cloud.ConnectionCheckStatus
		wantInVerified bool
	}{
		{
			name:           "ListDisks 成功记 verified",
			disksStatus:    http.StatusOK,
			disksBody:      `{"items":{"zones/us-central1-a":{"disks":[{"name":"kiln-cache-1","zone":"zones/us-central1-a","status":"READY"}]}}}`,
			wantCheckState: cloud.CheckStatusVerified,
			wantInVerified: true,
		},
		{
			name:           "ListDisks 返回 403 记 unverified 且不阻断 OK",
			disksStatus:    http.StatusForbidden,
			disksBody:      `{"error":{"code":403,"message":"compute.disks.list permission denied"}}`,
			wantCheckState: cloud.CheckStatusUnverified,
			wantInVerified: false,
		},
		{
			name:           "ListDisks 返回 401 记 unverified 且不阻断 OK",
			disksStatus:    http.StatusUnauthorized,
			disksBody:      `{"error":{"code":401,"message":"unauthorized"}}`,
			wantCheckState: cloud.CheckStatusUnverified,
			wantInVerified: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/token":
					fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
				case "/compute/v1/projects/my-proj":
					fmt.Fprint(w, `{"name":"my-proj"}`)
				case "/compute/v1/projects/my-proj/aggregated/instances":
					fmt.Fprint(w, `{"items":{}}`)
				case "/compute/v1/projects/my-proj/aggregated/disks":
					w.WriteHeader(tc.disksStatus)
					fmt.Fprint(w, tc.disksBody)
				case "/v1/projects/my-proj:testIamPermissions":
					_ = json.NewEncoder(w).Encode(testIAMPermissionsResponse{Permissions: iamProbePermissions})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithResourceManagerURL(srv.URL), WithTokenURL(srv.URL+"/token"))
			p, err := drv.Open([]byte(`{"project_id":"my-proj"}`), testServiceAccountJSON(t, pemStr, "k1", srv.URL+"/token"))
			if err != nil {
				t.Fatal(err)
			}
			rep, err := cloud.DiagnoseConnection(t.Context(), p)
			if err != nil || !rep.OK {
				t.Fatalf("DiagnoseConnection 不应因 compute.disks.list 变红：rep=%+v err=%v", rep, err)
			}
			found := false
			for _, c := range rep.Checks {
				if c.Name == "compute.disks.list" {
					found = true
					if c.Status != tc.wantCheckState {
						t.Fatalf("compute.disks.list check 状态 = %s，期望 %s", c.Status, tc.wantCheckState)
					}
				}
			}
			if !found {
				t.Fatalf("诊断报告缺少 compute.disks.list 检查项：%+v", rep.Checks)
			}
			if tc.wantInVerified {
				if !slices.Contains(rep.Verified, "compute.disks.list") || slices.Contains(rep.Unverified, "compute.disks.list") {
					t.Fatalf("Verified/Unverified 归类异常：verified=%v unverified=%v", rep.Verified, rep.Unverified)
				}
			} else {
				if slices.Contains(rep.Verified, "compute.disks.list") || !slices.Contains(rep.Unverified, "compute.disks.list") {
					t.Fatalf("Verified/Unverified 归类异常：verified=%v unverified=%v", rep.Verified, rep.Unverified)
				}
			}
		})
	}
}

func TestDriverEnforceCacheDiskDiagnostic(t *testing.T) {
	t.Parallel()

	drv := Driver()
	rep := &cloud.ConnectionReport{
		OK: true,
		Checks: []cloud.ConnectionCheck{
			{Name: "compute.instances.list", Status: cloud.CheckStatusVerified},
			{Name: "compute.disks.list", Status: cloud.CheckStatusUnverified, Message: "403 forbidden"},
		},
		Unverified: []string{"compute.disks.list", "compute.instances.live_create"},
	}
	cloud.EnforceCacheDiskDiagnostic(drv, []byte(`{"project_id":"demo-proj"}`), rep)
	if rep.OK || !strings.Contains(rep.ErrorMessage, "gcloud iam roles update") || !strings.Contains(rep.ErrorMessage, "--project=demo-proj") {
		t.Fatalf("EnforceCacheDiskDiagnostic 应升级为 failed 并含补权限命令：%+v", rep)
	}
	if slices.Contains(rep.Unverified, "compute.disks.list") {
		t.Fatalf("compute.disks.list 不应留在 Unverified：%v", rep.Unverified)
	}
	if rep.Checks[1].Status != cloud.CheckStatusFailed {
		t.Fatalf("compute.disks.list check 状态 = %s，期望 failed", rep.Checks[1].Status)
	}

	okRep := &cloud.ConnectionReport{
		OK: true,
		Checks: []cloud.ConnectionCheck{
			{Name: "compute.disks.list", Status: cloud.CheckStatusVerified},
		},
		Verified: []string{"compute.disks.list"},
	}
	cloud.EnforceCacheDiskDiagnostic(drv, []byte(`{"project_id":"demo-proj"}`), okRep)
	if !okRep.OK || okRep.Checks[0].Status != cloud.CheckStatusVerified {
		t.Fatalf("已验证通过的报告不应被修改：%+v", okRep)
	}
}
