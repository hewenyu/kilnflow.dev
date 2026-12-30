package runner

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func newFakeGCEMetadataServer(t *testing.T, status int, body string, checkHeader bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if checkHeader && r.Header.Get("Metadata-Flavor") != "Google" {
			t.Errorf("缺少 Metadata-Flavor: Google 请求头，实际 %q", r.Header.Get("Metadata-Flavor"))
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
}

func TestQueryGCEMetadataDisks(t *testing.T) {
	t.Parallel()

	t.Run("多盘数组正确解析数字与字符串 index", func(t *testing.T) {
		t.Parallel()
		// 复现 Issue #88 真实 GCE 响应：index:0 系统盘 + index:1 数据盘数组
		srv := newFakeGCEMetadataServer(t, http.StatusOK, `[
			{"index": 0, "boot": true, "deviceName": "persistent-disk-0"},
			{"index": 1, "boot": false, "deviceName": "kiln-cache"}
		]`, true)
		defer srv.Close()

		res, err := queryGCEMetadataDisks(t.Context(), srv.URL, "kiln-cache", srv.Client())
		if err != nil {
			t.Fatalf("queryGCEMetadataDisks 失败：%v", err)
		}
		if !res.Available || res.NonBootCount != 1 || res.MatchedCount != 1 || !res.SingleGCEDataDisk {
			t.Fatalf("res = %+v，期望 Available=true NonBoot=1 Matched=1 Single=true", res)
		}

		srvStr := newFakeGCEMetadataServer(t, http.StatusOK, `[
			{"index": "0", "deviceName": "boot-disk"},
			{"index": "1", "boot": false, "deviceName": "kiln-cache"}
		]`, true)
		defer srvStr.Close()

		resStr, err := queryGCEMetadataDisks(t.Context(), srvStr.URL, "kiln-cache", srvStr.Client())
		if err != nil {
			t.Fatalf("字符串 index 解析失败：%v", err)
		}
		if !resStr.SingleGCEDataDisk || resStr.MatchedCount != 1 {
			t.Fatalf("字符串 index res = %+v", resStr)
		}
	})

	t.Run("多块非启动盘时 SingleGCEDataDisk 为 false", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, `[
			{"index": 0, "boot": true, "deviceName": "boot"},
			{"index": 1, "boot": false, "deviceName": "kiln-cache"},
			{"index": 2, "boot": false, "deviceName": "extra-data"}
		]`, true)
		defer srv.Close()

		res, err := queryGCEMetadataDisks(t.Context(), srv.URL, "kiln-cache", srv.Client())
		if err != nil {
			t.Fatalf("queryGCEMetadataDisks 失败：%v", err)
		}
		if res.NonBootCount != 2 || res.MatchedCount != 1 || res.SingleGCEDataDisk {
			t.Fatalf("res = %+v，期望 NonBoot=2 Matched=1 Single=false", res)
		}
	})

	t.Run("deviceName 不匹配返回 MatchedCount 0", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, `[
			{"index": 0, "boot": true, "deviceName": "kiln-cache"},
			{"index": 1, "boot": false, "deviceName": "other-disk"}
		]`, true)
		defer srv.Close()

		res, err := queryGCEMetadataDisks(t.Context(), srv.URL, "kiln-cache", srv.Client())
		if err != nil {
			t.Fatalf("queryGCEMetadataDisks 失败：%v", err)
		}
		if !res.Available || res.NonBootCount != 1 || res.MatchedCount != 0 || res.SingleGCEDataDisk {
			t.Fatalf("res = %+v，期望 Available=true NonBoot=1 Matched=0 Single=false", res)
		}
	})

	t.Run("非 2xx 或非法 JSON 返回错误", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"500 状态码", http.StatusInternalServerError, `error`},
			{"非法 JSON", http.StatusOK, `{not-json`},
			{"非数组 JSON", http.StatusOK, `{"index":1}`},
			{"非法 index 类型", http.StatusOK, `[{"index":[0,1],"boot":false,"deviceName":"kiln-cache"}]`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv := newFakeGCEMetadataServer(t, tc.status, tc.body, false)
				defer srv.Close()
				if _, err := queryGCEMetadataDisks(t.Context(), srv.URL, "kiln-cache", srv.Client()); err == nil {
					t.Fatalf("期望返回错误")
				}
			})
		}
	})
}

type fakeWindowsDiskOps struct {
	disks           []windowsDiskInfo
	listErr         error
	usedLetters     map[string]bool
	probeErr        error
	formatErr       error
	formatLetter    string
	assignLetter    string
	onlineErr       error
	readWriteErr    error
	setLetterErr    error
	mkdirErr        error
	defenderErr     error
	calls           []string
	listCalls       int
	formattedDisks  []int
	clearedDisks    []int
	defenderPaths   []string
	createdDirs     []string
	probedRoots     []string
	onOnlineRefresh func(*windowsDiskInfo)
}

func (f *fakeWindowsDiskOps) ListDisks(_ context.Context) ([]windowsDiskInfo, error) {
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return slices.Clone(f.disks), nil
}

func (f *fakeWindowsDiskOps) GetDisk(_ context.Context, diskNumber int) (windowsDiskInfo, error) {
	for _, d := range f.disks {
		if d.Number == diskNumber {
			return d, nil
		}
	}
	return windowsDiskInfo{}, fmt.Errorf("disk %d not found", diskNumber)
}

