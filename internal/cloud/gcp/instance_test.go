package gcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

var rfc4122UUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestCreateInstanceMultiZoneFallbackAndSpotPayload(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var mu sync.Mutex
	var attemptedZones []string
	var attemptedReqIDs []string
	var capturedPayload insertInstanceRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/compute/v1/projects/kiln-ci-proj/zones/"), "/")
		zone := parts[0]

		mu.Lock()
		attemptedZones = append(attemptedZones, zone)
		attemptedReqIDs = append(attemptedReqIDs, r.URL.Query().Get("requestId"))
		mu.Unlock()

		switch zone {
		case "us-central1-a":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":404,"message":"zone exhausted","errors":[{"reason":"ZONE_RESOURCE_POOL_EXHAUSTED","message":"pool exhausted"}]}}`)
		case "us-central1-b":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":403,"message":"quota exceeded","errors":[{"reason":"QUOTA_EXCEEDED","message":"CPUS quota exceeded"}]}}`)
		case "us-central1-c":
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"code":503,"message":"backend temporarily unavailable"}}`)
		case "us-central1-f":
			var body insertInstanceRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("解码创建请求体失败：%v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			capturedPayload = body
			mu.Unlock()
			fmt.Fprint(w, `{"targetLink":"https://www.googleapis.com/compute/v1/projects/kiln-ci-proj/zones/us-central1-f/instances/kiln-vm-1"}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	p, err := drv.Open(
		[]byte(`{"project_id":"kiln-ci-proj","network":"global/networks/ci-net","subnetwork":"ci-sub","cluster_tag":"Prod/Main","service_account_email":"vm-sa@kiln-ci-proj.iam.gserviceaccount.com"}`),
		testServiceAccountJSON(t, pemStr, "k1", srv.URL+"/token"),
	)
	if err != nil {
		t.Fatalf("Open 失败：%v", err)
	}

	tplJSON := json.RawMessage(`{
		"machine_type": "e2-standard-4",
		"image": "projects/kiln-ci-proj/global/images/family/kiln-linux-ci",
		"disk_size_gb": 80,
		"disk_type": "pd-ssd",
		"zones": ["us-central1-a", "us-central1-b", "us-central1-c", "us-central1-f"],
		"external_ip": false,
		"runner_download_url": "https://downloads.example.com/kiln-runner",
		"startup_extra": "echo extra-hook",
		"network_tags": ["kiln-runner", "egress"]
	}`)
	res, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:                    "kiln-vm-1",
		ProviderID:              7,
		TemplateID:              42,
		Platform:                "linux/amd64",
		Spot:                    true,
		RequestID:               "11111111-2222-4333-8444-555555555555",
		TemplateConfig:          tplJSON,
		ServerURL:               "https://ci.example.com",
		EnrollToken:             "secret'token",
		RunnerName:              "gcp-runner-1",
		IdleTimeoutSeconds:      600,
		FirstIdleTimeoutSeconds: 300,
		MaxLifetimeSeconds:      7200,
	})
	if err != nil {
		t.Fatalf("CreateInstance 失败：%v", err)
	}

	wantZones := []string{"us-central1-a", "us-central1-b", "us-central1-c", "us-central1-f"}
	if !slices.Equal(attemptedZones, wantZones) {
		t.Fatalf("尝试的可用区顺序 = %v，期望 %v", attemptedZones, wantZones)
	}
	if len(attemptedReqIDs) != len(wantZones) {
		t.Fatalf("requestId 数量 = %d，期望 %d", len(attemptedReqIDs), len(wantZones))
	}
	if attemptedReqIDs[0] != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("首区 requestId = %q，期望保持原值", attemptedReqIDs[0])
	}
	seenReqIDs := make(map[string]bool, len(attemptedReqIDs))
	for i, id := range attemptedReqIDs {
		if !rfc4122UUIDPattern.MatchString(id) {
			t.Fatalf("第 %d 区 requestId %q 不是合规 RFC4122 UUID", i, id)
		}
		if seenReqIDs[id] {
			t.Fatalf("跨可用区回退复用了相同 requestId %q：%v", id, attemptedReqIDs)
		}
		seenReqIDs[id] = true
	}
	if got := zoneCreateRequestID("11111111-2222-4333-8444-555555555555", "us-central1-f", 3); got != attemptedReqIDs[3] {
		t.Fatalf("同区派生 requestId 应确定性可重放：got=%q want=%q", got, attemptedReqIDs[3])
	}
	if res.Zone != "us-central1-f" {
		t.Fatalf("res.Zone = %q，期望 us-central1-f", res.Zone)
	}
	if !strings.HasSuffix(res.ProviderRef, "/zones/us-central1-f/instances/kiln-vm-1") {
		t.Fatalf("res.ProviderRef = %q", res.ProviderRef)
	}

	assertSpotCreatePayload(t, capturedPayload)
}

