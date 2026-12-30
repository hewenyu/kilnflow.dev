package gcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hewenyu/kilnflow.dev/internal/cloud"
)

func TestCreateInstanceCacheDiskCreateNewAndCandidateZones(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var mu sync.Mutex
	var attemptedZones []string
	var captured insertInstanceRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/compute/v1/projects/p/zones/"), "/")
		zone := parts[0]
		mu.Lock()
		attemptedZones = append(attemptedZones, zone)
		mu.Unlock()
		if zone == "z-b" {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"code":503,"message":"ZONE_RESOURCE_POOL_EXHAUSTED"}}`)
			return
		}
		var req insertInstanceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("解码创建请求失败：%v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		captured = req
		mu.Unlock()
		fmt.Fprintf(w, `{"targetLink":"projects/p/zones/%s/instances/%s"}`, zone, req.Name)
	}))
	defer srv.Close()

	drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
	p, err := drv.Open([]byte(`{"project_id":"p","cluster_tag":"Prod/CI"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}

	tplJSON := json.RawMessage(`{
		"machine_type": "c4a-standard-4",
		"image": "img",
		"disk_type": "hyperdisk-balanced",
		"zones": ["z-a", "z-b", "z-c"]
	}`)
	res, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "vm-new-disk",
		ProviderID:     5,
		TemplateID:     11,
		Platform:       "linux/arm64",
		TemplateConfig: tplJSON,
		CandidateZones: []string{"z-b", "z-c"},
		CacheDisk: &cloud.CacheDiskAttachment{
			Name:   "kiln-cache-arm-12345678",
			SizeGB: 120,
		},
	})
	if err != nil {
		t.Fatalf("CreateNew 失败：%v", err)
	}
	if !slices.Equal(attemptedZones, []string{"z-b", "z-c"}) {
		t.Fatalf("CandidateZones 尝试顺序 = %v，期望 [z-b z-c]", attemptedZones)
	}
	if res.Zone != "z-c" || res.DiskProviderRef != "projects/p/zones/z-c/disks/kiln-cache-arm-12345678" {
		t.Fatalf("CreateResult 异常：%+v", res)
	}
	if len(captured.Disks) != 2 {
		t.Fatalf("期望 2 块盘（系统盘+缓存盘），实际 %d", len(captured.Disks))
	}
	d := captured.Disks[1]
	if d.Type != "PERSISTENT" || d.Boot || d.AutoDelete || d.DeviceName != cloud.DefaultCacheDiskDeviceName || d.Source != "" || d.InitializeParams == nil {
		t.Fatalf("CreateNew 缓存盘挂载属性异常：%+v", d)
	}
	ip := d.InitializeParams
	if ip.DiskName != "kiln-cache-arm-12345678" || ip.DiskSizeGB != 120 || ip.DiskType != "zones/z-c/diskTypes/hyperdisk-balanced" {
		t.Fatalf("CreateNew initializeParams 异常：%+v", ip)
	}
	wantDiskLabels := map[string]string{
		"managed-by":     "kiln",
		"kiln-cluster":   "prod-ci",
		"kiln-provider":  "5",
		"kiln-template":  "11",
		"kiln-disk-role": "cache",
	}
	for k, want := range wantDiskLabels {
		if ip.Labels[k] != want {
			t.Fatalf("缓存盘标签 %s = %q，期望 %q", k, ip.Labels[k], want)
		}
	}

	// CreateNew 指定 CacheDisk.Zone 时优先仅使用该区，且 CacheDisk.DiskType 可覆写模板盘型。
	mu.Lock()
	attemptedZones = nil
	mu.Unlock()
	resPinned, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
		Name:           "vm-pinned-disk",
		TemplateConfig: tplJSON,
		CandidateZones: []string{"z-b", "z-c"},
		CacheDisk: &cloud.CacheDiskAttachment{
			Name:     "kiln-cache-pinned",
			Zone:     "z-a",
			SizeGB:   60,
			DiskType: "pd-ssd",
		},
	})
	if err != nil {
		t.Fatalf("CreateNew(指定可用区) 失败：%v", err)
	}
	if !slices.Equal(attemptedZones, []string{"z-a"}) || resPinned.Zone != "z-a" ||
		resPinned.DiskProviderRef != "projects/p/zones/z-a/disks/kiln-cache-pinned" {
		t.Fatalf("指定可用区 CreateNew 异常：zones=%v res=%+v", attemptedZones, resPinned)
	}
	if captured.Disks[1].InitializeParams.DiskType != "zones/z-a/diskTypes/pd-ssd" {
		t.Fatalf("CacheDisk.DiskType 覆写未生效：%q", captured.Disks[1].InitializeParams.DiskType)
	}

	// 校验 CreateNew 非法参数。
	for _, badDisk := range []*cloud.CacheDiskAttachment{
		{Name: "", SizeGB: 100},
		{Name: "kiln-cache-a", SizeGB: 0},
		{Name: "bad/name", SizeGB: 100},
		{Name: "kiln-cache-a", SizeGB: 100, DeviceName: "../escape"},
	} {
		if _, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
			Name:           "vm-bad-disk",
			TemplateConfig: tplJSON,
			CacheDisk:      badDisk,
		}); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
			t.Errorf("非法 CacheDisk %+v 应返回 ErrInvalidConfig，实际 %v", badDisk, err)
		}
	}
}