func (f *fakeWindowsDiskOps) IsDriveLetterInUse(letter string) bool {
	return f.usedLetters[normalizeWindowsDriveLetter(letter)]
}

func (f *fakeWindowsDiskOps) SetDiskOnline(_ context.Context, diskNumber int) error {
	f.calls = append(f.calls, fmt.Sprintf("online:%d", diskNumber))
	if f.onlineErr != nil {
		return f.onlineErr
	}
	for i := range f.disks {
		if f.disks[i].Number == diskNumber {
			f.disks[i].IsOffline = false
			if f.onOnlineRefresh != nil {
				f.onOnlineRefresh(&f.disks[i])
			}
		}
	}
	return nil
}

func (f *fakeWindowsDiskOps) SetDiskReadWrite(_ context.Context, diskNumber int) error {
	f.calls = append(f.calls, fmt.Sprintf("rw:%d", diskNumber))
	if f.readWriteErr != nil {
		return f.readWriteErr
	}
	for i := range f.disks {
		if f.disks[i].Number == diskNumber {
			f.disks[i].IsReadOnly = false
		}
	}
	return nil
}

func (f *fakeWindowsDiskOps) FormatCacheDisk(_ context.Context, diskNumber int, clearFirst bool, label, desiredLetter string) (string, error) {
	f.calls = append(f.calls, fmt.Sprintf("format:%d:clear=%t:label=%s:desired=%s", diskNumber, clearFirst, label, desiredLetter))
	f.formattedDisks = append(f.formattedDisks, diskNumber)
	if clearFirst {
		f.clearedDisks = append(f.clearedDisks, diskNumber)
	}
	if f.formatErr != nil {
		return "", f.formatErr
	}
	if f.formatLetter == "-" {
		return "", nil
	}
	if desiredLetter != "" {
		return desiredLetter, nil
	}
	if f.formatLetter != "" {
		return f.formatLetter, nil
	}
	return "E", nil
}

func (f *fakeWindowsDiskOps) SetPartitionDriveLetter(_ context.Context, diskNumber, partNumber int, letter string) error {
	f.calls = append(f.calls, fmt.Sprintf("setletter:%d:%d:%s", diskNumber, partNumber, letter))
	return f.setLetterErr
}

func (f *fakeWindowsDiskOps) AssignPartitionDriveLetter(_ context.Context, diskNumber, partNumber int) (string, error) {
	f.calls = append(f.calls, fmt.Sprintf("assignletter:%d:%d", diskNumber, partNumber))
	if f.assignLetter == "-" {
		return "", nil
	}
	if f.assignLetter != "" {
		return f.assignLetter, nil
	}
	return "F", nil
}

func (f *fakeWindowsDiskOps) ProbeWritable(driveRoot string) error {
	f.probedRoots = append(f.probedRoots, driveRoot)
	return f.probeErr
}

func (f *fakeWindowsDiskOps) AddDefenderExclusion(_ context.Context, driveRoot string) error {
	f.defenderPaths = append(f.defenderPaths, driveRoot)
	return f.defenderErr
}

func (f *fakeWindowsDiskOps) MkdirAll(dir string) error {
	f.createdDirs = append(f.createdDirs, dir)
	return f.mkdirErr
}