func assertSpotCreatePayload(t *testing.T, payload insertInstanceRequest) {
	t.Helper()

	wantLabels := map[string]string{
		"managed-by":    "kiln",
		"kiln-cluster":  "prod-main",
		"kiln-provider": "7",
		"kiln-template": "42",
	}
	for k, v := range wantLabels {
		if payload.Labels[k] != v {
			t.Fatalf("标签 %s = %q，期望 %q", k, payload.Labels[k], v)
		}
	}
	if payload.Scheduling == nil ||
		payload.Scheduling.ProvisioningModel != "SPOT" ||
		payload.Scheduling.InstanceTerminationAction != "DELETE" ||
		payload.Scheduling.OnHostMaintenance != "TERMINATE" ||
		payload.Scheduling.AutomaticRestart {
		t.Fatalf("Spot scheduling 字段不符：%+v", payload.Scheduling)
	}
	if payload.MachineType != "zones/us-central1-f/machineTypes/e2-standard-4" {
		t.Fatalf("machineType = %q", payload.MachineType)
	}
	if len(payload.Disks) != 1 || payload.Disks[0].InitializeParams.DiskSizeGB != 80 ||
		payload.Disks[0].InitializeParams.DiskType != "zones/us-central1-f/diskTypes/pd-ssd" {
		t.Fatalf("disks = %+v", payload.Disks)
	}
	if len(payload.NetworkInterfaces) != 1 ||
		payload.NetworkInterfaces[0].Subnetwork != "regions/us-central1/subnetworks/ci-sub" ||
		len(payload.NetworkInterfaces[0].AccessConfigs) != 0 {
		t.Fatalf("networkInterfaces = %+v", payload.NetworkInterfaces)
	}
	if payload.Tags == nil || !slices.Equal(payload.Tags.Items, []string{"kiln-runner", "egress"}) {
		t.Fatalf("network tags = %+v", payload.Tags)
	}
	if len(payload.ServiceAccounts) != 1 || payload.ServiceAccounts[0].Email != "vm-sa@kiln-ci-proj.iam.gserviceaccount.com" {
		t.Fatalf("serviceAccounts = %+v", payload.ServiceAccounts)
	}
	if payload.Metadata == nil || len(payload.Metadata.Items) != 1 ||
		payload.Metadata.Items[0].Key != "startup-script" {
		t.Fatalf("metadata = %+v", payload.Metadata)
	}
	script := payload.Metadata.Items[0].Value
	for _, wantSub := range []string{
		"export KILN_SERVER='https://ci.example.com'",
		"export KILN_ENROLL_TOKEN='secret'\\''token'",
		"export KILN_RUNNER_NAME='gcp-runner-1'",
		"echo extra-hook",
		"curl -fsSL 'https://downloads.example.com/kiln-runner'",
		"exec kiln-runner run-ephemeral --cloud-metadata gcp --poweroff-on-exit --idle-timeout 600s --first-idle-timeout 300s --max-lifetime 7200s",
	} {
		if !strings.Contains(script, wantSub) {
			t.Errorf("Linux startup script 缺少 %q：\n%s", wantSub, script)
		}
	}
}