func TestCreateInstanceCacheDiskReuseAndErrorClassification(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)

	t.Run("Reuse 仅尝试盘所在区且发送 source 不含 initializeParams", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var zones []string
		var rawPayload map[string]any

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
				return
			}
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/compute/v1/projects/p/zones/"), "/")
			mu.Lock()
			zones = append(zones, parts[0])
			_ = json.NewDecoder(r.Body).Decode(&rawPayload)
			mu.Unlock()
			fmt.Fprint(w, `{"targetLink":"projects/p/zones/z-b/instances/vm-reuse"}`)
		}))
		defer srv.Close()

		drv := NewDriver(WithHTTPClient(srv.Client()), WithAPIURL(srv.URL), WithTokenURL(srv.URL+"/token"))
		p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
		if err != nil {
			t.Fatal(err)
		}
		const diskRef = "projects/p/zones/z-b/disks/kiln-cache-reuse-1"
		res, err := p.CreateInstance(t.Context(), cloud.CreateSpec{
			Name:           "vm-reuse",
			TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-4","image":"img","zones":["z-a","z-b","z-c"]}`),
			CacheDisk: &cloud.CacheDiskAttachment{
				Name:        "kiln-cache-reuse-1",
				Zone:        "z-b",
				ProviderRef: diskRef,
				DeviceName:  "custom-cache",
			},
		})
		if err != nil {
			t.Fatalf("Reuse 创建失败：%v", err)
		}
		if !slices.Equal(zones, []string{"z-b"}) {
			t.Fatalf("Reuse 模式应仅在 z-b 尝试，实际 %v", zones)
		}
		if res.Zone != "z-b" || res.DiskProviderRef != diskRef {
			t.Fatalf("Reuse CreateResult 异常：%+v", res)
		}
		disksRaw, ok := rawPayload["disks"].([]any)
		if !ok || len(disksRaw) < 2 {
			t.Fatalf("Reuse 模式 disks 字段异常：%v", rawPayload["disks"])
		}
		d1, ok := disksRaw[1].(map[string]any)
		if !ok {
			t.Fatalf("Reuse 模式 disks[1] 类型异常：%T", disksRaw[1])
		}
		if _, hasInit := d1["initializeParams"]; hasInit {
			t.Fatalf("Reuse 模式 disks[1] 绝不能携带 initializeParams：%v", d1)
		}
		if d1["type"] != "PERSISTENT" || d1["boot"] != false || d1["autoDelete"] != false ||
			d1["deviceName"] != "custom-cache" || d1["mode"] != "READ_WRITE" || d1["source"] != diskRef {
			t.Fatalf("Reuse 模式 disks[1] 字段不符：%v", d1)
		}

		// Reuse 的 zone 与 provider_ref 不一致应拒绝。
		_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
			Name:           "vm-mismatch",
			TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-4","image":"img","zones":["z-a","z-b"]}`),
			CacheDisk: &cloud.CacheDiskAttachment{
				Zone:        "z-a",
				ProviderRef: diskRef,
			},
		})
		if !cloud.IsKind(err, cloud.ErrInvalidConfig) {
			t.Fatalf("zone 与 provider_ref 不一致应返回 ErrInvalidConfig，实际 %v", err)
		}
	})

	errCases := []struct {
		name     string
		status   int
		body     string
		opBody   string
		wantKind cloud.ErrorKind
	}{
		{
			name:     "同步 400 RESOURCE_IN_USE 归类为 ErrDiskInUse",
			status:   http.StatusBadRequest,
			body:     `{"error":{"code":400,"message":"The disk resource 'projects/p/zones/z-a/disks/d1' is already being used by 'projects/p/zones/z-a/instances/vm-old'","errors":[{"reason":"resourceInUseByAnotherResource"}]}}`,
			wantKind: cloud.ErrDiskInUse,
		},
		{
			name:     "同步 409 DISK_IN_USE 归类为 ErrDiskInUse",
			status:   http.StatusConflict,
			body:     `{"error":{"code":409,"message":"DISK_IN_USE","errors":[{"reason":"DISK_IN_USE"}]}}`,
			wantKind: cloud.ErrDiskInUse,
		},
		{
			name:     "异步操作 RESOURCE_IN_USE_BY_ANOTHER_RESOURCE 归类为 ErrDiskInUse",
			status:   http.StatusOK,
			body:     `{"name":"op-1","status":"RUNNING"}`,
			opBody:   `{"name":"op-1","status":"DONE","error":{"errors":[{"code":"RESOURCE_IN_USE_BY_ANOTHER_RESOURCE","message":"disk busy"}]}}`,
			wantKind: cloud.ErrDiskInUse,
		},
		{
			name:     "同步 404 盘不存在归类为 ErrNotFound",
			status:   http.StatusNotFound,
			body:     `{"error":{"code":404,"message":"The resource 'projects/p/zones/z-a/disks/d1' was not found","errors":[{"reason":"notFound"}]}}`,
			wantKind: cloud.ErrNotFound,
		},
		{
			name:     "异步操作 RESOURCE_NOT_FOUND 归类为 ErrNotFound",
			status:   http.StatusOK,
			body:     `{"name":"op-1","status":"RUNNING"}`,
			opBody:   `{"name":"op-1","status":"DONE","error":{"errors":[{"code":"RESOURCE_NOT_FOUND","message":"disk missing"}]}}`,
			wantKind: cloud.ErrNotFound,
		},
		{
			name:     "Reuse 盘所在区缺货不跨区回退并返回 ErrStockout",
			status:   http.StatusServiceUnavailable,
			body:     `{"error":{"code":503,"message":"ZONE_RESOURCE_POOL_EXHAUSTED"}}`,
			wantKind: cloud.ErrStockout,
		},
	}

	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/token":
					fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
				case strings.Contains(r.URL.Path, "/operations/"):
					fmt.Fprint(w, tc.opBody)
				default:
					calls.Add(1)
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				}
			}))
			defer srv.Close()

			drv := NewDriver(
				WithHTTPClient(srv.Client()),
				WithAPIURL(srv.URL),
				WithTokenURL(srv.URL+"/token"),
				WithOpPollInterval(time.Millisecond),
			)
			p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.CreateInstance(t.Context(), cloud.CreateSpec{
				Name:           "vm-reuse-err",
				TemplateConfig: json.RawMessage(`{"machine_type":"e2-standard-4","image":"img","zones":["z-a","z-b"]}`),
				CacheDisk: &cloud.CacheDiskAttachment{
					Name:        "d1",
					Zone:        "z-a",
					ProviderRef: "projects/p/zones/z-a/disks/d1",
				},
			})
			if !cloud.IsKind(err, tc.wantKind) {
				t.Fatalf("期望错误分类 %s，实际 %v", tc.wantKind, err)
			}
			if calls.Load() != 1 {
				t.Fatalf("Reuse 模式应仅尝试 1 次，实际 %d 次", calls.Load())
			}
		})
	}
}