func TestPrepareWindowsCacheDisk(t *testing.T) {
	t.Parallel()

	twoDiskMetaJSON := `[
		{"index": 0, "boot": true, "deviceName": "persistent-disk-0"},
		{"index": 1, "boot": false, "deviceName": "kiln-cache"}
	]`

	t.Run("多盘元数据正常匹配 RAW 盘初始化并绑定 K 盘", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
		defer srv.Close()

		ops := &fakeWindowsDiskOps{
			disks: []windowsDiskInfo{
				{Number: 0, SizeBytes: 100 * giBBytes, IsBoot: true, IsSystem: true, BusType: "SCSI", PartitionStyle: "GPT"},
				{Number: 2, SizeBytes: 150 * giBBytes, BusType: "USB", PartitionStyle: "RAW"},
				{Number: 3, SizeBytes: 150 * giBBytes, BusType: "File Backed Virtual", PartitionStyle: "RAW"},
				{Number: 4, SizeBytes: 80 * giBBytes, BusType: "SCSI", PartitionStyle: "RAW"},
				{Number: 1, SizeBytes: 150 * giBBytes, IsOffline: true, IsReadOnly: true, BusType: "SCSI", PartitionStyle: "RAW"},
			},
		}
		var stderr bytes.Buffer
		got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud:        "gcp",
			DeviceName:   "kiln-cache",
			SizeGB:       150,
			MetadataURL:  srv.URL,
			HTTPClient:   srv.Client(),
			WaitTimeout:  20 * time.Millisecond,
			PollInterval: 5 * time.Millisecond,
			Stderr:       &stderr,
		}, ops)
		if got != `K:\kiln` {
			t.Fatalf("got = %q，期望 K:\\kiln；stderr=%s", got, stderr.String())
		}
		wantCalls := []string{"online:1", "rw:1", "format:1:clear=false:label=KILN-CACHE:desired=K"}
		if !slices.Equal(ops.calls, wantCalls) {
			t.Fatalf("calls = %v，期望 %v", ops.calls, wantCalls)
		}
		if !slices.Equal(ops.defenderPaths, []string{`K:\`}) || !slices.Equal(ops.createdDirs, []string{`K:\kiln`}) {
			t.Fatalf("defender=%v dirs=%v", ops.defenderPaths, ops.createdDirs)
		}
	})

	t.Run("RAW 盘在 K 盘被占用时自动分配盘符", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
		defer srv.Close()

		ops := &fakeWindowsDiskOps{
			disks:        []windowsDiskInfo{{Number: 1, SizeBytes: 150 * giBBytes, BusType: "NVMe", PartitionStyle: "RAW"}},
			usedLetters:  map[string]bool{"K": true},
			formatLetter: "G",
		}
		var stderr bytes.Buffer
		got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops)
		if got != `G:\kiln` {
			t.Fatalf("got = %q，期望 G:\\kiln", got)
		}
	})

	t.Run("元数据 deviceName 不匹配绝对跳过所有磁盘操作", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, `[
			{"index": 0, "boot": true, "deviceName": "boot"},
			{"index": 1, "boot": false, "deviceName": "other-data-disk"}
		]`, true)
		defer srv.Close()

		ops := &fakeWindowsDiskOps{
			disks: []windowsDiskInfo{{Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "RAW"}},
		}
		var stderr bytes.Buffer
		got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops)
		if got != "" {
			t.Fatalf("deviceName 不匹配必须返回空，实际 %q", got)
		}
		if ops.listCalls != 0 || len(ops.calls) != 0 {
			t.Fatalf("deviceName 不匹配必须跳过全部磁盘操作：listCalls=%d calls=%v", ops.listCalls, ops.calls)
		}
		if !strings.Contains(stderr.String(), "does not list non-boot cache disk") {
			t.Fatalf("缺少告警信息：%s", stderr.String())
		}
	})

	t.Run("轮询超时无候选盘回退系统盘", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
		defer srv.Close()

		ops := &fakeWindowsDiskOps{
			disks: []windowsDiskInfo{{Number: 0, SizeBytes: 100 * giBBytes, IsBoot: true, BusType: "SCSI"}},
		}
		var stderr bytes.Buffer
		got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 15 * time.Millisecond, PollInterval: 5 * time.Millisecond, Stderr: &stderr,
		}, ops)
		if got != "" || !strings.Contains(stderr.String(), "not found") {
			t.Fatalf("got=%q stderr=%s", got, stderr.String())
		}
	})

	t.Run("多候选盘仅恰好 1 块已有 KILN-CACHE 卷标时选中且禁用单盘重建", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
		defer srv.Close()

		ops := &fakeWindowsDiskOps{
			disks: []windowsDiskInfo{
				{Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "GPT", Partitions: []windowsPartitionInfo{{PartitionNumber: 1, Type: "Basic", VolumeLabel: "OTHER"}}},
				{Number: 2, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "GPT", Partitions: []windowsPartitionInfo{{PartitionNumber: 1, Type: "Basic", DriveLetter: "D", VolumeLabel: "KILN-CACHE"}}},
			},
		}
		var stderr bytes.Buffer
		got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops)
		if got != `K:\kiln` {
			t.Fatalf("got = %q，期望 K:\\kiln；stderr=%s", got, stderr.String())
		}
		if !slices.Equal(ops.calls, []string{"setletter:2:1:K"}) {
			t.Fatalf("calls = %v，期望重绑 disk #2 至 K", ops.calls)
		}
	})

	t.Run("首次挂盘与二次复用幂等且无类型转换告警", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
		defer srv.Close()

		ops := &fakeWindowsDiskOps{
			disks: []windowsDiskInfo{
				{Number: 0, SizeBytes: 100 * giBBytes, IsBoot: true, IsSystem: true, BusType: "SCSI", PartitionStyle: "GPT"},
				{Number: 1, SizeBytes: 60 * giBBytes, IsOffline: true, BusType: "SCSI", PartitionStyle: "RAW"},
			},
		}
		var stderr1 bytes.Buffer
		got1 := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 60,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr1,
		}, ops)
		if got1 != `K:\kiln` || stderr1.Len() != 0 || len(ops.formattedDisks) != 1 {
			t.Fatalf("首次挂盘异常：got=%q formatted=%v stderr=%q", got1, ops.formattedDisks, stderr1.String())
		}

		// 模拟首次格式化完成后的磁盘状态，再次执行同一流程应零格式化、零告警。
		ops.disks[1].IsOffline = false
		ops.disks[1].PartitionStyle = "GPT"
		ops.disks[1].Partitions = []windowsPartitionInfo{{PartitionNumber: 1, Type: "Basic", DriveLetter: "K", VolumeLabel: "KILN-CACHE"}}
		var stderr2 bytes.Buffer
		got2 := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 60,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr2,
		}, ops)
		if got2 != `K:\kiln` || stderr2.Len() != 0 || len(ops.formattedDisks) != 1 {
			t.Fatalf("二次复用异常：got=%q formatted=%v stderr=%q", got2, ops.formattedDisks, stderr2.String())
		}
	})

	t.Run("多候选盘歧义时拒绝动盘并回退系统盘", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
		defer srv.Close()

		ops := &fakeWindowsDiskOps{
			disks: []windowsDiskInfo{
				{Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "RAW"},
				{Number: 2, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "RAW"},
			},
		}
		var stderr bytes.Buffer
		got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops)
		if got != "" || len(ops.calls) != 0 || !strings.Contains(stderr.String(), "ambiguous cache disk candidates") {
			t.Fatalf("got=%q calls=%v stderr=%s", got, ops.calls, stderr.String())
		}
	})
}

func TestPrepareWindowsCacheDiskGuardsAndSelfHeal(t *testing.T) {
	t.Parallel()

	twoDiskMetaJSON := `[
		{"index": 0, "boot": true, "deviceName": "persistent-disk-0"},
		{"index": 1, "boot": false, "deviceName": "kiln-cache"}
	]`

	t.Run("非 RAW 无 KILN-CACHE 分区按单盘与外盘卷标守卫决定是否重建", func(t *testing.T) {
		t.Parallel()

		t.Run("单 GCE 数据盘且无外盘卷标允许重建", func(t *testing.T) {
			t.Parallel()
			srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
			defer srv.Close()
			ops := &fakeWindowsDiskOps{
				disks: []windowsDiskInfo{{Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "GPT", Partitions: []windowsPartitionInfo{{PartitionNumber: 1, Type: "Basic"}}}},
			}
			var stderr bytes.Buffer
			got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
				Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
				MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
			}, ops)
			if got != `K:\kiln` || !slices.Equal(ops.clearedDisks, []int{1}) {
				t.Fatalf("got=%q cleared=%v stderr=%s", got, ops.clearedDisks, stderr.String())
			}
		})

		t.Run("存在外盘卷标拒绝清空并回退", func(t *testing.T) {
			t.Parallel()
			srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
			defer srv.Close()
			ops := &fakeWindowsDiskOps{
				disks: []windowsDiskInfo{{Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "GPT", Partitions: []windowsPartitionInfo{{PartitionNumber: 1, Type: "Basic", VolumeLabel: "USER-DATA"}}}},
			}
			var stderr bytes.Buffer
			got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
				Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
				MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
			}, ops)
			if got != "" || len(ops.clearedDisks) != 0 || !strings.Contains(stderr.String(), "refusing to clear non-RAW disk") {
				t.Fatalf("got=%q cleared=%v stderr=%s", got, ops.clearedDisks, stderr.String())
			}
		})

		t.Run("元数据不可用降级时禁止盲清无卷标非 RAW 盘", func(t *testing.T) {
			t.Parallel()
			srv := newFakeGCEMetadataServer(t, http.StatusServiceUnavailable, "unavailable", false)
			defer srv.Close()
			ops := &fakeWindowsDiskOps{
				disks: []windowsDiskInfo{{Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "GPT", Partitions: []windowsPartitionInfo{{PartitionNumber: 1, Type: "Basic"}}}},
			}
			var stderr bytes.Buffer
			got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
				Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
				MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
			}, ops)
			if got != "" || len(ops.clearedDisks) != 0 || !strings.Contains(stderr.String(), "GCE metadata disk query failed") {
				t.Fatalf("got=%q cleared=%v stderr=%s", got, ops.clearedDisks, stderr.String())
			}
		})
	})

	t.Run("元数据不可用但本地已有合法 KILN-CACHE 盘仍可降级挂载", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusInternalServerError, "down", false)
		defer srv.Close()
		ops := &fakeWindowsDiskOps{
			disks: []windowsDiskInfo{{
				Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "GPT",
				Partitions: []windowsPartitionInfo{{PartitionNumber: 1, Type: "Basic", DriveLetter: "K", VolumeLabel: "KILN-CACHE"}},
			}},
		}
		var stderr bytes.Buffer
		got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops)
		if got != `K:\kiln` || len(ops.formattedDisks) != 0 {
			t.Fatalf("got=%q formatted=%v stderr=%s", got, ops.formattedDisks, stderr.String())
		}
	})

	t.Run("KILN-CACHE 探写失败按外盘卷标守卫决定重建或回退", func(t *testing.T) {
		t.Parallel()

		t.Run("无外盘卷标探写失败自动重建", func(t *testing.T) {
			t.Parallel()
			srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
			defer srv.Close()
			ops := &fakeWindowsDiskOps{
				disks: []windowsDiskInfo{{
					Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "GPT",
					Partitions: []windowsPartitionInfo{{PartitionNumber: 1, Type: "Basic", DriveLetter: "K", VolumeLabel: "KILN-CACHE"}},
				}},
				probeErr: errors.New("corrupt NTFS"),
			}
			var stderr bytes.Buffer
			got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
				Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
				MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
			}, ops)
			if got != `K:\kiln` || !slices.Equal(ops.clearedDisks, []int{1}) {
				t.Fatalf("got=%q cleared=%v stderr=%s", got, ops.clearedDisks, stderr.String())
			}
		})

		t.Run("存在外盘卷标探写失败拒绝清空", func(t *testing.T) {
			t.Parallel()
			srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
			defer srv.Close()
			ops := &fakeWindowsDiskOps{
				disks: []windowsDiskInfo{{
					Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "GPT",
					Partitions: []windowsPartitionInfo{
						{PartitionNumber: 1, Type: "Basic", DriveLetter: "K", VolumeLabel: "KILN-CACHE"},
						{PartitionNumber: 2, Type: "Basic", DriveLetter: "D", VolumeLabel: "KEEP-ME"},
					},
				}},
				probeErr: errors.New("io error"),
			}
			var stderr bytes.Buffer
			got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
				Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
				MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
			}, ops)
			if got != "" || len(ops.clearedDisks) != 0 || !strings.Contains(stderr.String(), "refusing to clear unwritable disk") {
				t.Fatalf("got=%q cleared=%v stderr=%s", got, ops.clearedDisks, stderr.String())
			}
		})
	})

	t.Run("K 盘被占且现有 KILN-CACHE 分区无盘符时自动分配盘符", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
		defer srv.Close()
		ops := &fakeWindowsDiskOps{
			disks: []windowsDiskInfo{{
				Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "GPT",
				Partitions: []windowsPartitionInfo{{PartitionNumber: 2, Type: "Basic", DriveLetter: "", VolumeLabel: "KILN-CACHE"}},
			}},
			usedLetters:  map[string]bool{"K": true},
			assignLetter: "H",
		}
		var stderr bytes.Buffer
		got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops)
		if got != `H:\kiln` || !slices.Equal(ops.calls, []string{"assignletter:1:2"}) {
			t.Fatalf("got=%q calls=%v", got, ops.calls)
		}
	})
}

func TestWindowsBinaryParsers(t *testing.T) {
	t.Parallel()

	t.Run("GET_DISK_ATTRIBUTES 与 STORAGE_DEVICE_DESCRIPTOR", func(t *testing.T) {
		t.Parallel()
		attrBuf := make([]byte, 16)
		binary.LittleEndian.PutUint64(attrBuf[8:16], windowsDiskAttrOffline|windowsDiskAttrReadOnly)
		offline, ro, err := parseWindowsDiskAttributes(attrBuf)
		if err != nil || !offline || !ro {
			t.Fatalf("parseWindowsDiskAttributes = (%v, %v, %v)", offline, ro, err)
		}

		busBuf := make([]byte, 40)
		binary.LittleEndian.PutUint32(busBuf[28:32], windowsBusTypeUSB)
		if got, err := parseWindowsStorageBusType(busBuf); err != nil || got != "USB" {
			t.Fatalf("USB bus = (%q, %v)", got, err)
		}
		binary.LittleEndian.PutUint32(busBuf[28:32], windowsBusTypeFileBackedVirtual)
		if got, err := parseWindowsStorageBusType(busBuf); err != nil || got != "File Backed Virtual" {
			t.Fatalf("VHD bus = (%q, %v)", got, err)
		}
	})

	t.Run("VOLUME_DISK_EXTENTS 解析", func(t *testing.T) {
		t.Parallel()
		buf := make([]byte, volumeExtentsHeader+diskExtentSize)
		binary.LittleEndian.PutUint32(buf[0:4], 1)
		binary.LittleEndian.PutUint32(buf[8:12], 3)
		binary.LittleEndian.PutUint64(buf[16:24], 1048576)
		extents, err := parseWindowsVolumeDiskExtents(buf)
		if err != nil || len(extents) != 1 || extents[0].DiskNumber != 3 || extents[0].StartingOffset != 1048576 {
			t.Fatalf("extents = %+v, err = %v", extents, err)
		}
	})

	t.Run("DRIVE_LAYOUT_INFORMATION_EX 解析 GPT 与未初始化零 MBR", func(t *testing.T) {
		t.Parallel()
		gptBuf := make([]byte, driveLayoutHeaderSize+2*partitionEntrySize)
		binary.LittleEndian.PutUint32(gptBuf[0:4], partitionStyleGPT)
		binary.LittleEndian.PutUint32(gptBuf[4:8], 2)

		off0 := driveLayoutHeaderSize
		binary.LittleEndian.PutUint32(gptBuf[off0:off0+4], partitionStyleGPT)
		binary.LittleEndian.PutUint64(gptBuf[off0+8:off0+16], 1048576)
		binary.LittleEndian.PutUint64(gptBuf[off0+16:off0+24], 100<<20)
		binary.LittleEndian.PutUint32(gptBuf[off0+24:off0+28], 1)
		copy(gptBuf[off0+32:off0+48], gptTypeEFISystem)

		off1 := driveLayoutHeaderSize + partitionEntrySize
		binary.LittleEndian.PutUint32(gptBuf[off1:off1+4], partitionStyleGPT)
		binary.LittleEndian.PutUint64(gptBuf[off1+8:off1+16], 128<<20)
		binary.LittleEndian.PutUint64(gptBuf[off1+16:off1+24], 50<<30)
		binary.LittleEndian.PutUint32(gptBuf[off1+24:off1+28], 2)
		copy(gptBuf[off1+32:off1+48], gptTypeBasicData)

		style, isSys, parts, err := parseWindowsDriveLayoutEx(gptBuf)
		if err != nil || style != "GPT" || !isSys || len(parts) != 2 {
			t.Fatalf("GPT parse = (%q, %v, %+v, %v)", style, isSys, parts, err)
		}
		if parts[0].Type != "System" || parts[1].Type != "Basic" || parts[1].PartitionNumber != 2 {
			t.Fatalf("GPT parts = %+v", parts)
		}

		zeroMBR := make([]byte, driveLayoutHeaderSize+4*partitionEntrySize)
		binary.LittleEndian.PutUint32(zeroMBR[0:4], partitionStyleMBR)
		binary.LittleEndian.PutUint32(zeroMBR[4:8], 4)
		style, isSys, parts, err = parseWindowsDriveLayoutEx(zeroMBR)
		if err != nil || style != "RAW" || isSys || len(parts) != 0 {
			t.Fatalf("zero MBR should normalize to RAW: (%q, %v, %+v, %v)", style, isSys, parts, err)
		}
	})

	t.Run("驱动器号提取", func(t *testing.T) {
		t.Parallel()
		if got := extractWindowsDriveLetterFromPaths([]string{`C:\mnt\vol`, `k:\`}); got != "K" {
			t.Fatalf("got = %q，期望 K", got)
		}
	})

	t.Run("PowerShell 盘符输出标记解析", func(t *testing.T) {
		t.Parallel()
		got, err := parseWindowsDriveLetterOutput("WARNING: noisy line\r\nKILN_DRIVE_LETTER=k\r\n")
		if err != nil || got != "K" {
			t.Fatalf("got=(%q, %v)，期望 (K, nil)", got, err)
		}
		for _, bad := range []string{"", "WARNING: no marker", "KILN_DRIVE_LETTER=", "KILN_DRIVE_LETTER=12"} {
			if _, err := parseWindowsDriveLetterOutput(bad); err == nil {
				t.Errorf("非法输出 %q 应返回错误", bad)
			}
		}
	})
}

func TestPrepareWindowsCacheDiskFailClosedEdgeCases(t *testing.T) {
	t.Parallel()

	twoDiskMetaJSON := `[
		{"index": 0, "boot": true, "deviceName": "persistent-disk-0"},
		{"index": 1, "boot": false, "deviceName": "kiln-cache"}
	]`

	t.Run("RAW 盘带已有分区或卷时拒绝盲格式化", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
		defer srv.Close()
		ops := &fakeWindowsDiskOps{
			disks: []windowsDiskInfo{{
				Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "RAW",
				Partitions: []windowsPartitionInfo{{PartitionNumber: 1, Type: "Other", VolumeLabel: "FOREIGN"}},
			}},
		}
		var stderr bytes.Buffer
		got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops)
		if got != "" || len(ops.formattedDisks) != 0 || !strings.Contains(stderr.String(), "refusing to format") {
			t.Fatalf("got=%q formatted=%v stderr=%s", got, ops.formattedDisks, stderr.String())
		}
	})

	t.Run("UNKNOWN 分区风格拒绝动盘", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
		defer srv.Close()
		ops := &fakeWindowsDiskOps{
			disks: []windowsDiskInfo{{Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "UNKNOWN"}},
		}
		var stderr bytes.Buffer
		got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops)
		if got != "" || len(ops.formattedDisks) != 0 || !strings.Contains(stderr.String(), "unknown partition style") {
			t.Fatalf("got=%q formatted=%v stderr=%s", got, ops.formattedDisks, stderr.String())
		}
	})

	t.Run("AssignPartitionDriveLetter 返回空盘符时安全回退绝不触发 Clear-Disk", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
		defer srv.Close()
		ops := &fakeWindowsDiskOps{
			disks: []windowsDiskInfo{{
				Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "GPT",
				Partitions: []windowsPartitionInfo{{PartitionNumber: 1, Type: "Basic", DriveLetter: "", VolumeLabel: "KILN-CACHE"}},
			}},
			usedLetters:  map[string]bool{"K": true},
			assignLetter: "-",
		}
		var stderr bytes.Buffer
		got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops)
		if got != "" || len(ops.clearedDisks) != 0 || len(ops.formattedDisks) != 0 || !strings.Contains(stderr.String(), "invalid drive letter") {
			t.Fatalf("got=%q cleared=%v formatted=%v stderr=%s", got, ops.clearedDisks, ops.formattedDisks, stderr.String())
		}
	})

	t.Run("FormatCacheDisk 返回空盘符时记录告警并回退系统盘", func(t *testing.T) {
		t.Parallel()
		srv := newFakeGCEMetadataServer(t, http.StatusOK, twoDiskMetaJSON, true)
		defer srv.Close()
		ops := &fakeWindowsDiskOps{
			disks:        []windowsDiskInfo{{Number: 1, SizeBytes: 150 * giBBytes, BusType: "SCSI", PartitionStyle: "RAW"}},
			formatLetter: "-",
		}
		var stderr bytes.Buffer
		got := prepareWindowsCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", SizeGB: 150,
			MetadataURL: srv.URL, HTTPClient: srv.Client(), WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops)
		if got != "" || !strings.Contains(stderr.String(), "invalid drive letter") {
			t.Fatalf("got=%q stderr=%s", got, stderr.String())
		}
	})
}

type fakeLinuxDiskOps struct {
	blockDevices     map[string]bool
	mounted          map[string]bool
	fsType           string
	fsckRC           int
	fsckErr          error
	formatErr        error
	mountFails       int
	mountErr         error
	mkdirErr         map[string]error
	commands         map[string]bool
	activeUnits      map[string]bool
	startFails       int
	calls            []string
	dockerStartCalls int
	daemonWrites     int
}

func (f *fakeLinuxDiskOps) IsBlockDevice(devPath string) bool { return f.blockDevices[devPath] }
func (f *fakeLinuxDiskOps) IsMounted(_ context.Context, mountDir string) bool {
	return f.mounted[mountDir]
}
func (f *fakeLinuxDiskOps) ProbeFSType(_ context.Context, _ string) string { return f.fsType }
func (f *fakeLinuxDiskOps) FormatExt4(_ context.Context, devPath, label string) error {
	f.calls = append(f.calls, "mkfs:"+devPath+":"+label)
	return f.formatErr
}

func (f *fakeLinuxDiskOps) FsckExt4(_ context.Context, devPath string) (int, error) {
	f.calls = append(f.calls, "fsck:"+devPath)
	return f.fsckRC, f.fsckErr
}

func (f *fakeLinuxDiskOps) MountExt4(_ context.Context, devPath, mountDir string) error {
	f.calls = append(f.calls, "mount:"+devPath+":"+mountDir)
	if f.mountFails > 0 {
		f.mountFails--
		return errors.New("mount failed")
	}
	if f.mountErr != nil {
		return f.mountErr
	}
	if f.mounted == nil {
		f.mounted = map[string]bool{}
	}
	f.mounted[mountDir] = true
	return nil
}

func (f *fakeLinuxDiskOps) Unmount(_ context.Context, mountDir string) error {
	f.calls = append(f.calls, "umount:"+mountDir)
	return nil
}

func (f *fakeLinuxDiskOps) MkdirAll(dir string) error {
	if f.mkdirErr != nil && f.mkdirErr[dir] != nil {
		return f.mkdirErr[dir]
	}
	return os.MkdirAll(dir, 0o755)
}
func (f *fakeLinuxDiskOps) HasCommand(name string) bool { return f.commands[name] }
func (f *fakeLinuxDiskOps) SystemctlIsActive(_ context.Context, unit string) bool {
	return f.activeUnits[unit]
}

func (f *fakeLinuxDiskOps) SystemctlStop(_ context.Context, units ...string) error {
	f.calls = append(f.calls, "systemctl:stop:"+strings.Join(units, ","))
	for _, u := range units {
		delete(f.activeUnits, u)
	}
	return nil
}

func (f *fakeLinuxDiskOps) SystemctlStart(_ context.Context, unit string) error {
	f.dockerStartCalls++
	f.calls = append(f.calls, "systemctl:start:"+unit)
	if f.startFails > 0 {
		f.startFails--
		return errors.New("docker start failed")
	}
	return nil
}

func (f *fakeLinuxDiskOps) ReadFile(filePath string) ([]byte, error) {
	return os.ReadFile(filePath)
}

func (f *fakeLinuxDiskOps) WriteFileAtomic(filePath string, data []byte, perm os.FileMode) error {
	f.daemonWrites++
	f.calls = append(f.calls, "write:"+filePath)
	return os.WriteFile(filePath, data, perm)
}

func (f *fakeLinuxDiskOps) ClearDirContents(dir string) error {
	f.calls = append(f.calls, "clear:"+dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func TestPrepareLinuxCacheDisk(t *testing.T) {
	t.Parallel()

	newPaths := func(t *testing.T) linuxCachePaths {
		t.Helper()
		tmp := t.TempDir()
		return linuxCachePaths{
			mountDir:   filepath.Join(tmp, "mnt"),
			kilnDir:    filepath.Join(tmp, "mnt", "kiln"),
			dockerRoot: filepath.Join(tmp, "mnt", "docker"),
			daemonJSON: filepath.Join(tmp, "etc-docker", "daemon.json"),
		}
	}

	t.Run("设备超时不存在返回空并告警", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		ops := &fakeLinuxDiskOps{}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 15 * time.Millisecond, PollInterval: 5 * time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != "" || !strings.Contains(stderr.String(), "not found") {
			t.Fatalf("got=%q stderr=%s", got, stderr.String())
		}
	})

	t.Run("全新空盘格式化挂载并合并已有 daemon.json", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		if err := os.MkdirAll(filepath.Dir(paths.daemonJSON), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.daemonJSON, []byte(`{"log-driver":"json-file","mtu":1460}`), 0o644); err != nil {
			t.Fatal(err)
		}
		dev := "/dev/disk/by-id/google-kiln-cache"
		ops := &fakeLinuxDiskOps{
			blockDevices: map[string]bool{dev: true},
			commands:     map[string]bool{"dockerd": true, "systemctl": true},
			activeUnits:  map[string]bool{"docker.service": true},
		}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != paths.kilnDir {
			t.Fatalf("got=%q want=%q stderr=%s", got, paths.kilnDir, stderr.String())
		}
		raw, err := os.ReadFile(paths.daemonJSON)
		if err != nil {
			t.Fatal(err)
		}
		var merged map[string]any
		if err := json.Unmarshal(raw, &merged); err != nil {
			t.Fatal(err)
		}
		if merged["data-root"] != paths.dockerRoot || merged["log-driver"] != "json-file" || merged["mtu"] != float64(1460) {
			t.Fatalf("daemon.json 合并异常：%v", merged)
		}
		wantCalls := []string{
			"mkfs:" + dev + ":kiln-cache",
			"mount:" + dev + ":" + paths.mountDir,
			"systemctl:stop:docker.service,docker.socket",
			"write:" + paths.daemonJSON,
			"systemctl:start:docker.service",
		}
		if !slices.Equal(ops.calls, wantCalls) {
			t.Fatalf("calls = %v，期望 %v", ops.calls, wantCalls)
		}
	})

	t.Run("预烤镜像快路径跳过 stop 与重写 daemon.json 直接启动", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		if err := os.MkdirAll(filepath.Dir(paths.daemonJSON), 0o755); err != nil {
			t.Fatal(err)
		}
		origJSON := fmt.Sprintf(`{"data-root":%q,"log-driver":"json-file"}`, paths.dockerRoot)
		if err := os.WriteFile(paths.daemonJSON, []byte(origJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		dev := "/dev/disk/by-id/google-kiln-cache"
		ops := &fakeLinuxDiskOps{
			blockDevices: map[string]bool{dev: true},
			fsType:       "ext4",
			commands:     map[string]bool{"dockerd": true, "systemctl": true},
		}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != paths.kilnDir {
			t.Fatalf("got=%q want=%q", got, paths.kilnDir)
		}
		if ops.daemonWrites != 0 {
			t.Fatalf("预烤快路径不应重写 daemon.json，实际写入 %d 次", ops.daemonWrites)
		}
		wantCalls := []string{
			"fsck:" + dev,
			"mount:" + dev + ":" + paths.mountDir,
			"systemctl:start:docker.service",
		}
		if !slices.Equal(ops.calls, wantCalls) {
			t.Fatalf("calls = %v，期望 %v", ops.calls, wantCalls)
		}
		finalBytes, err := os.ReadFile(paths.daemonJSON)
		if err != nil || string(finalBytes) != origJSON {
			t.Fatalf("预烤 daemon.json 被意外修改：%q", finalBytes)
		}
	})

	t.Run("e2fsck rc>=4 自动重格式化且挂载失败重格式化重试一次", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		dev := "/dev/disk/by-id/google-kiln-cache"
		ops := &fakeLinuxDiskOps{
			blockDevices: map[string]bool{dev: true},
			fsType:       "ext4",
			fsckRC:       4,
			mountFails:   1,
		}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != paths.kilnDir {
			t.Fatalf("got=%q stderr=%s", got, stderr.String())
		}
		wantCalls := []string{
			"fsck:" + dev,
			"mkfs:" + dev + ":kiln-cache",
			"mount:" + dev + ":" + paths.mountDir,
			"mkfs:" + dev + ":kiln-cache",
			"mount:" + dev + ":" + paths.mountDir,
		}
		if !slices.Equal(ops.calls, wantCalls) {
			t.Fatalf("calls = %v，期望 %v", ops.calls, wantCalls)
		}
	})

	t.Run("e2fsck 缺失时不误格盘直接尝试挂载", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		dev := "/dev/disk/by-id/google-kiln-cache"
		ops := &fakeLinuxDiskOps{
			blockDevices: map[string]bool{dev: true},
			fsType:       "ext4",
			fsckRC:       -1,
			fsckErr:      exec.ErrNotFound,
		}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != paths.kilnDir {
			t.Fatalf("got=%q stderr=%s", got, stderr.String())
		}
		wantCalls := []string{"fsck:" + dev, "mount:" + dev + ":" + paths.mountDir}
		if !slices.Equal(ops.calls, wantCalls) {
			t.Fatalf("calls = %v，期望 %v", ops.calls, wantCalls)
		}
	})
}

func TestPrepareLinuxCacheDiskDockerSelfHealAndRollback(t *testing.T) {
	t.Parallel()

	newPaths := func(t *testing.T) linuxCachePaths {
		t.Helper()
		tmp := t.TempDir()
		return linuxCachePaths{
			mountDir:   filepath.Join(tmp, "mnt"),
			kilnDir:    filepath.Join(tmp, "mnt", "kiln"),
			dockerRoot: filepath.Join(tmp, "mnt", "docker"),
			daemonJSON: filepath.Join(tmp, "etc-docker", "daemon.json"),
		}
	}

	t.Run("Docker 启动失败自动清空 dockerRoot 并重试一次", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		if err := os.MkdirAll(paths.dockerRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		staleFile := filepath.Join(paths.dockerRoot, "dirty-layer")
		if err := os.WriteFile(staleFile, []byte("corrupt"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(paths.daemonJSON), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.daemonJSON, fmt.Appendf(nil, `{"data-root":%q}`, paths.dockerRoot), 0o644); err != nil {
			t.Fatal(err)
		}
		dev := "/dev/disk/by-id/google-kiln-cache"
		ops := &fakeLinuxDiskOps{
			blockDevices: map[string]bool{dev: true},
			mounted:      map[string]bool{paths.mountDir: true},
			commands:     map[string]bool{"dockerd": true, "systemctl": true},
			startFails:   1,
		}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != paths.kilnDir {
			t.Fatalf("got=%q stderr=%s", got, stderr.String())
		}
		if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
			t.Fatalf("重试前应清空 dockerRoot 内的脏数据")
		}
		wantCalls := []string{
			"systemctl:start:docker.service",
			"systemctl:stop:docker.service,docker.socket",
			"clear:" + paths.dockerRoot,
			"systemctl:start:docker.service",
		}
		if !slices.Equal(ops.calls, wantCalls) {
			t.Fatalf("calls = %v，期望 %v", ops.calls, wantCalls)
		}
	})

	t.Run("创建 kiln 子目录失败卸载并回退系统盘", func(t *testing.T) {
		t.Parallel()
		paths := newPaths(t)
		dev := "/dev/disk/by-id/google-kiln-cache"
		ops := &fakeLinuxDiskOps{
			blockDevices: map[string]bool{dev: true},
			mounted:      map[string]bool{paths.mountDir: true},
			mkdirErr:     map[string]error{paths.kilnDir: errors.New("read-only fs")},
		}
		var stderr bytes.Buffer
		got := prepareLinuxCacheDisk(t.Context(), CacheDiskOptions{
			Cloud: "gcp", DeviceName: "kiln-cache", WaitTimeout: 10 * time.Millisecond, PollInterval: time.Millisecond, Stderr: &stderr,
		}, ops, paths)
		if got != "" || !slices.Equal(ops.calls, []string{"umount:" + paths.mountDir}) {
			t.Fatalf("got=%q calls=%v", got, ops.calls)
		}
	})
}