func TestCreateInstanceAllZonesStockoutAndNonFallbackError(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)

	t.Run("全部可用区缺货返回 ErrStockout", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
				return
			}
			calls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"code":503,"message":"ZONE_RESOURCE_POOL_EXHAUSTED"}}`)
		}))
		defer srv.Close()

		drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
		p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
			Name:           "vm-1",
			TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a","z-b"]}`),
		})
		if !errors.Is(err, cloud.ErrStockout) || !cloud.IsKind(err, cloud.ErrStockout) {
			t.Fatalf("期望 ErrStockout，实际 %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("期望尝试 2 个可用区，实际 %d", calls.Load())
		}
	})

	t.Run("认证错误立即终止不回退其他可用区", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
				return
			}
			calls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":{"code":403,"message":"permission denied","errors":[{"reason":"forbidden"}]}}`)
		}))
		defer srv.Close()

		drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
		p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
			Name:           "vm-1",
			TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["z-a","z-b"]}`),
		})
		if !cloud.IsKind(err, cloud.ErrAuth) {
			t.Fatalf("期望 ErrAuth，实际 %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("非容量错误不应继续尝试其他可用区，实际调用 %d 次", calls.Load())
		}
	})
}

func TestCreateInstanceNetworkTier(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var mu sync.Mutex
	var rawBodies []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		var raw map[string]any
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Errorf("解码创建请求体失败：%v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		rawBodies = append(rawBodies, raw)
		mu.Unlock()
		fmt.Fprint(w, `{"status":"DONE"}`)
	}))
	defer srv.Close()

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name          string
		tplJSON       string
		wantHasAccess bool
		wantTier      string
	}{
		{
			name:          "省略 network_tier 默认透传 STANDARD",
			tplJSON:       `{"machine_type":"e2-standard-2","image":"img","zones":["us-central1-a"]}`,
			wantHasAccess: true,
			wantTier:      NetworkTierStandard,
		},
		{
			name:          "显式小写 premium 规范并透传 PREMIUM",
			tplJSON:       `{"machine_type":"e2-standard-2","image":"img","zones":["us-central1-a"],"network_tier":"premium"}`,
			wantHasAccess: true,
			wantTier:      NetworkTierPremium,
		},
		{
			name:          "显式大写 PREMIUM 透传 PREMIUM",
			tplJSON:       `{"machine_type":"e2-standard-2","image":"img","zones":["us-central1-a"],"network_tier":"PREMIUM"}`,
			wantHasAccess: true,
			wantTier:      NetworkTierPremium,
		},
		{
			name:          "external_ip=false 不发送 accessConfigs",
			tplJSON:       `{"machine_type":"e2-standard-2","image":"img","zones":["us-central1-a"],"external_ip":false,"network_tier":"PREMIUM"}`,
			wantHasAccess: false,
		},
	}

	for i, tc := range cases {
		if _, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
			Name:           fmt.Sprintf("vm-tier-%d", i),
			TemplateConfig: json.RawMessage(tc.tplJSON),
		}); err != nil {
			t.Fatalf("%s：CreateInstance 失败：%v", tc.name, err)
		}
		mu.Lock()
		body := rawBodies[len(rawBodies)-1]
		mu.Unlock()

		nics, ok := body["networkInterfaces"].([]any)
		if !ok || len(nics) != 1 {
			t.Fatalf("%s：networkInterfaces 异常：%#v", tc.name, body["networkInterfaces"])
		}
		nic, ok := nics[0].(map[string]any)
		if !ok {
			t.Fatalf("%s：networkInterfaces[0] 类型异常：%#v", tc.name, nics[0])
		}
		rawAccess, hasAccess := nic["accessConfigs"]
		if hasAccess != tc.wantHasAccess {
			t.Fatalf("%s：hasAccessConfigs = %v，期望 %v（nic=%#v）", tc.name, hasAccess, tc.wantHasAccess, nic)
		}
		if !tc.wantHasAccess {
			continue
		}
		acs, ok := rawAccess.([]any)
		if !ok || len(acs) != 1 {
			t.Fatalf("%s：accessConfigs 异常：%#v", tc.name, rawAccess)
		}
		ac, ok := acs[0].(map[string]any)
		if !ok {
			t.Fatalf("%s：accessConfigs[0] 类型异常：%#v", tc.name, acs[0])
		}
		if gotTier, _ := ac["networkTier"].(string); gotTier != tc.wantTier {
			t.Fatalf("%s：accessConfigs[0].networkTier = %q，期望 %q", tc.name, gotTier, tc.wantTier)
		}
	}

	if _, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "vm-tier-invalid",
		TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-2","image":"img","zones":["us-central1-a"],"network_tier":"FAST"}`),
	}); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
		t.Fatalf("非法 network_tier 应返回 ErrInvalidConfig，实际 %v", err)
	}
}