func TestDeleteDiskSafetyGuardsUsersAndAsyncOp(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)

	disks := map[string]gcpDiskResource{
		"ok-disk": {
			Name:   "ok-disk",
			Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "kiln", "kiln-disk-role": "cache"},
		},
		"in-use-disk": {
			Name:   "in-use-disk",
			Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "kiln", "kiln-disk-role": "cache"},
			Users:  []string{"https://www.googleapis.com/compute/v1/projects/p/zones/z-a/instances/vm-1"},
		},
		"no-role-disk": {
			Name:   "no-role-disk",
			Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "kiln"},
		},
		"wrong-cluster-disk": {
			Name:   "wrong-cluster-disk",
			Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "other", "kiln-disk-role": "cache"},
		},
		"foreign-disk": {
			Name:   "foreign-disk",
			Labels: map[string]string{"managed-by": "terraform", "kiln-cluster": "kiln", "kiln-disk-role": "cache"},
		},
		"race-404-disk": {
			Name:   "race-404-disk",
			Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "kiln", "kiln-disk-role": "cache"},
		},
		"op-notfound-disk": {
			Name:   "op-notfound-disk",
			Labels: map[string]string{"managed-by": "kiln", "kiln-cluster": "kiln", "kiln-disk-role": "cache"},
		},
	}

	var mu sync.Mutex
	var deletedNames []string
	var polls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		if strings.Contains(r.URL.Path, "/operations/") {
			opName := lastPathSegment(r.URL.Path)
			if opName == "op-notfound" {
				fmt.Fprint(w, `{"name":"op-notfound","status":"DONE","error":{"errors":[{"code":"RESOURCE_NOT_FOUND","message":"gone"}]}}`)
				return
			}
			if polls.Add(1) == 1 {
				fmt.Fprint(w, `{"name":"op-del","status":"RUNNING"}`)
				return
			}
			fmt.Fprint(w, `{"name":"op-del","status":"DONE"}`)
			return
		}
		name := lastPathSegment(r.URL.Path)
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			d, ok := disks[name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error":{"code":404,"message":"not found"}}`)
				return
			}
			_ = json.NewEncoder(w).Encode(d)
		case http.MethodDelete:
			if name == "race-404-disk" {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error":{"code":404,"message":"already deleted"}}`)
				return
			}
			deletedNames = append(deletedNames, name)
			if name == "op-notfound-disk" {
				fmt.Fprint(w, `{"name":"op-notfound","status":"RUNNING"}`)
				return
			}
			delete(disks, name)
			fmt.Fprint(w, `{"name":"op-del","status":"RUNNING"}`)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	drv := NewDriver(
		WithHTTPClient(srv.Client()),
		WithAPIURL(srv.URL),
		WithTokenURL(srv.URL+"/token"),
		WithOpPollInterval(time.Millisecond),
	)
	p, err := drv.Open([]byte(`{"project_id":"p"}`), testServiceAccountJSON(t, pemStr, "k", srv.URL+"/token"))
	if err != nil {
		t.Fatal(err)
	}
	dp, ok := p.(cloud.CacheDiskProvider)
	if !ok {
		t.Fatalf("gcp provider 必须实现 cloud.CacheDiskProvider")
	}

	// 3 标签校验失败与 users 非空均必须拒绝且绝不发出 DELETE。
	for _, name := range []string{"no-role-disk", "wrong-cluster-disk", "foreign-disk"} {
		if err := dp.DeleteDisk(t.Context(), cloud.DeleteDiskSpec{Name: name, Zone: "z-a"}); !cloud.IsKind(err, cloud.ErrInvalidConfig) {
			t.Errorf("标签不合法的盘 %s 应返回 ErrInvalidConfig，实际 %v", name, err)
		}
	}
	if err := dp.DeleteDisk(t.Context(), cloud.DeleteDiskSpec{Name: "in-use-disk", Zone: "z-a"}); !cloud.IsKind(err, cloud.ErrDiskInUse) {
		t.Fatalf("users 非空的盘应返回 ErrDiskInUse，实际 %v", err)
	}
	if err := dp.DeleteDisk(t.Context(), cloud.DeleteDiskSpec{Name: "missing-disk", Zone: "z-a"}); !cloud.IsKind(err, cloud.ErrNotFound) {
		t.Fatalf("GET 404 应返回 ErrNotFound，实际 %v", err)
	}

	mu.Lock()
	if len(deletedNames) != 0 {
		t.Fatalf("被拦截或 404 的盘绝不能发出 DELETE，实际 %v", deletedNames)
	}
	mu.Unlock()

	if err := dp.DeleteDisk(t.Context(), cloud.DeleteDiskSpec{Name: "race-404-disk", Zone: "z-a"}); !cloud.IsKind(err, cloud.ErrNotFound) {
		t.Fatalf("DELETE 404 应返回 ErrNotFound，实际 %v", err)
	}
	if err := dp.DeleteDisk(t.Context(), cloud.DeleteDiskSpec{Name: "op-notfound-disk", Zone: "z-a"}); !cloud.IsKind(err, cloud.ErrNotFound) {
		t.Fatalf("异步操作 RESOURCE_NOT_FOUND 应返回 ErrNotFound，实际 %v", err)
	}
	if err := dp.DeleteDisk(t.Context(), cloud.DeleteDiskSpec{
		ProviderRef: "https://www.googleapis.com/compute/v1/projects/p/zones/z-a/disks/ok-disk",
	}); err != nil {
		t.Fatalf("合规缓存盘删除失败：%v", err)
	}
	if polls.Load() < 2 {
		t.Fatalf("DeleteDisk 应轮询至 DONE，实际 %d 次", polls.Load())
	}
}

func TestListDisksParsingAndPagination(t *testing.T) {
	t.Parallel()

	_, pemStr := testRSAKey(t)
	var seenFilters []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":3600}`)
			return
		}
		if r.URL.Path != "/compute/v1/projects/p/aggregated/disks" {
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
						"disks": [{
							"name": "kiln-cache-b-1",
							"zone": "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-b",
							"selfLink": "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-b/disks/kiln-cache-b-1",
							"status": "READY",
							"labels": {"managed-by": "kiln", "kiln-cluster": "my-cluster", "kiln-disk-role": "cache"},
							"users": ["https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-b/instances/vm-1"],
							"creationTimestamp": "2026-12-29T06:30:00.5Z"
						}]
					}
				},
				"nextPageToken": "p2"
			}`)
		case "p2":
			fmt.Fprint(w, `{
				"items": {
					"zones/us-central1-a": {
						"disks": [{
							"name": "kiln-cache-a-1",
							"status": "READY",
							"labels": {"managed-by": "kiln", "kiln-cluster": "my-cluster", "kiln-disk-role": "cache"},
							"creationTimestamp": "2026-12-29T05:00:00Z"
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
	dp, ok := p.(cloud.CacheDiskProvider)
	if !ok {
		t.Fatalf("gcp provider 必须实现 cloud.CacheDiskProvider")
	}

	got, err := dp.ListDisks(t.Context(), cloud.ListFilter{ClusterTag: "My/Cluster"})
	if err != nil {
		t.Fatalf("ListDisks 失败：%v", err)
	}
	wantFilter := "labels.managed-by=kiln AND labels.kiln-cluster=my-cluster AND labels.kiln-disk-role=cache"
	if !slices.Equal(seenFilters, []string{wantFilter, wantFilter}) {
		t.Fatalf("filter = %v，期望两页均为 %q", seenFilters, wantFilter)
	}
	if len(got) != 2 {
		t.Fatalf("返回盘数 = %d，期望 2", len(got))
	}
	if got[0].Zone != "us-central1-a" || got[0].Name != "kiln-cache-a-1" || got[0].ProviderRef != "projects/p/zones/us-central1-a/disks/kiln-cache-a-1" || len(got[0].Users) != 0 {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].Zone != "us-central1-b" || got[1].Name != "kiln-cache-b-1" || len(got[1].Users) != 1 || !got[1].CreatedAt.Equal(time.Date(2026, 12, 29, 6, 30, 0, 500000000, time.UTC)) {
		t.Fatalf("got[1] = %+v", got[1])
	}
}