func TestDeleteInstanceSafetyGuardAndIdempotency(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)

	instances := map[string]gcpInstanceResource{
		"kiln-ok": {
			Name:   "kiln-ok",
			Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "kiln"},
		},
		"prod-db": {
			Name:   "prod-db",
			Labels: map[string]string{"managed-by": "terraform", "kiln-cluster": "kiln"},
		},
		"other-cluster-vm": {
			Name:   "other-cluster-vm",
			Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "staging"},
		},
	}

	var mu sync.Mutex
	var deletedNames []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		name := lastPathSegment(r.URL.Path)
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			inst, ok := instances[name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error":{"code":404,"message":"not found"}}`)
				return
			}
			_ = json.NewEncoder(w).Encode(inst)
		case http.MethodDelete:
			deletedNames = append(deletedNames, name)
			delete(instances, name)
			fmt.Fprint(w, `{"status":"RUNNING"}`)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "prod-db", Zone: "us-central1-a"}); err == nil {
		t.Fatalf("非 Kiln 实例必须拒绝删除")
	}
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "other-cluster-vm", Zone: "us-central1-a", ClusterTag: "kiln"}); err == nil {
		t.Fatalf("其他集群的实例必须拒绝删除")
	}
	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{Name: "already-gone", Zone: "us-central1-a"}); err != nil {
		t.Fatalf("404 删除应幂等成功，实际 %v", err)
	}

	mu.Lock()
	if len(deletedNames) != 0 {
		t.Fatalf("被拦截或 404 的实例绝不能发出 DELETE，实际删除了 %v", deletedNames)
	}
	mu.Unlock()

	if err := p.DeleteInstance(t.Context(), cloud.DeleteSpec{
		ProviderRef: "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a/instances/kiln-ok",
	}); err != nil {
		t.Fatalf("合规实例删除失败：%v", err)
	}

	mu.Lock()
	gotDeleted := slices.Clone(deletedNames)
	mu.Unlock()
	if !slices.Equal(gotDeleted, []string{"kiln-ok"}) {
		t.Fatalf("实际 DELETE 列表 = %v，期望 [kiln-ok]", gotDeleted)
	}
}

func TestListInstancesParsingAndPagination(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var seenFilters []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		if r.URL.Path != "/compute/v1/projects/p/aggregated/instances" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		q, _ := url.ParseQuery(r.URL.RawQuery)
		seenFilters = append(seenFilters, q.Get("filter"))

		switch q.Get("pageToken") {
		case "":
			fmt.Fprint(w, `{
				"items": {
					"zones/us-central1-b": {
						"instances": [{
							"name": "kiln-b-1",
							"zone": "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-b",
							"selfLink": "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-b/instances/kiln-b-1",
							"status": "RUNNING",
							"labels": {"managed-by": "kiln", "kiln-cluster": "my-cluster"},
							"creationTimestamp": "2026-12-28T08:15:30.123Z"
						}]
					}
				},
				"nextPageToken": "page-2"
			}`)
		case "page-2":
			fmt.Fprint(w, `{
				"items": {
					"zones/us-central1-a": {
						"instances": [{
							"name": "kiln-a-1",
							"status": "STAGING",
							"labels": {"managed-by": "kiln", "kiln-cluster": "my-cluster"},
							"creationTimestamp": "2026-12-28T08:10:00Z"
						}]
					}
				}
			}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	got, err := p.ListInstances(t.Context(), cloud.ListFilter{ClusterTag: "My/Cluster"})
	if err != nil {
		t.Fatalf("ListInstances 失败：%v", err)
	}
	wantFilter := "labels.managed-by=kiln AND labels.kiln-cluster=my-cluster"
	if !slices.Equal(seenFilters, []string{wantFilter, wantFilter}) {
		t.Fatalf("filter 查询参数 = %v，期望每页均为 %q", seenFilters, wantFilter)
	}
	if len(got) != 2 {
		t.Fatalf("返回实例数 = %d，期望 2", len(got))
	}
	if got[0].Zone != "us-central1-a" || got[0].Name != "kiln-a-1" || got[0].Status != "STAGING" {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].Zone != "us-central1-b" || got[1].Name != "kiln-b-1" || got[1].Status != "RUNNING" {
		t.Fatalf("got[1] = %+v", got[1])
	}
	if !got[1].CreatedAt.Equal(time.Date(2026, 12, 28, 8, 15, 30, 123000000, time.UTC)) {
		t.Fatalf("got[1].CreatedAt = %v", got[1].CreatedAt)
	}
}
